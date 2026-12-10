package hsm_test

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/OmniTrustILM/appliance-ng/api/v1alpha1"
	"github.com/OmniTrustILM/appliance-ng/internal/hsm"
)

const testPIN = "0001password-of-the-test"

// fakeProvider serves the parts of the provider's v2 API that the self test calls, for one profile and its tokens.
type fakeProvider struct {
	mu       sync.Mutex
	routes   []string
	failSign bool
	// failDestroy refuses to destroy a key.
	failDestroy bool
	created     []string
	destroyed   []string
	pins        []string
	labels      []string
	// tokens are the tokens keys were created on.
	tokens []string
}

func definition(uuid, name, contentType string, values ...any) map[string]any {
	content := []map[string]any{}
	for _, v := range values {
		content = append(content, map[string]any{"contentType": contentType, "data": v})
	}
	// The provider publishes its definitions with a numeric version.
	return map[string]any{"uuid": uuid, "name": name, "contentType": contentType, "version": 3, "content": content, "properties": map[string]any{"required": len(values) > 0}}
}

type wireAttribute struct {
	Name    string `json:"name"`
	Content []struct {
		Data json.RawMessage `json:"data"`
	} `json:"content"`
}

type wireRequest struct {
	AttributeName       string           `json:"attributeName"`
	TokenAttributes     []wireAttribute  `json:"tokenAttributes"`
	CreateKeyAttributes []wireAttribute  `json:"createKeyAttributes"`
	KeyMeta             []map[string]any `json:"keyMeta"`
	KeyCreationID       string           `json:"keyCreationId"`
}

func (f *fakeProvider) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var req wireRequest
	if r.Body != nil {
		_ = json.NewDecoder(r.Body).Decode(&req)
	}
	for _, a := range req.TokenAttributes {
		if a.Name == "pin" && len(a.Content) == 1 {
			var secret struct {
				Content struct {
					Content string `json:"content"`
				} `json:"content"`
			}
			_ = json.Unmarshal(a.Content[0].Data, &secret)
			f.pins = append(f.pins, secret.Content.Content)
		}
	}
	answer := func(v any) { _ = json.NewEncoder(w).Encode(v) }
	switch r.URL.Path {
	case "/v2/health":
		answer(map[string]any{"components": map[string]any{"yubi-1": map[string]string{"status": "UP"}}})
	case "/v2/cryptographyProvider/tokens/attributes":
		answer([]any{definition("u-profile", "profile", "string"), definition("u-pin", "pin", "resource"), definition("u-token", "token", "string")})
	case "/v2/attributes/callback":
		switch req.AttributeName {
		case "token":
			var content []map[string]string
			for _, route := range f.routes {
				content = append(content, map[string]string{"data": route, "reference": "token " + route})
			}
			answer(map[string]any{"content": content})
		case "keySpec":
			answer(map[string]any{"attributes": []any{definition("u-curve", "ecCurve", "string", "secp256r1", "secp384r1")}})
		default:
			http.Error(w, "unknown callback", http.StatusBadRequest)
		}
	case "/v2/cryptographyProvider/keys/create/attributes":
		answer([]any{definition("u-alg", "keyAlgorithm", "string", "RSA", "ECDSA"), definition("u-spec", "keySpec", "string"), definition("u-label", "keyLabel", "string")})
	case "/v2/cryptographyProvider/keys":
		for _, a := range req.CreateKeyAttributes {
			if a.Name == "keyLabel" {
				f.labels = append(f.labels, string(a.Content[0].Data))
			}
		}
		f.created = append(f.created, req.KeyCreationID)
		for _, a := range req.TokenAttributes {
			if a.Name == "token" && len(a.Content) == 1 {
				var route string
				_ = json.Unmarshal(a.Content[0].Data, &route)
				f.tokens = append(f.tokens, route)
			}
		}
		answer(map[string]any{
			"privateKeyData": map[string]any{"keyMeta": []map[string]string{{"id": "private"}}},
			"publicKeyData":  map[string]any{"keyMeta": []map[string]string{{"id": "public"}}},
		})
	case "/v2/cryptographyProvider/operations/sign/attributes":
		answer([]any{definition("u-scheme", "signatureScheme", "string", "ECDSA_SHA256")})
	case "/v2/cryptographyProvider/operations/sign":
		if f.failSign {
			http.Error(w, `{"detail":"CKR_FUNCTION_FAILED"}`, http.StatusBadGateway)
			return
		}
		answer(map[string]any{"signatures": []map[string]string{{"identifier": "d1", "data": "c2ln"}}})
	case "/v2/cryptographyProvider/keys/destroy":
		if f.failDestroy {
			http.Error(w, `{"detail":"CKR_DEVICE_ERROR"}`, http.StatusBadGateway)
			return
		}
		f.destroyed = append(f.destroyed, req.KeyMeta[0]["id"].(string))
	default:
		http.NotFound(w, r)
	}
}

// newTester returns a tester whose profile yubi-1 has a rolled-out Deployment and, when running, a pod of the USB
// profile on node n1 that forwards to provider; deploy changes the Deployment before the tester reads it.
func newTester(t *testing.T, provider http.Handler, running bool, deploy ...func(*appsv1.Deployment)) hsm.Tester {
	return newTesterOf(t, provider, running, yubiPod(), deploy...)
}

// yubiPod is the spec of the USB profile yubi-1's pod on n1, with a node selector entry of the platform's settings.
func yubiPod() corev1.PodSpec {
	return corev1.PodSpec{
		NodeName:     "n1",
		NodeSelector: map[string]string{corev1.LabelHostname: "n1", "kubernetes.io/os": "linux"},
		Containers:   []corev1.Container{{Name: "connector"}, {Name: "broker-yubihsm"}},
	}
}

// newTesterOf is newTester with a pod of spec.
func newTesterOf(t *testing.T, provider http.Handler, running bool, spec corev1.PodSpec, deploy ...func(*appsv1.Deployment)) hsm.Tester {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	d := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "hsm-yubi-1", Namespace: hsm.Namespace, Generation: 2},
		Spec:       appsv1.DeploymentSpec{Selector: &metav1.LabelSelector{MatchLabels: podLabels}},
		Status:     appsv1.DeploymentStatus{ObservedGeneration: 2, Replicas: 1, UpdatedReplicas: 1},
	}
	for _, change := range deploy {
		change(d)
	}
	objects := []client.Object{d}
	if running {
		objects = append(objects, &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "hsm-yubi-1-abc", Namespace: hsm.Namespace, Labels: podLabels},
			Spec:       spec,
		})
	}
	server := httptest.NewServer(provider)
	t.Cleanup(server.Close)
	return hsm.Tester{
		Reader: fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build(),
		Forward: func(_ context.Context, namespace, pod string, port int) (string, func(), error) {
			if namespace != hsm.Namespace || pod != "hsm-yubi-1-abc" || port != 8080 {
				t.Errorf("forward to %s/%s:%d, want the profile's pod", namespace, pod, port)
			}
			return server.URL, func() {}, nil
		},
	}
}

// testPod returns the pod tester resolves for the USB profile yubi-1 on n1, failing the test when there is none.
func testPod(t *testing.T, tester hsm.Tester) *corev1.Pod {
	t.Helper()
	pod, err := tester.Pod(context.Background(), usb("yubi-1", "n1.example.com"))
	if err != nil {
		t.Fatalf("pod: %v", err)
	}
	return pod
}

func TestTesterReadsTheTokenOfTheRunningPod(t *testing.T) {
	tester := newTester(t, &fakeProvider{}, true)
	if got, err := tester.Token(context.Background(), testPod(t, tester), "yubi-1"); err != nil || got != "UP" {
		t.Errorf("token = %q, %v; want UP", got, err)
	}
	stopped := newTester(t, &fakeProvider{}, false)
	if _, err := stopped.Pod(context.Background(), usb("yubi-1", "n1.example.com")); !errors.Is(err, hsm.ErrNotRunning) {
		t.Errorf("pod without one: %v, want ErrNotRunning", err)
	}
	if _, err := stopped.Pod(context.Background(), usb("other", "n1.example.com")); !errors.Is(err, hsm.ErrNotRunning) {
		t.Errorf("pod without a Deployment: %v, want ErrNotRunning", err)
	}
}

// TestTesterRefusesAPodOfAnotherRevision refuses the pod while the Deployment rolls out a new revision, and a USB
// profile's pod that runs on another node than the profile names.
func TestTesterRefusesAPodOfAnotherRevision(t *testing.T) {
	for name, change := range map[string]func(*appsv1.Deployment){
		"generation not observed": func(d *appsv1.Deployment) { d.Status.ObservedGeneration = 1 },
		"old replica left":        func(d *appsv1.Deployment) { d.Status.Replicas = 2 },
	} {
		tester := newTester(t, &fakeProvider{}, true, change)
		if _, err := tester.Pod(context.Background(), usb("yubi-1", "n1.example.com")); !errors.Is(err, hsm.ErrRollingOut) {
			t.Errorf("%s: %v, want ErrRollingOut", name, err)
		}
	}
	tester := newTester(t, &fakeProvider{}, true)
	if _, err := tester.Pod(context.Background(), usb("yubi-1", "n2.example.com")); !errors.Is(err, hsm.ErrRollingOut) {
		t.Errorf("usb profile moved to n2: %v, want ErrRollingOut", err)
	}
	if _, err := tester.Pod(context.Background(), network("yubi-1", "")); !errors.Is(err, hsm.ErrRollingOut) {
		t.Errorf("profile changed to softhsm while the yubihsm pod runs: %v, want ErrRollingOut", err)
	}
}

// TestTesterFollowsTheNetworkProfilesPlacement takes a network profile's pod wherever it runs, but only once it has the
// profile's node tag.
func TestTesterFollowsTheNetworkProfilesPlacement(t *testing.T) {
	soft := corev1.PodSpec{NodeName: "n2", Containers: []corev1.Container{{Name: "connector"}, {Name: "broker-softhsm"}}}
	tester := newTesterOf(t, &fakeProvider{}, true, soft)
	if pod, err := tester.Pod(context.Background(), network("yubi-1", "")); err != nil || pod.Name != "hsm-yubi-1-abc" {
		t.Errorf("network profile: %v, %v; want the pod wherever it runs", pod, err)
	}
	if _, err := tester.Pod(context.Background(), network("yubi-1", "hsm")); !errors.Is(err, hsm.ErrRollingOut) {
		t.Errorf("tag added while the untagged pod runs: %v, want ErrRollingOut", err)
	}
	soft.NodeSelector = map[string]string{v1alpha1.TagLabel("old"): "true"}
	tester = newTesterOf(t, &fakeProvider{}, true, soft)
	for _, p := range []v1alpha1.HsmProfile{network("yubi-1", ""), network("yubi-1", "hsm")} {
		if _, err := tester.Pod(context.Background(), p); !errors.Is(err, hsm.ErrRollingOut) {
			t.Errorf("tag %q while the pod has tag old: %v, want ErrRollingOut", p.NodeTag, err)
		}
	}
	tester = newTesterOf(t, &fakeProvider{}, true, soft)
	if _, err := tester.Pod(context.Background(), network("yubi-1", "old")); err != nil {
		t.Errorf("tag old: %v, want the pod", err)
	}
}

// TestTesterRefusesASoftHSMPodOfAnOldPINSecret refuses a SoftHSM pod that names another version of the PIN Secret
// than the profile's current one, as after the profile is added again under its name or a restore wrote its PIN.
func TestTesterRefusesASoftHSMPodOfAnOldPINSecret(t *testing.T) {
	p := network("yubi-1", "")
	p.SecretRef = "hsm-yubi-1-pin"
	for _, old := range []bool{true, false} {
		tester := newTesterOf(t, &fakeProvider{}, true, corev1.PodSpec{})
		secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: hsm.Namespace, Name: p.SecretRef, UID: "secret-2"}}
		if err := tester.Reader.(client.Client).Create(context.Background(), secret); err != nil {
			t.Fatal(err)
		}
		version := "secret-2/" + secret.ResourceVersion
		if old {
			version = "secret-1/" + secret.ResourceVersion
		}
		pod := &corev1.Pod{}
		if err := tester.Reader.Get(context.Background(), client.ObjectKey{Namespace: hsm.Namespace, Name: "hsm-yubi-1-abc"}, pod); err != nil {
			t.Fatal(err)
		}
		pod.Spec.Containers = []corev1.Container{{Name: "connector"}, {
			Name: "broker-softhsm", Env: []corev1.EnvVar{{Name: "SOFTHSM_PIN_SECRET_VERSION", Value: version}},
		}}
		if err := tester.Reader.(client.Client).Update(context.Background(), pod); err != nil {
			t.Fatal(err)
		}
		_, err := tester.Pod(context.Background(), p)
		if old && !errors.Is(err, hsm.ErrRollingOut) || !old && err != nil {
			t.Errorf("pod names PIN Secret version %s: %v, want rolling out only for an old version", version, err)
		}
	}
}

// TestTesterRefusesAVendorPodOfThePreviousProfile refuses the pod of a utimaco or nshield profile until it runs the
// profile's image, settings and files Secret: an edit keeps the old pod running until the connector rolls out, and a
// self test must not reach the previous HSM, nor give it the PIN.
func TestTesterRefusesAVendorPodOfThePreviousProfile(t *testing.T) {
	for _, vendor := range []string{v1alpha1.HsmVendorUtimaco, v1alpha1.HsmVendorNShield} {
		running := vendorProfile(vendor)
		running.Name = "yubi-1"
		for name, edit := range map[string]func(*v1alpha1.HsmProfile){
			"unchanged":    func(*v1alpha1.HsmProfile) {},
			"image":        func(p *v1alpha1.HsmProfile) { p.Image = strings.Replace(p.Image, ":1.0@", ":1.1@", 1) },
			"files Secret": func(p *v1alpha1.HsmProfile) { p.FilesRef = "hsm-yubi-1-files-2" },
			"host settings": func(p *v1alpha1.HsmProfile) {
				p.Settings = map[string]string{"host": "other.example.internal", "esn": "1234-ABCD-5678", "knetiHash": "0123456789abcdef0123456789abcdef01234567"}
			},
		} {
			if vendor == v1alpha1.HsmVendorUtimaco && name == "host settings" {
				continue
			}
			tester := newTesterOf(t, &fakeProvider{}, true, corev1.PodSpec{})
			version := ""
			for _, ref := range []string{running.FilesRef, "hsm-yubi-1-files-2"} {
				secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: hsm.Namespace, Name: ref, UID: "uid-" + types.UID(ref)}}
				if err := tester.Reader.(client.Client).Create(context.Background(), secret); err != nil {
					t.Fatal(err)
				}
				if ref == running.FilesRef {
					version = string(secret.UID) + "/" + secret.ResourceVersion
				}
			}
			c, err := hsm.Render(running, images, version)
			if err != nil {
				t.Fatal(err)
			}
			pod := &corev1.Pod{}
			if err := tester.Reader.Get(context.Background(), client.ObjectKey{Namespace: hsm.Namespace, Name: "hsm-yubi-1-abc"}, pod); err != nil {
				t.Fatal(err)
			}
			pod.Spec.NodeSelector = c.Spec.NodeSelector
			pod.Spec.Containers = append([]corev1.Container{{Name: "connector"}}, c.Spec.Sidecars...)
			if err := tester.Reader.(client.Client).Update(context.Background(), pod); err != nil {
				t.Fatal(err)
			}
			p := running
			p.Settings = maps.Clone(running.Settings)
			edit(&p)
			_, err = tester.Pod(context.Background(), p)
			if name == "unchanged" && err != nil || name != "unchanged" && !errors.Is(err, hsm.ErrRollingOut) {
				t.Errorf("%s, %s changed: %v, want rolling out unless unchanged", vendor, name, err)
			}
		}
	}
}

func TestSelfTestGeneratesSignsAndDestroysAThrowawayKey(t *testing.T) {
	provider := &fakeProvider{routes: []string{"route-1"}}
	tester := newTester(t, provider, true)
	if token, err := tester.SelfTest(context.Background(), testPod(t, tester), "yubi-1", testPIN); err != nil || token != "route-1" {
		t.Fatalf("self test: %q, %v; want route-1 tested", token, err)
	}
	if len(provider.created) != 1 || !strings.HasPrefix(provider.created[0], "appliance-self-test-") {
		t.Errorf("created %v, want one throwaway key", provider.created)
	}
	if len(provider.labels) != 1 || !strings.Contains(provider.labels[0], provider.created[0]) {
		t.Errorf("labels %v, want the throwaway label", provider.labels)
	}
	slices.Sort(provider.destroyed)
	if !slices.Equal(provider.destroyed, []string{"private", "public"}) {
		t.Errorf("destroyed %v, want both halves of the key pair", provider.destroyed)
	}
	if len(provider.pins) == 0 || slices.ContainsFunc(provider.pins, func(p string) bool { return p != testPIN }) {
		t.Errorf("token attributes carried the PINs %d times, not all the stored one", len(provider.pins))
	}
}

func TestSelfTestReportsTheStepThatFailed(t *testing.T) {
	failing := &fakeProvider{routes: []string{"route-1"}, failSign: true}
	tester := newTester(t, failing, true)
	_, err := tester.SelfTest(context.Background(), testPod(t, tester), "yubi-1", testPIN)
	var failed *hsm.SelfTestError
	if !errors.As(err, &failed) || failed.Step != hsm.StepSign {
		t.Fatalf("self test with a failing sign: %v, want the sign step", err)
	}
	if strings.Contains(err.Error(), testPIN) || strings.Contains(err.Error(), "CKR_") {
		t.Errorf("the error carries the PIN or the provider's text: %v", err)
	}
	slices.Sort(failing.destroyed)
	if !slices.Equal(failing.destroyed, []string{"private", "public"}) {
		t.Errorf("destroyed %v after a failed sign, want both halves", failing.destroyed)
	}

	stuck := &fakeProvider{routes: []string{"route-1"}, failSign: true, failDestroy: true}
	tester = newTester(t, stuck, true)
	_, err = tester.SelfTest(context.Background(), testPod(t, tester), "yubi-1", testPIN)
	if !errors.As(err, &failed) || failed.Step != hsm.StepDestroy || !strings.Contains(err.Error(), "before it") {
		t.Errorf("self test with a failing sign and destroy: %v, want the destroy step with the sign's failure", err)
	}

	tester = newTester(t, &fakeProvider{}, true)
	_, err = tester.SelfTest(context.Background(), testPod(t, tester), "yubi-1", testPIN)
	if !errors.As(err, &failed) || failed.Step != hsm.StepToken {
		t.Errorf("self test without a token: %v, want the token step", err)
	}
}

// TestSelfTestTakesTheFirstOfSeveralTokens: a profile may publish a token per Utimaco cluster or nShield softcard; the
// self test tests the first by name and says which.
func TestSelfTestTakesTheFirstOfSeveralTokens(t *testing.T) {
	provider := &fakeProvider{routes: []string{"route-b", "route-a", "route-c"}}
	tester := newTester(t, provider, true)
	token, err := tester.SelfTest(context.Background(), testPod(t, tester), "yubi-1", testPIN)
	if err != nil || token != "route-a" {
		t.Fatalf("self test: %q, %v; want route-a tested", token, err)
	}
	if !slices.Equal(provider.tokens, []string{"route-a"}) {
		t.Errorf("keys created on tokens %v, want route-a only", provider.tokens)
	}
}
