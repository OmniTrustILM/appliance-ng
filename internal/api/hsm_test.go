package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/OmniTrustILM/appliance-ng/api/v1alpha1"
	"github.com/OmniTrustILM/appliance-ng/internal/hsm"
)

const (
	pathHsm     = "/appliance/api/v1/hsm"
	hsmPIN      = "0001hsm-PIN-that-must-stay-inside"
	hsmPINNext  = "0001hsm-PIN-the-second"
	hsmSoftPIN  = "softhsm-PIN-that-must-stay-inside"
	testHsmNode = "appliance.example.com"
)

func hsmSecret(t *testing.T, name string) *corev1.Secret {
	t.Helper()
	secret := &corev1.Secret{}
	err := testClient.Get(context.Background(), client.ObjectKey{Namespace: hsm.Namespace, Name: name}, secret)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return secret
}

func usbProfile(name string, pin *string) HsmProfileUpdate {
	return HsmProfileUpdate{Name: name, Kind: Usb, Vendor: Yubihsm, Node: ptr(testHsmNode), Pin: pin}
}

func serialProfile(name, serial string, pin *string) HsmProfileUpdate {
	p := usbProfile(name, pin)
	p.Serial = ptr(serial)
	return p
}

func softProfile(name string, pin *string) HsmProfileUpdate {
	return HsmProfileUpdate{Name: name, Kind: Network, Vendor: Softhsm, Pin: pin}
}

func hsmList(t *testing.T, h *harness, s *session) (HsmList, string) {
	t.Helper()
	rec := h.request(http.MethodGet, pathHsm, nil, s)
	wantStatus(t, rec, http.StatusOK)
	var list HsmList
	decode(t, rec, &list)
	return list, rec.Body.String()
}

// putHsm replaces the HSM profiles with items, made from the version GET answers.
func putHsm(t *testing.T, h *harness, s *session, items []HsmProfileUpdate) *httptest.ResponseRecorder {
	t.Helper()
	list, _ := hsmList(t, h, s)
	return h.request(http.MethodPut, pathHsm, HsmUpdate{Items: items, Version: list.Version}, s)
}

// TestHsmAPINeverReturnsPIN writes each PIN to the profile's Secret and references it from the spec, and never returns
// a PIN in an answer, the audit log or the log.
func TestHsmAPINeverReturnsPIN(t *testing.T) {
	h := newHarness(t)
	s := h.signIn()
	createAppliance(t, v1alpha1.SetupComplete)
	var answers strings.Builder

	body := HsmUpdate{Items: []HsmProfileUpdate{usbProfile("yubi-1", ptr(hsmPIN)), softProfile("soft", ptr(hsmSoftPIN))}}
	rec := putHsm(t, h, s, body.Items)
	wantStatus(t, rec, http.StatusAccepted)
	answers.Write(rec.Body.Bytes())
	for name, pin := range map[string]string{"hsm-yubi-1-pin": hsmPIN, "hsm-soft-pin": hsmSoftPIN} {
		if secret := hsmSecret(t, name); secret == nil || string(secret.Data[hsm.PINKey]) != pin {
			t.Errorf("secret %s does not hold the PIN", name)
		}
	}
	spec := getAppliance(t).Spec.Hsm
	if len(spec) != 2 || !reflect.DeepEqual(spec[0], v1alpha1.HsmProfile{Name: "yubi-1", Kind: "usb", Vendor: "yubihsm", Node: testHsmNode, SecretRef: "hsm-yubi-1-pin"}) ||
		!reflect.DeepEqual(spec[1], v1alpha1.HsmProfile{Name: "soft", Kind: "network", Vendor: "softhsm", SecretRef: "hsm-soft-pin"}) {
		t.Fatalf("spec.hsm %+v", spec)
	}
	if e := h.entry(string(AuditEntryActionHsmSet)); e.Details["profiles"] != "soft,yubi-1" || len(e.Paths) != 1 || e.Paths[0] != "spec.hsm" {
		t.Errorf("audit entry %+v, want the profiles and the path", e)
	}

	setStatus(t, func(st *v1alpha1.ApplianceStatus) {
		st.Hsm = []v1alpha1.HsmProfileStatus{{Name: "yubi-1", Available: true, DevicePresent: ptr(true), Token: "UP"}}
	})
	list, raw := hsmList(t, h, s)
	answers.WriteString(raw)
	if len(list.Items) != 2 || !list.Items[0].PinSet || !list.Items[1].PinSet {
		t.Fatalf("profiles %+v, want both with the PIN set", list.Items)
	}
	if st := list.Items[0].Status; st == nil || !st.Available || st.Token == nil || *st.Token != "UP" {
		t.Errorf("status of yubi-1 %+v, want the observed state", st)
	}
	if list.Items[1].Status != nil {
		t.Errorf("status of soft %+v, want none before the manager checks it", list.Items[1].Status)
	}

	// An edit without a PIN keeps the stored one; a new PIN replaces it.
	body.Items[0].Pin, body.Items[1].Pin = nil, nil
	wantStatus(t, putHsm(t, h, s, body.Items), http.StatusAccepted)
	if secret := hsmSecret(t, "hsm-yubi-1-pin"); secret == nil || string(secret.Data[hsm.PINKey]) != hsmPIN {
		t.Error("an edit without a PIN changed the stored one")
	}
	body.Items[0].Pin = ptr(hsmPINNext)
	wantStatus(t, putHsm(t, h, s, body.Items), http.StatusAccepted)
	if secret := hsmSecret(t, "hsm-yubi-1-pin"); secret == nil || string(secret.Data[hsm.PINKey]) != hsmPINNext {
		t.Error("a new PIN was not stored")
	}
	if e := h.entry(string(AuditEntryActionHsmSet)); e.Details["profiles"] != "yubi-1" {
		t.Errorf("audit entry %+v, want only the profile whose PIN changed", e)
	}

	// A removed profile's PIN Secret is marked for the HSM controller to delete.
	wantStatus(t, putHsm(t, h, s, []HsmProfileUpdate{softProfile("soft", nil)}), http.StatusAccepted)
	if secret := hsmSecret(t, "hsm-yubi-1-pin"); secret == nil || secret.Annotations[hsm.UnreferencedAnnotation] == "" {
		t.Error("the PIN Secret of a removed profile is not marked unreferenced")
	}
	if got := getAppliance(t).Spec.Hsm; len(got) != 1 || got[0].Name != "soft" {
		t.Errorf("spec.hsm %+v, want soft alone", got)
	}

	for _, path := range []string{"/appliance/api/v1/appliance", "/appliance/api/v1/status", "/appliance/api/v1/audit?limit=100"} {
		rec := h.request(http.MethodGet, path, nil, s)
		wantStatus(t, rec, http.StatusOK)
		answers.Write(rec.Body.Bytes())
	}
	for _, pin := range []string{hsmPIN, hsmPINNext, hsmSoftPIN} {
		if strings.Contains(answers.String(), pin) {
			t.Errorf("an answer holds a PIN: %s", answers.String())
		}
		if strings.Contains(h.logs.String(), pin) {
			t.Error("the log holds a PIN")
		}
		for _, e := range h.entries() {
			for _, v := range e.Details {
				if strings.Contains(v, pin) {
					t.Errorf("audit entry %+v holds a PIN", e)
				}
			}
		}
	}
}

// TestHsmPutRefusals answers a profile that breaks a rule with 400 and its field, and changes nothing.
func TestHsmPutRefusals(t *testing.T) {
	h := newHarness(t)
	s := h.signIn()
	createAppliance(t, v1alpha1.SetupComplete)
	wantStatus(t, putHsm(t, h, s, []HsmProfileUpdate{softProfile("soft", ptr(hsmSoftPIN))}), http.StatusAccepted)

	badName := usbProfile("Yubi_1", ptr(hsmPIN))
	unknownNode := usbProfile("yubi-1", ptr(hsmPIN))
	unknownNode.Node = ptr("other.example.com")
	wrongVendor := softProfile("yubi-1", ptr(hsmPIN))
	wrongVendor.Vendor = Yubihsm
	badKind := softProfile("yubi-1", ptr(hsmPIN))
	badKind.Kind = "serial"
	for _, tc := range []struct {
		name  string
		items []HsmProfileUpdate
		field string
	}{
		{"new profile without a PIN", []HsmProfileUpdate{softProfile("soft", nil), usbProfile("yubi-1", nil)}, "items[1].pin"},
		{"empty PIN", []HsmProfileUpdate{usbProfile("yubi-1", ptr(""))}, "items[0].pin"},
		{"name", []HsmProfileUpdate{badName}, "items[0].name"},
		{"unknown node", []HsmProfileUpdate{softProfile("soft", nil), unknownNode}, "items[1].node"},
		{"wrong vendor", []HsmProfileUpdate{wrongVendor}, "items[0].vendor"},
		{"kind", []HsmProfileUpdate{badKind}, "items[0].kind"},
		{"duplicate", []HsmProfileUpdate{softProfile("soft", nil), softProfile("soft", nil)}, "items[1].name"},
		{"name the provider reserves", []HsmProfileUpdate{softProfile("soft", nil), softProfile("liveness", ptr(hsmSoftPIN))}, "items[1].name"},
		{"softhsm PIN changed", []HsmProfileUpdate{softProfile("soft", ptr(hsmPINNext))}, "items[0].pin"},
		{"two usb profiles on a node without serials", []HsmProfileUpdate{usbProfile("yubi-1", ptr(hsmPIN)), usbProfile("yubi-2", ptr(hsmPIN))}, "items[0].serial"},
		{"serial", []HsmProfileUpdate{serialProfile("yubi-1", "0012-345678", ptr(hsmPIN))}, "items[0].serial"},
	} {
		rec := putHsm(t, h, s, tc.items)
		wantStatus(t, rec, http.StatusBadRequest)
		var e Error
		decode(t, rec, &e)
		if e.Field == nil || *e.Field != tc.field || e.Message == "" {
			t.Errorf("%s: answer %+v, want field %s", tc.name, e, tc.field)
		}
	}
	if got := getAppliance(t).Spec.Hsm; len(got) != 1 || got[0].Name != "soft" {
		t.Errorf("spec.hsm %+v after refusals, want it unchanged", got)
	}
	if hsmSecret(t, "hsm-yubi-1-pin") != nil {
		t.Error("a refused profile's PIN was stored")
	}
	if secret := hsmSecret(t, "hsm-soft-pin"); secret == nil || string(secret.Data[hsm.PINKey]) != hsmSoftPIN {
		t.Error("the PIN of the softhsm profile changed")
	}
	// The stored PIN sent again is no change.
	wantStatus(t, putHsm(t, h, s, []HsmProfileUpdate{softProfile("soft", ptr(hsmSoftPIN))}), http.StatusAccepted)
	wantStatus(t, h.request(http.MethodPut, pathHsm, map[string]any{"items": make([]HsmProfileUpdate, 17)}, s), http.StatusBadRequest)

	deleteAppliance(t)
	wantCode(t, h.request(http.MethodGet, pathHsm, nil, s), http.StatusConflict, codeNotSetUp)
	wantCode(t, h.request(http.MethodPut, pathHsm, HsmUpdate{Items: []HsmProfileUpdate{}, Version: "any"}, s), http.StatusConflict, codeNotSetUp)
}

// TestHsmPutRefusesANewUSBPlacementDuringASystemUpdate refuses to place a usb profile on a node while a system update,
// which may have been admitted without seeing it, reboots the nodes; other saves go on.
func TestHsmPutRefusesANewUSBPlacementDuringASystemUpdate(t *testing.T) {
	h := newHarness(t)
	s := h.signIn()
	createAppliance(t, v1alpha1.SetupComplete)
	wantStatus(t, putHsm(t, h, s, []HsmProfileUpdate{usbProfile("yubi-1", ptr(hsmPIN))}), http.StatusAccepted)
	setStatus(t, func(st *v1alpha1.ApplianceStatus) {
		st.Update = &v1alpha1.UpdateStatus{Kind: v1alpha1.UpdateKindSystem, From: "1.0.0", To: "1.1.0", Step: "backup", StartedAt: metav1.Now()}
	})
	twoOnANode := []HsmProfileUpdate{serialProfile("yubi-1", "0012345678", nil), serialProfile("yubi-2", "0012345679", ptr(hsmPINNext))}
	wantCode(t, putHsm(t, h, s, twoOnANode), http.StatusConflict, "update_running")
	wantStatus(t, putHsm(t, h, s, []HsmProfileUpdate{usbProfile("yubi-1", nil), softProfile("soft", ptr(hsmSoftPIN))}), http.StatusAccepted)
	setStatus(t, func(st *v1alpha1.ApplianceStatus) { st.Update.Kind = "platform" })
	wantStatus(t, putHsm(t, h, s, twoOnANode), http.StatusAccepted)
}

// TestHsmPutRefusesANewSerialDuringASystemUpdate refuses a new serial of a usb profile on its node while a system
// update reboots the nodes: the profile asks for the resource of another device.
func TestHsmPutRefusesANewSerialDuringASystemUpdate(t *testing.T) {
	h := newHarness(t)
	s := h.signIn()
	createAppliance(t, v1alpha1.SetupComplete)
	wantStatus(t, putHsm(t, h, s, []HsmProfileUpdate{serialProfile("yubi-1", "0012345678", ptr(hsmPIN))}), http.StatusAccepted)
	setStatus(t, func(st *v1alpha1.ApplianceStatus) {
		st.Update = &v1alpha1.UpdateStatus{Kind: v1alpha1.UpdateKindSystem, From: "1.0.0", To: "1.1.0", Step: "backup", StartedAt: metav1.Now()}
	})
	wantCode(t, putHsm(t, h, s, []HsmProfileUpdate{serialProfile("yubi-1", "0012345679", nil)}), http.StatusConflict, "update_running")
	wantCode(t, putHsm(t, h, s, []HsmProfileUpdate{usbProfile("yubi-1", nil)}), http.StatusConflict, "update_running")
	wantStatus(t, putHsm(t, h, s, []HsmProfileUpdate{serialProfile("yubi-1", "0012345678", nil)}), http.StatusAccepted)
}

// staleUpdate is a cache that has not seen the update an API call just started.
type staleUpdate struct{ client.Client }

func (c staleUpdate) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	err := c.Client.Get(ctx, key, obj, opts...)
	if a, ok := obj.(*v1alpha1.Appliance); ok {
		a.Status.Update = nil
	}
	return err
}

// TestHsmPutSeesASystemUpdateTheCacheMissed refuses a new USB placement during a system update that the cache does
// not hold yet.
func TestHsmPutSeesASystemUpdateTheCacheMissed(t *testing.T) {
	h := newHarness(t)
	s := h.signIn()
	createAppliance(t, v1alpha1.SetupComplete)
	setStatus(t, func(st *v1alpha1.ApplianceStatus) {
		st.Update = &v1alpha1.UpdateStatus{Kind: v1alpha1.UpdateKindSystem, From: "1.0.0", To: "1.1.0", Step: "backup", StartedAt: metav1.Now()}
	})
	h.srv.deps.Client = staleUpdate{h.srv.deps.Client}
	wantCode(t, putHsm(t, h, s, []HsmProfileUpdate{usbProfile("yubi-1", ptr(hsmPIN))}), http.StatusConflict, "update_running")
	if got := getAppliance(t).Spec.Hsm; len(got) != 0 {
		t.Errorf("profiles %v after the refusal, want none", got)
	}
}

// fakeHsm answers the token status and the self test of every profile; each Pod call resolves a new pod.
type fakeHsm struct {
	token                     string
	podErr, tokenErr, testErr error
	pods                      int
	used                      []string
	selfTests                 []string
	// tested is the token the self test reports it tested.
	tested string
}

func (f *fakeHsm) Pod(_ context.Context, p v1alpha1.HsmProfile) (*corev1.Pod, error) {
	if f.podErr != nil {
		return nil, f.podErr
	}
	f.pods++
	return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: hsm.Namespace, Name: fmt.Sprintf("hsm-%s-%d", p.Name, f.pods)}}, nil
}

func (f *fakeHsm) Token(_ context.Context, pod *corev1.Pod, _ string) (string, error) {
	f.used = append(f.used, pod.Name)
	return f.token, f.tokenErr
}

func (f *fakeHsm) SelfTest(_ context.Context, pod *corev1.Pod, profile, pin string) (string, error) {
	f.used = append(f.used, pod.Name)
	f.selfTests = append(f.selfTests, profile+" with "+pin)
	return f.tested, f.testErr
}

func TestHsmTest(t *testing.T) {
	h := newHarness(t)
	s := h.signIn()
	createAppliance(t, v1alpha1.SetupComplete)
	path := pathHsm + "/yubi-1/test"
	wantStatus(t, h.request(http.MethodPost, path, nil, s), http.StatusServiceUnavailable)
	f := &fakeHsm{token: "UP"}
	h.srv.deps.Hsm = f
	wantStatus(t, h.request(http.MethodPost, path, nil, s), http.StatusNotFound)
	wantStatus(t, putHsm(t, h, s, []HsmProfileUpdate{usbProfile("yubi-1", ptr(hsmPIN))}), http.StatusAccepted)

	result := func(body any) HsmTestResult {
		t.Helper()
		rec := h.request(http.MethodPost, path, body, s)
		wantStatus(t, rec, http.StatusOK)
		if strings.Contains(rec.Body.String(), hsmPIN) {
			t.Errorf("the answer holds the PIN: %s", rec.Body)
		}
		var out HsmTestResult
		decode(t, rec, &out)
		return out
	}
	reason := func(r HsmTestResult) string {
		if r.Reason == nil {
			return ""
		}
		return string(*r.Reason)
	}

	if r := result(nil); !r.Ok || r.Token != "UP" || r.Reason != nil || len(f.selfTests) != 0 {
		t.Errorf("token test %+v, self tests %v", r, f.selfTests)
	}
	f.used = nil
	f.tested = "slot-0"
	if r := result(HsmTestRequest{SelfTest: ptr(true)}); !r.Ok || len(f.selfTests) != 1 || f.selfTests[0] != "yubi-1 with "+hsmPIN || deref(r.TestedToken) != "slot-0" {
		t.Errorf("self test %+v, self tests %d, want the tested token named", r, len(f.selfTests))
	}
	if len(f.used) != 2 || f.used[0] != f.used[1] {
		t.Errorf("token and self test ran against pods %v, want both against one", f.used)
	}
	if e := h.entry(string(AuditEntryActionHsmTest)); e.Details["name"] != "yubi-1" || e.Details["result"] != "ok" {
		t.Errorf("audit entry %+v", e)
	}
	f.testErr = &hsm.SelfTestError{Step: hsm.StepSign, Err: errors.New("sign answered 502")}
	if r := result(HsmTestRequest{SelfTest: ptr(true)}); r.Ok || reason(r) != "sign" {
		t.Errorf("failed self test %+v, want reason sign", r)
	}
	if e := h.entry(string(AuditEntryActionHsmTest)); e.Details["result"] != "sign" || e.Result != "failure" {
		t.Errorf("audit entry %+v, want the failure", e)
	}
	f.testErr = &hsm.SelfTestError{Step: hsm.StepToken, Err: errors.New("2 tokens")}
	if r := result(HsmTestRequest{SelfTest: ptr(true)}); reason(r) != "no_token" {
		t.Errorf("self test without one token %+v, want no_token", r)
	}
	f.token = "DOWN"
	if r := result(HsmTestRequest{SelfTest: ptr(true)}); r.Ok || reason(r) != "token_down" || r.Token != "DOWN" {
		t.Errorf("token down %+v", r)
	}
	f.podErr = hsm.ErrNotRunning
	if r := result(nil); reason(r) != "not_running" {
		t.Errorf("no pod %+v", r)
	}
	f.podErr = hsm.ErrRollingOut
	if r := result(HsmTestRequest{SelfTest: ptr(true)}); reason(r) != "rolling_out" {
		t.Errorf("pod of the previous placement %+v, want rolling_out", r)
	}
	f.podErr = errors.New("api server down")
	if rec := h.request(http.MethodPost, path, nil, s); rec.Code != http.StatusInternalServerError {
		t.Errorf("unreadable pod answered %d, want 500", rec.Code)
	}
	f.podErr, f.tokenErr = nil, errors.New("forward refused")
	if r := result(nil); reason(r) != "unreachable" {
		t.Errorf("unreachable %+v", r)
	}

	// The PIN Secret gone: the self test is not run.
	f.token, f.tokenErr, f.testErr = "UP", nil, nil
	if err := testClient.Delete(context.Background(), &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: hsm.Namespace, Name: "hsm-yubi-1-pin"}}); err != nil {
		t.Fatal(err)
	}
	runs := len(f.selfTests)
	if r := result(HsmTestRequest{SelfTest: ptr(true)}); reason(r) != "no_pin" || len(f.selfTests) != runs {
		t.Errorf("self test without a PIN %+v", r)
	}
	if strings.Contains(h.logs.String(), hsmPIN) {
		t.Error("the log holds the PIN")
	}
}

// TestHsmPutRefusedAfterWritingUndoesThePINs restores a replaced PIN and deletes a created PIN Secret when the
// profiles turn invalid between the first check and the save, as when a node leaves meanwhile.
func TestHsmPutRefusedAfterWritingUndoesThePINs(t *testing.T) {
	removeNode := false
	c := interceptor.NewClient(watchingClient(t), interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if err := c.Create(ctx, obj, opts...); err != nil || !removeNode || obj.GetName() != "hsm-yubi-1-pin" {
				return err
			}
			// The node leaves and the replaced PIN Secret is deleted meanwhile.
			if err := c.Delete(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: hsm.Namespace, Name: "hsm-yubi-0-pin"}}); err != nil {
				return err
			}
			a := getAppliance(t)
			a.Spec.Cluster.Nodes = a.Spec.Cluster.Nodes[:1]
			return c.Update(ctx, a)
		},
	})
	h := newHarnessAs(t, c)
	s := h.signIn()
	createAppliance(t, v1alpha1.SetupComplete)
	a := getAppliance(t)
	a.Spec.Cluster.Nodes = append(a.Spec.Cluster.Nodes, v1alpha1.ClusterNode{HostName: "node2.example.com"})
	if err := testClient.Update(context.Background(), a); err != nil {
		t.Fatal(err)
	}
	wantStatus(t, putHsm(t, h, s, []HsmProfileUpdate{usbProfile("yubi-0", ptr(hsmPIN))}), http.StatusAccepted)

	removeNode = true
	usb := usbProfile("yubi-1", ptr(hsmPIN))
	usb.Node = ptr("node2.example.com")
	rec := putHsm(t, h, s, []HsmProfileUpdate{usbProfile("yubi-0", ptr(hsmPINNext)), usb})
	wantStatus(t, rec, http.StatusBadRequest)
	var e Error
	decode(t, rec, &e)
	if e.Field == nil || *e.Field != "items[1].node" {
		t.Errorf("answer %+v, want field items[1].node", e)
	}
	if secret := hsmSecret(t, "hsm-yubi-0-pin"); secret == nil || string(secret.Data[hsm.PINKey]) != hsmPIN || secret.Labels[hsm.PINLabel] != "true" {
		t.Error("the replaced PIN Secret, deleted meanwhile, was not recreated with its previous data")
	}
	if hsmSecret(t, "hsm-yubi-1-pin") != nil {
		t.Error("the PIN Secret the refused save created is kept")
	}
	if got := getAppliance(t).Spec.Hsm; len(got) != 1 || got[0].Name != "yubi-0" {
		t.Errorf("spec.hsm %+v, want it unchanged", got)
	}
}

// TestHsmPutMarksUnreferencedPINs marks, on each save, the PIN Secrets the API wrote that no profile references,
// also those a failed marking left behind, and deletes none: the HSM controller does once the connector pods that
// mount them have stopped. A failed marking does not fail the save. A Secret the API did not write, or that a kept
// profile references, stays unmarked, and a mark keeps the time it was first set.
func TestHsmPutMarksUnreferencedPINs(t *testing.T) {
	failMark := false
	c := interceptor.NewClient(watchingClient(t), interceptor.Funcs{
		Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			if _, ok := obj.(*corev1.Secret); ok && failMark && obj.GetAnnotations()[hsm.UnreferencedAnnotation] != "" {
				return errors.New("update refused")
			}
			return c.Update(ctx, obj, opts...)
		},
	})
	h := newHarnessAs(t, c)
	s := h.signIn()
	createAppliance(t, v1alpha1.SetupComplete)
	labelled := map[string]string{hsm.PINLabel: "true"}
	for name, labels := range map[string]map[string]string{"hsm-ghost-pin": labelled, "hsm-x-pin": nil, "hsm-shared-pin": labelled} {
		secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: hsm.Namespace, Name: name, Labels: labels}, Data: map[string][]byte{hsm.PINKey: []byte(hsmPIN)}}
		if err := testClient.Create(context.Background(), secret); err != nil {
			t.Fatal(err)
		}
	}
	a := getAppliance(t)
	a.Spec.Hsm = []v1alpha1.HsmProfile{{Name: "custom", Kind: v1alpha1.HsmKindNetwork, Vendor: v1alpha1.HsmVendorSoftHSM, SecretRef: "hsm-shared-pin"}}
	if err := testClient.Update(context.Background(), a); err != nil {
		t.Fatal(err)
	}
	mark := func(name string) string {
		t.Helper()
		secret := hsmSecret(t, name)
		if secret == nil {
			t.Fatalf("Secret %s was deleted", name)
		}
		return secret.Annotations[hsm.UnreferencedAnnotation]
	}

	both := HsmUpdate{Items: []HsmProfileUpdate{softProfile("custom", nil), softProfile("soft", ptr(hsmSoftPIN)), usbProfile("yubi-1", ptr(hsmPINNext))}}
	wantStatus(t, putHsm(t, h, s, both.Items), http.StatusAccepted)
	ghost := mark("hsm-ghost-pin")
	if _, err := time.Parse(time.RFC3339, ghost); err != nil {
		t.Errorf("the unreferenced PIN Secret the API wrote is marked %q, want a time: %v", ghost, err)
	}
	if string(hsmSecret(t, "hsm-ghost-pin").Data[hsm.PINKey]) != hsmPIN {
		t.Error("the mark changed the Secret's data")
	}
	for _, name := range []string{"hsm-x-pin", "hsm-shared-pin", "hsm-yubi-1-pin", "hsm-soft-pin"} {
		if got := mark(name); got != "" {
			t.Errorf("Secret %s marked %q, want it unmarked", name, got)
		}
	}

	failMark = true
	wantStatus(t, putHsm(t, h, s, []HsmProfileUpdate{softProfile("custom", nil), softProfile("soft", nil)}), http.StatusAccepted)
	if got := getAppliance(t).Spec.Hsm; len(got) != 2 || got[1].Name != "soft" {
		t.Errorf("spec.hsm %+v, want custom and soft", got)
	}
	if mark("hsm-yubi-1-pin") != "" || !strings.Contains(h.logs.String(), "unreferenced hsm Secrets not marked") {
		t.Error("want the failed marking logged and the Secret left unmarked")
	}
	if strings.Contains(h.logs.String(), hsmPINNext) {
		t.Error("the log holds a PIN")
	}
	failMark = false
	wantStatus(t, putHsm(t, h, s, []HsmProfileUpdate{softProfile("custom", nil), softProfile("soft", nil)}), http.StatusAccepted)
	if mark("hsm-yubi-1-pin") == "" {
		t.Error("the Secret left unmarked was not marked by the next save")
	}
	if got := mark("hsm-ghost-pin"); got != ghost {
		t.Errorf("the mark %q was moved to %q", ghost, got)
	}
	if mark("hsm-shared-pin") != "" || mark("hsm-x-pin") != "" {
		t.Error("a referenced or unlabelled Secret was marked")
	}
}

// TestHsmPutUnmarksAReusedSecret clears the mark of a PIN Secret a save references again with the same PIN, before it
// saves the profiles, so that the HSM controller does not delete it.
func TestHsmPutUnmarksAReusedSecret(t *testing.T) {
	h := newHarness(t)
	s := h.signIn()
	createAppliance(t, v1alpha1.SetupComplete)
	wantStatus(t, putHsm(t, h, s, []HsmProfileUpdate{softProfile("soft", ptr(hsmSoftPIN))}), http.StatusAccepted)
	wantStatus(t, putHsm(t, h, s, []HsmProfileUpdate{}), http.StatusAccepted)
	if secret := hsmSecret(t, "hsm-soft-pin"); secret == nil || secret.Annotations[hsm.UnreferencedAnnotation] == "" {
		t.Fatal("the PIN Secret of the removed profile is not marked")
	}
	wantStatus(t, putHsm(t, h, s, []HsmProfileUpdate{softProfile("soft", ptr(hsmSoftPIN))}), http.StatusAccepted)
	if secret := hsmSecret(t, "hsm-soft-pin"); secret == nil || secret.Annotations[hsm.UnreferencedAnnotation] != "" {
		t.Error("the PIN Secret the profile references again keeps its mark")
	}
}

// TestHsmPutRecreatesASweptSecret creates a marked PIN Secret the save reuses when the HSM controller deletes it
// between the read and the write, and the undo of a refused save deletes the Secret it created so.
func TestHsmPutRecreatesASweptSecret(t *testing.T) {
	sweep, removeNode := false, false
	c := interceptor.NewClient(watchingClient(t), interceptor.Funcs{
		Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			if sweep && obj.GetName() == "hsm-soft-pin" {
				sweep = false
				if err := c.Delete(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: hsm.Namespace, Name: "hsm-soft-pin"}}); err != nil {
					return err
				}
			}
			return c.Update(ctx, obj, opts...)
		},
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if err := c.Create(ctx, obj, opts...); err != nil || !removeNode || obj.GetName() != "hsm-yubi-1-pin" {
				return err
			}
			a := getAppliance(t)
			a.Spec.Cluster.Nodes = a.Spec.Cluster.Nodes[:1]
			return c.Update(ctx, a)
		},
	})
	h := newHarnessAs(t, c)
	s := h.signIn()
	createAppliance(t, v1alpha1.SetupComplete)
	a := getAppliance(t)
	a.Spec.Cluster.Nodes = append(a.Spec.Cluster.Nodes, v1alpha1.ClusterNode{HostName: "node2.example.com"})
	if err := testClient.Update(context.Background(), a); err != nil {
		t.Fatal(err)
	}
	wantStatus(t, putHsm(t, h, s, []HsmProfileUpdate{softProfile("soft", ptr(hsmSoftPIN))}), http.StatusAccepted)
	wantStatus(t, putHsm(t, h, s, []HsmProfileUpdate{}), http.StatusAccepted)

	sweep = true
	wantStatus(t, putHsm(t, h, s, []HsmProfileUpdate{softProfile("soft", ptr(hsmSoftPIN))}), http.StatusAccepted)
	secret := hsmSecret(t, "hsm-soft-pin")
	if secret == nil || string(secret.Data[hsm.PINKey]) != hsmSoftPIN || secret.Labels[hsm.PINLabel] != "true" || secret.Annotations[hsm.UnreferencedAnnotation] != "" {
		t.Fatal("the swept PIN Secret was not created with the PIN and without the mark")
	}

	wantStatus(t, putHsm(t, h, s, []HsmProfileUpdate{}), http.StatusAccepted)
	sweep, removeNode = true, true
	usb := usbProfile("yubi-1", ptr(hsmPIN))
	usb.Node = ptr("node2.example.com")
	wantStatus(t, putHsm(t, h, s, []HsmProfileUpdate{softProfile("soft", ptr(hsmSoftPIN)), usb}), http.StatusBadRequest)
	if hsmSecret(t, "hsm-soft-pin") != nil || hsmSecret(t, "hsm-yubi-1-pin") != nil {
		t.Error("a PIN Secret the refused save created is kept")
	}
}

// TestHsmPutRefusedWhileARestoreRuns refuses a save while a restore runs, which writes the profiles and their Secrets
// itself: before any Secret is written, and when the restore starts after the Secrets were written, undoing them.
func TestHsmPutRefusedWhileARestoreRuns(t *testing.T) {
	startRestore := false
	c := interceptor.NewClient(watchingClient(t), interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if err := c.Create(ctx, obj, opts...); err != nil || !startRestore || obj.GetName() != "hsm-yubi-1-pin" {
				return err
			}
			setStatus(t, func(st *v1alpha1.ApplianceStatus) {
				st.Restore = &v1alpha1.RestoreStatus{Backup: restoreName, Step: v1alpha1.RestoreStepSecrets}
			})
			return nil
		},
	})
	h := newHarnessAs(t, c)
	s := h.signIn()
	createAppliance(t, v1alpha1.SetupComplete)

	startRestore = true
	wantCode(t, putHsm(t, h, s, []HsmProfileUpdate{usbProfile("yubi-1", ptr(hsmPIN))}), http.StatusConflict, "restore_running")
	if hsmSecret(t, "hsm-yubi-1-pin") != nil {
		t.Error("the PIN Secret of the refused save is kept")
	}
	startRestore = false
	wantCode(t, putHsm(t, h, s, []HsmProfileUpdate{softProfile("soft", ptr(hsmSoftPIN))}), http.StatusConflict, "restore_running")
	if hsmSecret(t, "hsm-soft-pin") != nil {
		t.Error("a save refused before its writes wrote a PIN Secret")
	}
	if got := getAppliance(t).Spec.Hsm; len(got) != 0 {
		t.Errorf("spec.hsm %+v, want it unchanged", got)
	}
	setStatus(t, func(st *v1alpha1.ApplianceStatus) { st.Restore.Step = v1alpha1.RestoreStepDone })
	wantStatus(t, putHsm(t, h, s, []HsmProfileUpdate{softProfile("soft", ptr(hsmSoftPIN))}), http.StatusAccepted)
}

// TestHsmPutRefusedWhenASystemUpdateStartsMeanwhile refuses a new USB placement when a system update starts after
// the Secrets were written, undoing them.
func TestHsmPutRefusedWhenASystemUpdateStartsMeanwhile(t *testing.T) {
	c := interceptor.NewClient(watchingClient(t), interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if err := c.Create(ctx, obj, opts...); err != nil || obj.GetName() != "hsm-yubi-1-pin" {
				return err
			}
			setStatus(t, func(st *v1alpha1.ApplianceStatus) {
				st.Update = &v1alpha1.UpdateStatus{Kind: v1alpha1.UpdateKindSystem, From: "1.0.0", To: "1.1.0", Step: "backup", StartedAt: metav1.Now()}
			})
			return nil
		},
	})
	h := newHarnessAs(t, c)
	s := h.signIn()
	createAppliance(t, v1alpha1.SetupComplete)
	wantCode(t, putHsm(t, h, s, []HsmProfileUpdate{usbProfile("yubi-1", ptr(hsmPIN))}), http.StatusConflict, "update_running")
	if hsmSecret(t, "hsm-yubi-1-pin") != nil {
		t.Error("the PIN Secret of the refused save is kept")
	}
}

// TestHsmReportsAFailedRead answers an error when the Appliance or a Secret of the profiles cannot be read.
func TestHsmReportsAFailedRead(t *testing.T) {
	h := newHarness(t)
	s := h.signIn()
	createAppliance(t, v1alpha1.SetupComplete)
	wantStatus(t, putHsm(t, h, s, []HsmProfileUpdate{usbProfile("yubi-1", ptr(hsmPIN))}), http.StatusAccepted)
	list, _ := hsmList(t, h, s)
	working := h.srv.deps.Reader
	t.Cleanup(func() { h.srv.deps.Reader = working })
	for _, name := range []string{v1alpha1.ApplianceName, "hsm-yubi-1-pin"} {
		h.srv.deps.Reader = failingGet{Client: testClient, name: name}
		rec := h.request(http.MethodPut, pathHsm, HsmUpdate{Items: []HsmProfileUpdate{usbProfile("yubi-1", nil)}, Version: list.Version}, s)
		wantStatus(t, rec, http.StatusInternalServerError)
	}
}

// watchingClient is a client of the envtest cluster that an interceptor can wrap.
func watchingClient(t *testing.T) client.WithWatch {
	t.Helper()
	c, err := client.NewWithWatch(testConfig, client.Options{Scheme: testClient.Scheme()})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// TestHsmPutNeedsTheItemsAndTheVersion refuses a body without a list, as it would remove every profile, and a change
// made from profiles that changed meanwhile; an empty list removes them all.
func TestHsmPutNeedsTheItemsAndTheVersion(t *testing.T) {
	h := newHarness(t)
	s := h.signIn()
	createAppliance(t, v1alpha1.SetupComplete)
	wantStatus(t, putHsm(t, h, s, []HsmProfileUpdate{softProfile("soft", ptr(hsmSoftPIN))}), http.StatusAccepted)
	list, _ := hsmList(t, h, s)
	if list.Version == "" {
		t.Fatal("the list carries no version")
	}

	for _, body := range []any{map[string]any{}, map[string]any{"items": nil, "version": list.Version}} {
		rec := h.request(http.MethodPut, pathHsm, body, s)
		wantStatus(t, rec, http.StatusBadRequest)
		var e Error
		decode(t, rec, &e)
		if e.Field == nil || *e.Field != "items" {
			t.Errorf("body %v: answer %+v, want field items", body, e)
		}
	}
	rec := h.request(http.MethodPut, pathHsm, map[string]any{"items": []any{}}, s)
	wantStatus(t, rec, http.StatusBadRequest)
	var e Error
	decode(t, rec, &e)
	if e.Field == nil || *e.Field != "version" {
		t.Errorf("answer %+v, want field version", e)
	}

	// Another administrator adds a profile: a change made from the list before it is refused.
	wantStatus(t, putHsm(t, h, s, []HsmProfileUpdate{softProfile("soft", nil), softProfile("soft-2", ptr(hsmSoftPIN))}), http.StatusAccepted)
	wantCode(t, h.request(http.MethodPut, pathHsm, HsmUpdate{Items: []HsmProfileUpdate{}, Version: list.Version}, s), http.StatusConflict, "hsm_changed")
	if got := getAppliance(t).Spec.Hsm; len(got) != 2 || hsmSecret(t, "hsm-soft-pin") == nil || hsmSecret(t, "hsm-soft-2-pin") == nil {
		t.Fatalf("spec.hsm %+v, want both profiles and their PINs kept", got)
	}

	// A save that changes nothing keeps the version; an empty list removes every profile.
	before, _ := hsmList(t, h, s)
	wantStatus(t, putHsm(t, h, s, []HsmProfileUpdate{softProfile("soft", nil), softProfile("soft-2", nil)}), http.StatusAccepted)
	if after, _ := hsmList(t, h, s); after.Version != before.Version {
		t.Errorf("version %s after a save without change, want %s", after.Version, before.Version)
	}
	wantStatus(t, putHsm(t, h, s, []HsmProfileUpdate{}), http.StatusAccepted)
	if got := getAppliance(t).Spec.Hsm; len(got) != 0 || hsmSecret(t, "hsm-soft-pin").Annotations[hsm.UnreferencedAnnotation] == "" {
		t.Errorf("spec.hsm %+v, want no profiles and the PIN Secret marked unreferenced", got)
	}
}

// TestHsmPutCompletesWhenTheRequestIsCanceled saves the profiles whose PINs it wrote even when the caller goes away
// after the first write.
func TestHsmPutCompletesWhenTheRequestIsCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c := interceptor.NewClient(watchingClient(t), interceptor.Funcs{
		Create: func(wctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if err := c.Create(wctx, obj, opts...); err != nil || obj.GetName() != "hsm-yubi-1-pin" {
				return err
			}
			cancel()
			return wctx.Err()
		},
	})
	h := newHarnessAs(t, c)
	createAppliance(t, v1alpha1.SetupComplete)
	got, err := h.srv.GetHsm(context.Background(), GetHsmRequestObject{})
	if err != nil {
		t.Fatal(err)
	}
	body := &HsmUpdate{Items: []HsmProfileUpdate{usbProfile("yubi-1", ptr(hsmPIN))}, Version: got.(GetHsm200JSONResponse).Version}
	answer, err := h.srv.PutHsm(ctx, PutHsmRequestObject{Body: body})
	if err != nil {
		t.Fatalf("save: %v", err)
	}
	if _, ok := answer.(PutHsm202Response); !ok {
		t.Fatalf("answer %T, want 202", answer)
	}
	if spec := getAppliance(t).Spec.Hsm; len(spec) != 1 || spec[0].SecretRef != "hsm-yubi-1-pin" {
		t.Errorf("spec.hsm %+v, want the profile saved", spec)
	}
	if secret := hsmSecret(t, "hsm-yubi-1-pin"); secret == nil || string(secret.Data[hsm.PINKey]) != hsmPIN {
		t.Error("the PIN Secret is not kept")
	}
}

// TestHsmPutUndoKeepsANewerWrite leaves a PIN Secret that another writer changed after the refused save wrote it.
func TestHsmPutUndoKeepsANewerWrite(t *testing.T) {
	interfere := false
	c := interceptor.NewClient(watchingClient(t), interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if err := c.Create(ctx, obj, opts...); err != nil || !interfere || obj.GetName() != "hsm-yubi-1-pin" {
				return err
			}
			// Another writer changes both Secrets the save wrote, and the node leaves.
			for _, name := range []string{"hsm-yubi-0-pin", "hsm-yubi-1-pin"} {
				secret := &corev1.Secret{}
				if err := c.Get(ctx, client.ObjectKey{Namespace: hsm.Namespace, Name: name}, secret); err != nil {
					return err
				}
				secret.Data = map[string][]byte{hsm.PINKey: []byte("newer")}
				if err := c.Update(ctx, secret); err != nil {
					return err
				}
			}
			a := getAppliance(t)
			a.Spec.Cluster.Nodes = a.Spec.Cluster.Nodes[:1]
			return c.Update(ctx, a)
		},
	})
	h := newHarnessAs(t, c)
	s := h.signIn()
	createAppliance(t, v1alpha1.SetupComplete)
	a := getAppliance(t)
	a.Spec.Cluster.Nodes = append(a.Spec.Cluster.Nodes, v1alpha1.ClusterNode{HostName: "node2.example.com"})
	if err := testClient.Update(context.Background(), a); err != nil {
		t.Fatal(err)
	}
	wantStatus(t, putHsm(t, h, s, []HsmProfileUpdate{usbProfile("yubi-0", ptr(hsmPIN))}), http.StatusAccepted)

	interfere = true
	usb := usbProfile("yubi-1", ptr(hsmPIN))
	usb.Node = ptr("node2.example.com")
	wantStatus(t, putHsm(t, h, s, []HsmProfileUpdate{usbProfile("yubi-0", ptr(hsmPINNext)), usb}), http.StatusBadRequest)
	for _, name := range []string{"hsm-yubi-0-pin", "hsm-yubi-1-pin"} {
		if secret := hsmSecret(t, name); secret == nil || string(secret.Data[hsm.PINKey]) != "newer" {
			t.Errorf("secret %s: the undo overwrote or deleted a newer write", name)
		}
	}
}

// TestHsmVersionCoversThePINSecret fails the save of a client that read the version before another PIN entry, and
// changes the version a PIN-only save answers.
func TestHsmVersionCoversThePINSecret(t *testing.T) {
	h := newHarness(t)
	createAppliance(t, v1alpha1.SetupComplete)
	s := h.signIn()
	wantStatus(t, putHsm(t, h, s, []HsmProfileUpdate{usbProfile("yubi-1", ptr(hsmPIN))}), http.StatusAccepted)

	first, _ := hsmList(t, h, s)
	save := func(pin string) *httptest.ResponseRecorder {
		return h.request(http.MethodPut, pathHsm, HsmUpdate{Items: []HsmProfileUpdate{usbProfile("yubi-1", ptr(pin))}, Version: first.Version}, s)
	}
	wantStatus(t, save(hsmPINNext), http.StatusAccepted)
	wantCode(t, save("0001hsm-PIN-the-third"), http.StatusConflict, "hsm_changed")
	if second, _ := hsmList(t, h, s); second.Version == first.Version {
		t.Error("the version did not change after a save that only set a PIN")
	}
	if secret := hsmSecret(t, "hsm-yubi-1-pin"); secret == nil || string(secret.Data[hsm.PINKey]) != hsmPINNext {
		t.Error("the refused save changed the PIN")
	}
}

// TestHsmListReadsEachSecretOnce answers the profiles and the version from one read of each Secret: a PIN written
// while the list is read gives a version that the next save, made from that list, no longer matches.
func TestHsmListReadsEachSecretOnce(t *testing.T) {
	race := false
	c := interceptor.NewClient(watchingClient(t), interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if err := c.Get(ctx, key, obj, opts...); err != nil || !race || key.Name != "hsm-yubi-1-pin" {
				return err
			}
			race = false
			written := obj.DeepCopyObject().(*corev1.Secret)
			written.Data = map[string][]byte{hsm.PINKey: []byte(hsmPINNext)}
			return c.Update(ctx, written)
		},
	})
	h := newHarnessAs(t, c)
	s := h.signIn()
	createAppliance(t, v1alpha1.SetupComplete)
	wantStatus(t, putHsm(t, h, s, []HsmProfileUpdate{usbProfile("yubi-1", ptr(hsmPIN))}), http.StatusAccepted)

	race = true
	list, _ := hsmList(t, h, s)
	save := HsmUpdate{Items: []HsmProfileUpdate{usbProfile("yubi-1", ptr("0001hsm-PIN-the-third"))}, Version: list.Version}
	wantCode(t, h.request(http.MethodPut, pathHsm, save, s), http.StatusConflict, "hsm_changed")
	if secret := hsmSecret(t, "hsm-yubi-1-pin"); secret == nil || string(secret.Data[hsm.PINKey]) != hsmPINNext {
		t.Error("the save made from the list overwrote the PIN written meanwhile")
	}
}

// TestHsmSerialRoundTrip stores the serial of a usb profile, returns it, and a new serial alone is a change.
func TestHsmSerialRoundTrip(t *testing.T) {
	h := newHarness(t)
	s := h.signIn()
	createAppliance(t, v1alpha1.SetupComplete)
	items := []HsmProfileUpdate{serialProfile("yubi-1", "0012345678", ptr(hsmPIN)), serialProfile("yubi-2", "0012345679", ptr(hsmPINNext))}
	wantStatus(t, putHsm(t, h, s, items), http.StatusAccepted)
	if spec := getAppliance(t).Spec.Hsm; len(spec) != 2 || spec[0].Serial != "0012345678" || spec[1].Serial != "0012345679" {
		t.Fatalf("spec.hsm %+v, want the serials", spec)
	}
	list, _ := hsmList(t, h, s)
	if len(list.Items) != 2 || list.Items[0].Serial == nil || *list.Items[0].Serial != "0012345678" {
		t.Fatalf("profiles %+v, want the serials returned", list.Items)
	}

	items[0].Pin, items[1].Pin = nil, nil
	items[1].Serial = ptr("0012345670")
	wantStatus(t, putHsm(t, h, s, items), http.StatusAccepted)
	if e := h.entry(string(AuditEntryActionHsmSet)); e.Details["profiles"] != "yubi-2" {
		t.Errorf("audit entry %+v, want only the profile whose serial changed", e)
	}
}

// TestHsmPutKeepsAStoredPairWithoutSerials saves a node's two usb profiles stored without serials while they stay on
// it unchanged, refuses a serial on one of them alone or another profile on the node, and takes both serials at once.
func TestHsmPutKeepsAStoredPairWithoutSerials(t *testing.T) {
	h := newHarness(t)
	s := h.signIn()
	createAppliance(t, v1alpha1.SetupComplete)
	a := getAppliance(t)
	a.Spec.Hsm = []v1alpha1.HsmProfile{
		{Name: "yubi-1", Kind: v1alpha1.HsmKindUSB, Vendor: v1alpha1.HsmVendorYubiHSM, Node: testHsmNode, SecretRef: "hsm-yubi-1-pin"},
		{Name: "yubi-2", Kind: v1alpha1.HsmKindUSB, Vendor: v1alpha1.HsmVendorYubiHSM, Node: testHsmNode, SecretRef: "hsm-yubi-2-pin"},
	}
	if err := testClient.Update(context.Background(), a); err != nil {
		t.Fatal(err)
	}
	wantStatus(t, putHsm(t, h, s, []HsmProfileUpdate{usbProfile("yubi-1", ptr(hsmPIN)), usbProfile("yubi-2", nil)}), http.StatusAccepted)

	for _, tc := range []struct {
		name  string
		items []HsmProfileUpdate
		field string
	}{
		{"one serial alone", []HsmProfileUpdate{serialProfile("yubi-1", "0012345678", nil), usbProfile("yubi-2", nil)}, "items[1].serial"},
		{"another profile on the node", []HsmProfileUpdate{
			usbProfile("yubi-1", nil), usbProfile("yubi-2", nil), serialProfile("yubi-3", "0012345679", ptr(hsmPIN))}, "items[0].serial"},
	} {
		rec := putHsm(t, h, s, tc.items)
		wantStatus(t, rec, http.StatusBadRequest)
		var e Error
		decode(t, rec, &e)
		if e.Field == nil || *e.Field != tc.field {
			t.Errorf("%s: answer %+v, want field %s", tc.name, e, tc.field)
		}
	}

	wantStatus(t, putHsm(t, h, s, []HsmProfileUpdate{serialProfile("yubi-1", "0012345678", nil), serialProfile("yubi-2", "0012345679", nil)}), http.StatusAccepted)
	if spec := getAppliance(t).Spec.Hsm; len(spec) != 2 || spec[0].Serial != "0012345678" || spec[1].Serial != "0012345679" {
		t.Fatalf("spec.hsm %+v, want both serials", spec)
	}
}
