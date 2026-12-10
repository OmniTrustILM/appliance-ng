package hsm

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1alpha1 "github.com/OmniTrustILM/appliance-ng/api/v1alpha1"
)

// Steps of the self test, as SelfTestError reports them.
const (
	// StepToken reaches the profile's token: the provider answers and its broker publishes a token.
	StepToken    = "token"
	StepGenerate = "generate"
	StepSign     = "sign"
	StepDestroy  = "destroy"
)

const (
	// TestTimeout bounds a token read followed by a self test, with the destruction of its key pair.
	TestTimeout = tokenTimeout + selfTestTimeout + destroyTimeout
	// SelfTestLabelPrefix starts the label of the throwaway key pair of a self test.
	SelfTestLabelPrefix = "appliance-self-test-"
	// selfTestTimeout bounds a self test; generating a key on a YubiHSM takes seconds.
	selfTestTimeout = 90 * time.Second
	// destroyTimeout bounds the destruction of the throwaway key pair, which runs even once the test ran out of time.
	destroyTimeout = 30 * time.Second
	// cryptographyAPI is the base path of the provider's cryptography API.
	cryptographyAPI = "/v2/cryptographyProvider"
	// answerLimit bounds an answer of the provider.
	answerLimit = 1 << 20
	// selfTestAlgorithm is the algorithm of the throwaway key pair, which every supported vendor offers.
	selfTestAlgorithm = "ECDSA"
)

var (
	// ErrNotRunning is the answer of a Tester while the profile's connector has no pod.
	ErrNotRunning = errors.New("the connector of the hsm profile has no pod")
	// ErrRollingOut is the answer of a Tester while the profile's connector runs a pod of another revision or
	// placement than the profile's.
	ErrRollingOut = errors.New("the connector of the hsm profile is rolling out")
)

// SelfTestError is a self test that failed at Step; Err never carries the PIN or the provider's answer.
type SelfTestError struct {
	Step string
	Err  error
}

func (e *SelfTestError) Error() string { return "hsm self test, step " + e.Step + ": " + e.Err.Error() }

func (e *SelfTestError) Unwrap() error { return e.Err }

// Tester tests a profile through the pod of its connector: it reads the token status as the controller does and runs
// a self test against the provider's cryptography API, without ILM Core. A test resolves the pod once with Pod and
// runs each step against it.
type Tester struct {
	Reader client.Reader
	// Forward opens a forward to port of the pod namespace/pod and returns its base URL and the function closing it.
	Forward func(ctx context.Context, namespace, pod string, port int) (string, func(), error)
}

// Pod returns the pod of p's connector, once its Deployment has rolled out its current revision, the pod runs the
// broker of p's vendor with p's placement, for a USB profile, runs on the node p names, for a SoftHSM profile, names
// its current PIN Secret and, for a utimaco or nshield profile, runs its image, settings and files. It fails with
// ErrNotRunning while there is no pod and with ErrRollingOut while the pod is not yet the one of p.
func (t Tester) Pod(ctx context.Context, p v1alpha1.HsmProfile) (*corev1.Pod, error) {
	deploy, err := deployment(ctx, t.Reader, "hsm-"+p.Name)
	if err != nil {
		return nil, err
	}
	if deploy == nil {
		return nil, ErrNotRunning
	}
	if deploy.Status.ObservedGeneration != deploy.Generation || deploy.Status.UpdatedReplicas != deploy.Status.Replicas {
		return nil, ErrRollingOut
	}
	pod, err := deploymentPod(ctx, t.Reader, deploy)
	switch {
	case err != nil:
		return nil, err
	case pod == nil:
		return nil, ErrNotRunning
	case !runsProfile(pod, p), p.Kind == v1alpha1.HsmKindUSB && pod.Spec.NodeName != NodeName(p.Node):
		return nil, ErrRollingOut
	}
	version, err := secretVersion(ctx, t.Reader, p)
	if err != nil {
		return nil, err
	}
	if !runsRevision(pod, p, version) {
		return nil, ErrRollingOut
	}
	return pod, nil
}

// runsRevision tells whether the broker of pod follows the version of p's Secret and, for a utimaco or nshield
// profile, runs p's image with p's settings and files Secret: an edit of these leaves the Deployment rolled out while
// the old pod still runs.
func runsRevision(pod *corev1.Pod, p v1alpha1.HsmProfile, version string) bool {
	if !isVendorImage(p.Vendor) {
		env := secretEnv(p.Vendor)
		return env == "" || brokerEnv(pod, p.Vendor, env) == version
	}
	want, err := vendorBroker(p, networkPort, version)
	if err != nil {
		return false
	}
	i := slices.IndexFunc(pod.Spec.Containers, func(c corev1.Container) bool { return c.Name == want.Name })
	if i < 0 {
		return false
	}
	got := pod.Spec.Containers[i]
	return got.Image == want.Image &&
		!slices.ContainsFunc(want.Env, func(e corev1.EnvVar) bool { return !slices.Contains(got.Env, e) }) &&
		slices.ContainsFunc(got.VolumeMounts, func(m corev1.VolumeMount) bool { return m.Name == filesVolume(p) })
}

// brokerEnv returns the value of the environment variable name of the broker of vendor in pod.
func brokerEnv(pod *corev1.Pod, vendor, name string) string {
	for _, c := range pod.Spec.Containers {
		if c.Name != "broker-"+vendor {
			continue
		}
		for _, e := range c.Env {
			if e.Name == name {
				return e.Value
			}
		}
	}
	return ""
}

// runsProfile tells whether pod has the broker of p's vendor and p's placement: a change of either keeps the
// Deployment's generation rolled out while its old pod still terminates. Other node selector entries come from the
// platform's settings.
func runsProfile(pod *corev1.Pod, p v1alpha1.HsmProfile) bool {
	if !slices.ContainsFunc(pod.Spec.Containers, func(c corev1.Container) bool { return c.Name == "broker-"+p.Vendor }) {
		return false
	}
	want := nodeSelector(p)
	for key, value := range pod.Spec.NodeSelector {
		if (key == corev1.LabelHostname || strings.HasPrefix(key, v1alpha1.TagLabelPrefix)) && want[key] != value {
			return false
		}
	}
	for key, value := range want {
		if pod.Spec.NodeSelector[key] != value {
			return false
		}
	}
	return true
}

// Token returns the provider's status of profile's token in pod.
func (t Tester) Token(ctx context.Context, pod *corev1.Pod, profile string) (string, error) {
	return HealthTokens{Forward: t.Forward}.Token(ctx, pod, profile)
}

// SelfTest generates a throwaway ECDSA key pair on a token of profile in pod with pin, signs a message with it and
// destroys it. Of several tokens it tests the first by name. It returns the token it tested, once chosen, and fails
// with a *SelfTestError.
func (t Tester) SelfTest(ctx context.Context, pod *corev1.Pod, profile, pin string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, selfTestTimeout)
	defer cancel()
	base, stop, err := t.Forward(ctx, pod.Namespace, pod.Name, providerPort)
	if err != nil {
		return "", &SelfTestError{Step: StepToken, Err: err}
	}
	defer stop()
	p := &provider{base: base}
	scope, token, err := p.tokenScope(ctx, profile, pin)
	if err != nil {
		return "", &SelfTestError{Step: StepToken, Err: err}
	}
	return token, p.generateAndSign(ctx, scope)
}

// attribute is a request attribute of the provider's API.
type attribute struct {
	UUID        string    `json:"uuid"`
	Name        string    `json:"name"`
	ContentType string    `json:"contentType"`
	Version     string    `json:"version,omitempty"`
	Content     []content `json:"content,omitempty"`
}

type content struct {
	ContentType string `json:"contentType,omitempty"`
	Data        any    `json:"data"`
}

// definition is an attribute definition the provider publishes. Its version is a number, unlike a request
// attribute's.
type definition struct {
	UUID        string    `json:"uuid"`
	Name        string    `json:"name"`
	ContentType string    `json:"contentType"`
	Content     []content `json:"content,omitempty"`
	Properties  struct {
		Required bool `json:"required"`
	} `json:"properties"`
}

type definitions map[string]definition

func (d definitions) set(name string, value any) (attribute, error) {
	def, ok := d[name]
	if !ok {
		return attribute{}, fmt.Errorf("the provider publishes no attribute %s", name)
	}
	return attribute{UUID: def.UUID, Name: name, ContentType: def.ContentType, Version: "v3",
		Content: []content{{ContentType: def.ContentType, Data: value}}}, nil
}

// values are the values a definition offers.
func (d definitions) values(name string) []any {
	var out []any
	for _, c := range d[name].Content {
		out = append(out, c.Data)
	}
	return out
}

// scope addresses the token, and for an operation on a key the key.
type scope struct {
	TokenAttributes        []attribute      `json:"tokenAttributes"`
	TokenProfileAttributes []attribute      `json:"tokenProfileAttributes"`
	KeyMeta                []map[string]any `json:"keyMeta,omitempty"`
}

func (s scope) key(meta []map[string]any) scope {
	s.KeyMeta = meta
	return s
}

// provider calls the cryptography API of one provider.
type provider struct{ base string }

// tokenScope returns the token attributes of the first token of profile by name, with pin as the secret Core would
// resolve, and that token.
func (p *provider) tokenScope(ctx context.Context, profile, pin string) (scope, string, error) {
	defs, err := p.definitions(ctx, http.MethodGet, cryptographyAPI+"/tokens/attributes", nil)
	if err != nil {
		return scope{}, "", err
	}
	chosen, err := defs.set("profile", profile)
	if err != nil {
		return scope{}, "", err
	}
	secret, err := defs.set("pin", map[string]any{
		"uuid": "00000000-0000-0000-0000-000000000000", "name": "hsm-" + profile + "-pin", "resource": "secrets",
		"content": map[string]any{"type": "generic", "content": pin},
	})
	if err != nil {
		return scope{}, "", err
	}
	var routes struct {
		Content []struct {
			Data string `json:"data"`
		} `json:"content"`
	}
	err = p.call(ctx, http.MethodPost, "/v2/attributes/callback", map[string]any{
		"connectorInterface": "cryptography", "interfaceVersion": "v2", "attributeUuid": defs["token"].UUID,
		"attributeName": "token", "contextAttributes": []attribute{}, "currentAttributes": []attribute{chosen},
	}, &routes)
	if err != nil {
		return scope{}, "", err
	}
	if len(routes.Content) == 0 {
		return scope{}, "", errors.New("the broker publishes no token")
	}
	names := make([]string, 0, len(routes.Content))
	for _, r := range routes.Content {
		names = append(names, r.Data)
	}
	first := slices.Min(names)
	token, err := defs.set("token", first)
	if err != nil {
		return scope{}, "", err
	}
	return scope{TokenAttributes: []attribute{chosen, secret, token}, TokenProfileAttributes: []attribute{}}, first, nil
}

// generateAndSign generates a throwaway key pair in s, signs with it and destroys it, also after a failed sign.
func (p *provider) generateAndSign(ctx context.Context, s scope) (err error) {
	attrs, label, err := p.keyAttributes(ctx, s)
	if err != nil {
		return &SelfTestError{Step: StepGenerate, Err: err}
	}
	var created struct {
		PrivateKeyData struct {
			KeyMeta []map[string]any `json:"keyMeta"`
		} `json:"privateKeyData"`
		PublicKeyData struct {
			KeyMeta []map[string]any `json:"keyMeta"`
		} `json:"publicKeyData"`
	}
	err = p.call(ctx, http.MethodPost, cryptographyAPI+"/keys", struct {
		scope
		KeyRequestType      string      `json:"keyRequestType"`
		ExecutionMode       string      `json:"executionMode"`
		KeyCreationID       string      `json:"keyCreationId"`
		CreateKeyAttributes []attribute `json:"createKeyAttributes"`
	}{s, "keyPair", "synchronous", label, attrs}, &created)
	if err != nil {
		return &SelfTestError{Step: StepGenerate, Err: err}
	}
	defer func() {
		destroyErr := p.destroy(ctx, s, created.PublicKeyData.KeyMeta, created.PrivateKeyData.KeyMeta)
		if destroyErr == nil {
			return
		}
		// A key left on the token outweighs the failed sign, which stays in the error.
		if err != nil {
			destroyErr = fmt.Errorf("%w; before it: %w", destroyErr, err)
		}
		err = &SelfTestError{Step: StepDestroy, Err: destroyErr}
	}()
	if err := p.sign(ctx, s.key(created.PrivateKeyData.KeyMeta)); err != nil {
		return &SelfTestError{Step: StepSign, Err: err}
	}
	return nil
}

// keyAttributes returns the attributes of a throwaway ECDSA key pair on the first curve the token offers, and its
// label.
func (p *provider) keyAttributes(ctx context.Context, s scope) ([]attribute, string, error) {
	defs, err := p.definitions(ctx, http.MethodPost, cryptographyAPI+"/keys/create/attributes", struct {
		scope
		KeyRequestType string `json:"keyRequestType"`
	}{s, "keyPair"})
	if err != nil {
		return nil, "", err
	}
	algorithm, err := defs.set("keyAlgorithm", selfTestAlgorithm)
	if err != nil {
		return nil, "", err
	}
	// The algorithm's parameters are a group the provider resolves for the chosen algorithm.
	if spec, ok := defs["keySpec"]; ok {
		var group struct {
			Attributes []definition `json:"attributes"`
		}
		err := p.call(ctx, http.MethodPost, "/v2/attributes/callback", map[string]any{
			"connectorInterface": "cryptography", "interfaceVersion": "v2", "attributeUuid": spec.UUID,
			"attributeName": "keySpec", "currentAttributes": []attribute{algorithm},
			"contextAttributes": []any{map[string]any{"scope": "tokens", "attributes": s.TokenAttributes}},
		}, &group)
		if err != nil {
			return nil, "", err
		}
		for _, d := range group.Attributes {
			defs[d.Name] = d
		}
	}
	curves := defs.values("ecCurve")
	if len(curves) == 0 {
		return nil, "", fmt.Errorf("the token offers no %s curve", selfTestAlgorithm)
	}
	curve, err := defs.set("ecCurve", curves[0])
	if err != nil {
		return nil, "", err
	}
	b := make([]byte, 8)
	_, _ = rand.Read(b) // crypto/rand.Read never returns an error.
	label := SelfTestLabelPrefix + hex.EncodeToString(b)
	attrs := []attribute{algorithm, curve}
	if _, ok := defs["keyLabel"]; ok {
		named, _ := defs.set("keyLabel", label)
		attrs = append(attrs, named)
	}
	return attrs, label, nil
}

// sign signs a message with the key of s, with the first value of every signature attribute the provider requires.
func (p *provider) sign(ctx context.Context, s scope) error {
	defs, err := p.definitions(ctx, http.MethodPost, cryptographyAPI+"/operations/sign/attributes", s)
	if err != nil {
		return err
	}
	attrs := []attribute{}
	for name, def := range defs {
		if values := defs.values(name); def.Properties.Required && len(values) > 0 {
			a, _ := defs.set(name, values[0])
			attrs = append(attrs, a)
		}
	}
	var out struct {
		Signatures []map[string]any `json:"signatures"`
	}
	err = p.call(ctx, http.MethodPost, cryptographyAPI+"/operations/sign", struct {
		scope
		ExecutionMode       string              `json:"executionMode"`
		SignatureAttributes []attribute         `json:"signatureAttributes"`
		Data                []map[string]string `json:"data"`
	}{s, "synchronous", attrs, []map[string]string{{"identifier": "d1", "data": base64.StdEncoding.EncodeToString([]byte("appliance hsm self test"))}}}, &out)
	if err != nil {
		return err
	}
	if len(out.Signatures) != 1 {
		return fmt.Errorf("the provider answered %d signatures for one message", len(out.Signatures))
	}
	return nil
}

// destroy destroys the keys of s with metas, each that was created, even once ctx is done.
func (p *provider) destroy(ctx context.Context, s scope, metas ...[]map[string]any) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), destroyTimeout)
	defer cancel()
	var errs []error
	for _, meta := range metas {
		if len(meta) == 0 {
			continue
		}
		errs = append(errs, p.call(ctx, http.MethodPost, cryptographyAPI+"/keys/destroy", struct {
			scope
			ExecutionMode string `json:"executionMode"`
		}{s.key(meta), "synchronous"}, nil))
	}
	return errors.Join(errs...)
}

func (p *provider) definitions(ctx context.Context, method, path string, in any) (definitions, error) {
	var list []definition
	if err := p.call(ctx, method, path, in, &list); err != nil {
		return nil, err
	}
	defs := definitions{}
	for _, d := range list {
		defs[d.Name] = d
	}
	return defs, nil
}

// call sends in to path and decodes the answer into out. Its errors name the path and the status, never the body of
// the request or of the answer.
func (p *provider) call(ctx context.Context, method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		data, err := json.Marshal(in)
		if err != nil {
			return fmt.Errorf("encode %s: %w", path, err)
		}
		body = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, p.base+path, body)
	if err != nil {
		return fmt.Errorf("build %s: %w", path, err)
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return fmt.Errorf("call %s: %w", path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return fmt.Errorf("%s answered %d", path, resp.StatusCode)
	}
	if out == nil {
		return nil
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, answerLimit)).Decode(out); err != nil {
		return fmt.Errorf("decode the answer of %s", path)
	}
	return nil
}
