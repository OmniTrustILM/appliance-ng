package api

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"maps"
	"net"
	"net/http"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/OmniTrustILM/appliance-ng/api/v1alpha1"
	"github.com/OmniTrustILM/appliance-ng/internal/hsm"
	"github.com/OmniTrustILM/appliance-ng/internal/release"
)

const (
	pathHsmPreflight = pathHsm + "/preflight"
	// vendorCanary stands in for vendor file content, which no answer, log or audit entry may carry.
	vendorCanary = "VENDOR-FILE-CANARY-that-must-stay-inside"
	utimacoImage = testRegistryHost + "/ilm-hsm/pkcs11-sidecar-utimaco@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	nshieldImage = testRegistryHost + "/ilm-hsm/pkcs11-sidecar-nshield@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	nshieldESN   = "1234-ABCD-5678"
)

// hsmEndpoint listens on the loopback address for the pre-flight's TCP check and returns its port.
func hsmEndpoint(t *testing.T) int {
	t.Helper()
	port, _ := stoppableEndpoint(t)
	return port
}

// stoppableEndpoint is hsmEndpoint with a function that stops it.
func stoppableEndpoint(t *testing.T) (int, func()) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			_ = conn.Close()
		}
	}()
	return l.Addr().(*net.TCPAddr).Port, func() { _ = l.Close() }
}

// closedPort is a loopback port nothing listens on.
func closedPort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	_ = l.Close()
	return port
}

func utimacoCfg(port int) []byte {
	return fmt.Appendf(nil, "# %s\n[HSMCluster]\nDevices = %d@127.0.0.1\n", vendorCanary, port)
}

func utimacoProfile(name string, port int) HsmProfileUpdate {
	return HsmProfileUpdate{Name: name, Kind: Network, Vendor: Utimaco, Pin: ptr(hsmPIN), Image: ptr(utimacoImage),
		Files: &map[string][]byte{"cs_pkcs11_R3.cfg": utimacoCfg(port)}}
}

func nshieldProfile(name string, port int) HsmProfileUpdate {
	return HsmProfileUpdate{Name: name, Kind: Network, Vendor: Nshield, Pin: ptr(hsmPIN), Image: ptr(nshieldImage),
		Settings: &map[string]string{"host": "127.0.0.1", "port": strconv.Itoa(port), "esn": nshieldESN, "knetiHash": "0123456789abcdef0123456789abcdef01234567"},
		Files:    &map[string][]byte{"world": []byte(vendorCanary), "module_" + nshieldESN: []byte(vendorCanary)}}
}

// withoutFiles is u as an edit that keeps the stored PIN and files.
func withoutFiles(u HsmProfileUpdate) HsmProfileUpdate {
	u.Pin, u.Files = nil, nil
	return u
}

func preflight(t *testing.T, h *harness, s *session, u HsmProfileUpdate) (HsmPreflightResult, string) {
	t.Helper()
	rec := h.request(http.MethodPost, pathHsmPreflight, u, s)
	wantStatus(t, rec, http.StatusOK)
	var out HsmPreflightResult
	decode(t, rec, &out)
	return out, rec.Body.String()
}

// filesSecret is the files Secret the stored profile name references.
func filesSecret(t *testing.T, name string) *corev1.Secret {
	t.Helper()
	spec := getAppliance(t).Spec.Hsm
	i := hsmProfileIndex(spec, name)
	if i < 0 || spec[i].FilesRef == "" {
		t.Fatalf("profile %s references no files Secret: %+v", name, spec)
	}
	return hsmSecret(t, spec[i].FilesRef)
}

// filesSecrets are the names of the labelled vendor files Secrets that are not marked unreferenced.
func filesSecrets(t *testing.T) []string {
	t.Helper()
	list := &corev1.SecretList{}
	if err := testClient.List(context.Background(), list, client.InNamespace("ilm-hsm"), client.MatchingLabels{hsm.FilesLabel: "true"}); err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, secret := range list.Items {
		if secret.Annotations[hsm.UnreferencedAnnotation] == "" {
			names = append(names, secret.Name)
		}
	}
	return names
}

// TestUploadNeverEchoesFileContent stores the vendor files in the profile's labelled Secret, which the profile
// references, and never returns their content: GET names them with their sizes, and no answer, log or audit entry
// holds them.
func TestUploadNeverEchoesFileContent(t *testing.T) {
	h := newHarness(t)
	s := h.signIn()
	createAppliance(t, v1alpha1.SetupComplete)
	var answers strings.Builder
	cs := utimacoProfile("cs", hsmEndpoint(t))
	shield := nshieldProfile("shield", hsmEndpoint(t))

	_, raw := preflight(t, h, s, cs)
	answers.WriteString(raw)
	rec := putHsm(t, h, s, []HsmProfileUpdate{cs, shield})
	wantStatus(t, rec, http.StatusAccepted)
	answers.Write(rec.Body.Bytes())

	secret := filesSecret(t, "cs")
	if secret == nil || string(secret.Data["cs_pkcs11_R3.cfg"]) != string((*cs.Files)["cs_pkcs11_R3.cfg"]) || secret.Labels[hsm.FilesLabel] != "true" {
		t.Fatalf("files Secret %+v, want the uploaded configuration, labelled", secret)
	}
	spec := getAppliance(t).Spec.Hsm
	want := v1alpha1.HsmProfile{Name: "cs", Kind: "network", Vendor: "utimaco", SecretRef: "hsm-cs-pin", Image: utimacoImage, FilesRef: secret.Name}
	if len(spec) != 2 || !reflect.DeepEqual(spec[0], want) || !strings.HasPrefix(spec[1].FilesRef, "hsm-shield-f") || spec[1].Settings["esn"] != nshieldESN {
		t.Fatalf("spec.hsm %+v", spec)
	}

	list, raw := hsmList(t, h, s)
	answers.WriteString(raw)
	cfgSize := len((*cs.Files)["cs_pkcs11_R3.cfg"])
	if got := list.Items[0].Files; got == nil || !reflect.DeepEqual(*got, []HsmVendorFile{{Name: "cs_pkcs11_R3.cfg", Size: cfgSize}}) {
		t.Errorf("files of cs %+v, want the name and size only", got)
	}
	if got := list.Items[1].Files; got == nil || len(*got) != 2 {
		t.Errorf("files of shield %+v, want world and the module", got)
	}
	if list.Items[0].Image == nil || *list.Items[0].Image != utimacoImage || list.Items[1].Settings == nil || (*list.Items[1].Settings)["esn"] != nshieldESN {
		t.Errorf("profiles %+v, want the image and settings", list.Items)
	}
	for _, path := range []string{"/appliance/api/v1/appliance", "/appliance/api/v1/audit?limit=100"} {
		rec := h.request(http.MethodGet, path, nil, s)
		wantStatus(t, rec, http.StatusOK)
		answers.Write(rec.Body.Bytes())
	}
	entries, _ := json.Marshal(h.entries())
	for where, text := range map[string]string{"an answer": answers.String(), "the log": h.logs.String(), "the audit log": string(entries)} {
		for _, form := range []string{vendorCanary, base64.StdEncoding.EncodeToString([]byte(vendorCanary))} {
			if strings.Contains(text, form) {
				t.Errorf("%s holds vendor file content", where)
			}
		}
	}
	if e := h.entry(string(AuditEntryActionHsmSet)); e.Details["profiles"] != "cs,shield" {
		t.Errorf("audit entry %+v, want the profiles", e)
	}
}

// TestHsmPutKeepsTheVendorFields keeps the image, settings and files of a profile saved again as GET answers it,
// and replaces the files of a profile that carries new ones. The files Secret of a removed profile goes.
func TestHsmPutKeepsTheVendorFields(t *testing.T) {
	h := newHarness(t)
	s := h.signIn()
	createAppliance(t, v1alpha1.SetupComplete)
	cs, shield := utimacoProfile("cs", hsmEndpoint(t)), nshieldProfile("shield", hsmEndpoint(t))
	wantStatus(t, putHsm(t, h, s, []HsmProfileUpdate{cs, shield}), http.StatusAccepted)
	before := getAppliance(t).Spec.Hsm
	stored := filesSecret(t, "cs")

	list, _ := hsmList(t, h, s)
	var again []HsmProfileUpdate
	for _, p := range list.Items {
		again = append(again, HsmProfileUpdate{Name: p.Name, Kind: p.Kind, Vendor: p.Vendor, NodeTag: p.NodeTag, Image: p.Image, Settings: p.Settings})
	}
	wantStatus(t, putHsm(t, h, s, again), http.StatusAccepted)
	if after := getAppliance(t).Spec.Hsm; !reflect.DeepEqual(after, before) {
		t.Errorf("spec.hsm %+v after saving it again, want %+v", after, before)
	}
	if filesSecret(t, "cs").ResourceVersion != stored.ResourceVersion {
		t.Error("an edit without files rewrote the stored ones")
	}

	again[0].Files = &map[string][]byte{"cs_pkcs11_R3.cfg": utimacoCfg(hsmEndpoint(t))}
	wantStatus(t, putHsm(t, h, s, again), http.StatusAccepted)
	if got := filesSecret(t, "cs").Data["cs_pkcs11_R3.cfg"]; string(got) != string((*again[0].Files)["cs_pkcs11_R3.cfg"]) {
		t.Error("new files did not replace the stored ones")
	}

	kept := filesSecret(t, "shield").Name
	wantStatus(t, putHsm(t, h, s, again[1:]), http.StatusAccepted)
	if got := filesSecrets(t); !reflect.DeepEqual(got, []string{kept}) {
		t.Errorf("files Secrets %v, want the kept profile's only", got)
	}
}

// TestHsmPreflight checks a profile without saving it: the first failure with its field and reason, a registry
// missing from the registries as a warning, and the stored files when the body carries none.
func TestHsmPreflight(t *testing.T) {
	h := newHarness(t)
	s := h.signIn()
	createAppliance(t, v1alpha1.SetupComplete)
	cs := utimacoProfile("cs", hsmEndpoint(t))

	out, _ := preflight(t, h, s, cs)
	if !out.Ok || out.Field != nil || len(out.Warnings) != 1 || !strings.Contains(out.Warnings[0], testRegistryHost) {
		t.Errorf("pre-flight %+v, want it passed with a warning naming the missing registry", out)
	}
	if len(getAppliance(t).Spec.Hsm) != 0 || len(filesSecrets(t)) != 0 || hsmSecret(t, "hsm-cs-pin") != nil {
		t.Error("the pre-flight saved something")
	}
	wantStatus(t, h.request(http.MethodPut, pathTestRegistry, RegistryCredentialsUpdate{Username: "robot", Password: ptr(registryPassword)}, s), http.StatusAccepted)
	if out, _ := preflight(t, h, s, cs); !out.Ok || len(out.Warnings) != 0 {
		t.Errorf("pre-flight %+v, want no warning once the registry is listed", out)
	}

	// A device the manager cannot reach is a warning that names it by its place in the configuration.
	down := utimacoProfile("cs", closedPort(t))
	out, raw := preflight(t, h, s, down)
	if !out.Ok || out.Field != nil || len(out.Warnings) != 1 || !strings.Contains(out.Warnings[0], "device 1 of cluster 1") || strings.Contains(raw, "127.0.0.1") {
		t.Errorf("pre-flight %s, want it passed with a warning naming the device without its address", raw)
	}
	broken := utimacoProfile("cs", 1)
	broken.Files = &map[string][]byte{"cs_pkcs11_R3.cfg": []byte("[Global]\n" + vendorCanary + "\n")}
	out, raw = preflight(t, h, s, broken)
	if out.Ok || out.Field == nil || *out.Field != HsmPreflightFieldFiles || strings.Contains(raw, vendorCanary) {
		t.Errorf("pre-flight %s, want the files at fault without their content", raw)
	}
	// Each pre-flight is audited with the profile name and the result, never the files or the settings.
	e := h.entry(string(AuditEntryActionHsmPreflight))
	if e.Result != string(Failure) || !reflect.DeepEqual(e.Details, map[string]string{"name": "cs", "result": "files", "status": "200"}) {
		t.Errorf("audit entry %+v, want the failed pre-flight of cs", e)
	}
	shield := nshieldProfile("shield", hsmEndpoint(t))
	if out, _ := preflight(t, h, s, shield); !out.Ok {
		t.Errorf("pre-flight %+v of an nShield profile, want it passed", out)
	}
	if e := h.entry(string(AuditEntryActionHsmPreflight)); e.Result != string(Success) || !reflect.DeepEqual(e.Details, map[string]string{"name": "shield", "result": "ok"}) {
		t.Errorf("audit entry %+v, want the passed pre-flight of shield", e)
	}
	entries, _ := json.Marshal(h.entries())
	for _, secret := range []string{vendorCanary, base64.StdEncoding.EncodeToString([]byte(vendorCanary)), nshieldESN, "127.0.0.1"} {
		if strings.Contains(string(entries), secret) {
			t.Errorf("the audit log holds %q from a pre-flight", secret)
		}
	}

	// Without files the stored ones are checked.
	wantStatus(t, putHsm(t, h, s, []HsmProfileUpdate{cs}), http.StatusAccepted)
	if out, _ := preflight(t, h, s, withoutFiles(cs)); !out.Ok {
		t.Errorf("pre-flight %+v of the stored files, want it passed", out)
	}
	if out, _ := preflight(t, h, s, withoutFiles(utimacoProfile("other", 1))); out.Ok || out.Field == nil || *out.Field != HsmPreflightFieldFiles {
		t.Errorf("pre-flight %+v of a new profile without files, want the files missing", out)
	}

	badImage := utimacoProfile("cs", 1)
	badImage.Image = ptr("registry.example.com/x:latest")
	rec := h.request(http.MethodPost, pathHsmPreflight, badImage, s)
	wantStatus(t, rec, http.StatusBadRequest)
	wantField(t, rec.Body.Bytes(), "image", "")
	usb := usbProfile("yubi-1", nil)
	rec = h.request(http.MethodPost, pathHsmPreflight, usb, s)
	wantStatus(t, rec, http.StatusBadRequest)
	wantField(t, rec.Body.Bytes(), "vendor", "")
}

// TestHsmPutRunsThePreflight refuses a new or changed vendor profile that fails the checks of its files and settings,
// before writing a Secret, and does not check again a profile the save leaves as it is. An HSM it cannot reach does
// not refuse a save.
func TestHsmPutRunsThePreflight(t *testing.T) {
	h := newHarness(t)
	s := h.signIn()
	createAppliance(t, v1alpha1.SetupComplete)

	for _, tc := range []struct {
		name  string
		item  HsmProfileUpdate
		field string
	}{
		{"no files", func() HsmProfileUpdate {
			u := utimacoProfile("cs", 1)
			u.Files = nil
			return u
		}(), "items[0].files"},
		{"unknown file", func() HsmProfileUpdate {
			u := utimacoProfile("cs", 1)
			(*u.Files)["other"] = []byte("x")
			return u
		}(), "items[0].files"},
		{"bad file name", func() HsmProfileUpdate {
			u := utimacoProfile("cs", 1)
			(*u.Files)["../x"] = []byte("x")
			return u
		}(), "items[0].files"},
		{"files of a softhsm profile", func() HsmProfileUpdate {
			u := softProfile("soft", ptr(hsmSoftPIN))
			u.Files = &map[string][]byte{"x": []byte("x")}
			return u
		}(), "items[0].filesRef"},
	} {
		rec := putHsm(t, h, s, []HsmProfileUpdate{tc.item})
		wantStatus(t, rec, http.StatusBadRequest)
		wantField(t, rec.Body.Bytes(), tc.field, "")
		if strings.Contains(rec.Body.String(), vendorCanary) {
			t.Errorf("%s: the answer holds file content", tc.name)
		}
	}
	if len(getAppliance(t).Spec.Hsm) != 0 || len(filesSecrets(t)) != 0 || hsmSecret(t, "hsm-cs-pin") != nil {
		t.Error("a refused save wrote something")
	}

	cs := utimacoProfile("cs", closedPort(t))
	wantStatus(t, putHsm(t, h, s, []HsmProfileUpdate{cs}), http.StatusAccepted)
	wantStatus(t, putHsm(t, h, s, []HsmProfileUpdate{withoutFiles(cs), softProfile("soft", ptr(hsmSoftPIN))}), http.StatusAccepted)
	// The stored files are checked again for a changed profile.
	if err := testClient.Update(context.Background(), func() *corev1.Secret {
		secret := hsmSecret(t, getAppliance(t).Spec.Hsm[0].FilesRef)
		secret.Data = map[string][]byte{"cs_pkcs11_R3.cfg": []byte("[Global]\n")}
		return secret
	}()); err != nil {
		t.Fatal(err)
	}
	changed := withoutFiles(cs)
	changed.Image = ptr(strings.Replace(utimacoImage, "sidecar-utimaco", "sidecar-utimaco-2", 1))
	rec := putHsm(t, h, s, []HsmProfileUpdate{changed, softProfile("soft", nil)})
	wantStatus(t, rec, http.StatusBadRequest)
	wantField(t, rec.Body.Bytes(), "items[0].files", "")
}

// TestRegistryInUseByAnHsmProfile refuses to remove the registry an HSM profile's vendor image pulls from.
func TestRegistryInUseByAnHsmProfile(t *testing.T) {
	h := newHarness(t)
	s := h.signIn()
	createAppliance(t, v1alpha1.SetupComplete)
	wantStatus(t, h.request(http.MethodPut, pathTestRegistry, RegistryCredentialsUpdate{Username: "robot", Password: ptr(registryPassword)}, s), http.StatusAccepted)
	wantStatus(t, putHsm(t, h, s, []HsmProfileUpdate{utimacoProfile("cs", hsmEndpoint(t))}), http.StatusAccepted)

	rec := h.request(http.MethodDelete, pathTestRegistry, nil, s)
	wantStatus(t, rec, http.StatusConflict)
	if body := rec.Body.String(); !strings.Contains(body, `"code":"registry_in_use"`) || !strings.Contains(body, "HSM profile cs") {
		t.Errorf("answer %s, want registry_in_use naming the HSM profile", body)
	}
	if got := getAppliance(t).Spec.Registries; len(got) != 1 {
		t.Errorf("registries %+v: a refused removal changed them", got)
	}
	wantStatus(t, putHsm(t, h, s, []HsmProfileUpdate{}), http.StatusAccepted)
	wantStatus(t, h.request(http.MethodDelete, pathTestRegistry, nil, s), http.StatusAccepted)
}

// TestDockerHubAliasesAreOneRegistry: an image on docker.io pulls from the registry entered as docker.io or
// index.docker.io, for the warning and for the removal of the registry alike.
func TestDockerHubAliasesAreOneRegistry(t *testing.T) {
	for _, tc := range []struct{ entered, image string }{
		{"docker.io", "docker.io"},
		{"index.docker.io", "docker.io"},
		{"docker.io", "index.docker.io"},
	} {
		t.Run(tc.entered+" "+tc.image, func(t *testing.T) {
			h := newHarness(t)
			s := h.signIn()
			createAppliance(t, v1alpha1.SetupComplete)
			path := pathRegistries + "/" + tc.entered
			wantStatus(t, h.request(http.MethodPut, path, RegistryCredentialsUpdate{Username: "robot", Password: ptr(registryPassword)}, s), http.StatusAccepted)
			cs := utimacoProfile("cs", hsmEndpoint(t))
			cs.Image = ptr(strings.Replace(utimacoImage, testRegistryHost, tc.image, 1))
			if out, _ := preflight(t, h, s, cs); !out.Ok || len(out.Warnings) != 0 {
				t.Errorf("pre-flight %+v, want no warning: the registry is listed", out)
			}
			wantStatus(t, putHsm(t, h, s, []HsmProfileUpdate{cs}), http.StatusAccepted)
			wantCode(t, h.request(http.MethodDelete, path, nil, s), http.StatusConflict, "registry_in_use")
		})
	}
}

// TestNewFilesGoToANewSecret stages each set of files in a Secret of its own, which the profile references once the
// save is done: the files the profile runs are never overwritten, and a files-only save changes the version, so that a
// second save from the same form is refused.
func TestNewFilesGoToANewSecret(t *testing.T) {
	h := newHarness(t)
	s := h.signIn()
	createAppliance(t, v1alpha1.SetupComplete)
	cs := utimacoProfile("cs", hsmEndpoint(t))
	wantStatus(t, putHsm(t, h, s, []HsmProfileUpdate{cs}), http.StatusAccepted)
	first := filesSecret(t, "cs")
	if !strings.HasPrefix(first.Name, "hsm-cs-f") {
		t.Fatalf("files Secret %s, want hsm-cs-f<hash>", first.Name)
	}
	form, _ := hsmList(t, h, s)

	update := withoutFiles(cs)
	update.Files = &map[string][]byte{"cs_pkcs11_R3.cfg": utimacoCfg(hsmEndpoint(t))}
	wantStatus(t, h.request(http.MethodPut, pathHsm, HsmUpdate{Items: []HsmProfileUpdate{update}, Version: form.Version}, s), http.StatusAccepted)
	second := filesSecret(t, "cs")
	if second.Name == first.Name || string(second.Data["cs_pkcs11_R3.cfg"]) != string((*update.Files)["cs_pkcs11_R3.cfg"]) {
		t.Fatalf("files Secret %s, want a new Secret with the new files", second.Name)
	}
	if got := filesSecrets(t); !reflect.DeepEqual(got, []string{second.Name}) {
		t.Errorf("files Secrets %v, want the one referenced only", got)
	}
	if old := hsmSecret(t, first.Name); old == nil || old.Annotations[hsm.UnreferencedAnnotation] == "" {
		t.Error("the replaced files Secret is not kept marked unreferenced")
	}
	if after, _ := hsmList(t, h, s); after.Version == form.Version {
		t.Error("a files-only save kept the version")
	}

	stale := withoutFiles(cs)
	stale.Files = &map[string][]byte{"cs_pkcs11_R3.cfg": utimacoCfg(hsmEndpoint(t))}
	wantCode(t, h.request(http.MethodPut, pathHsm, HsmUpdate{Items: []HsmProfileUpdate{stale}, Version: form.Version}, s), http.StatusConflict, "hsm_changed")
	if got := filesSecrets(t); !reflect.DeepEqual(got, []string{second.Name}) {
		t.Errorf("files Secrets %v after a stale save, want the referenced one only", got)
	}
}

// TestFilesMergeOntoTheStoredOnes: an edit's files are added to the stored files, replacing one of the same name,
// and removeFiles drops stored files, ignoring a name not stored; a required file is removed only when the edit
// supplies one again. The pre-flight checks the merged files.
func TestFilesMergeOntoTheStoredOnes(t *testing.T) {
	h := newHarness(t)
	s := h.signIn()
	createAppliance(t, v1alpha1.SetupComplete)
	shield := nshieldProfile("shield", hsmEndpoint(t))
	(*shield.Files)["cardlist"] = []byte("cards")
	wantStatus(t, putHsm(t, h, s, []HsmProfileUpdate{shield}), http.StatusAccepted)
	module := "module_" + nshieldESN
	wantFiles := func(want ...string) {
		t.Helper()
		if got := slices.Sorted(maps.Keys(filesSecret(t, "shield").Data)); !reflect.DeepEqual(got, want) {
			t.Errorf("stored files %v, want %v", got, want)
		}
	}

	upload := withoutFiles(shield)
	upload.Files = &map[string][]byte{"softcard_abc": []byte("softcard")}
	wantStatus(t, putHsm(t, h, s, []HsmProfileUpdate{upload}), http.StatusAccepted)
	wantFiles("cardlist", module, "softcard_abc", "world")

	remove := withoutFiles(shield)
	remove.RemoveFiles = &[]string{"cardlist", "absent"}
	wantStatus(t, putHsm(t, h, s, []HsmProfileUpdate{remove}), http.StatusAccepted)
	wantFiles(module, "softcard_abc", "world")

	running := filesSecret(t, "shield").Name
	for _, required := range []string{"world", module} {
		refused := withoutFiles(shield)
		refused.RemoveFiles = &[]string{required}
		rec := putHsm(t, h, s, []HsmProfileUpdate{refused})
		wantStatus(t, rec, http.StatusBadRequest)
		wantField(t, rec.Body.Bytes(), "items[0].removeFiles", "is required")
		rec = h.request(http.MethodPost, pathHsmPreflight, refused, s)
		wantStatus(t, rec, http.StatusBadRequest)
		wantField(t, rec.Body.Bytes(), "removeFiles", "is required")
	}
	if got := filesSecret(t, "shield").Name; got != running {
		t.Errorf("files Secret %s after refused removals, want %s", got, running)
	}

	replaced := withoutFiles(shield)
	replaced.RemoveFiles = &[]string{"world"}
	replaced.Files = &map[string][]byte{"world": []byte("new world")}
	if out, _ := preflight(t, h, s, replaced); !out.Ok {
		t.Errorf("pre-flight %+v of a replaced required file, want it passed", out)
	}
	wantStatus(t, putHsm(t, h, s, []HsmProfileUpdate{replaced}), http.StatusAccepted)
	wantFiles(module, "softcard_abc", "world")
	if got := string(filesSecret(t, "shield").Data["world"]); got != "new world" {
		t.Error("the uploaded world file did not replace the stored one")
	}

	// The stored files of another vendor are not merged onto those of the new vendor.
	wantStatus(t, putHsm(t, h, s, []HsmProfileUpdate{utimacoProfile("cs", hsmEndpoint(t))}), http.StatusAccepted)
	wantStatus(t, putHsm(t, h, s, []HsmProfileUpdate{nshieldProfile("cs", hsmEndpoint(t))}), http.StatusAccepted)
	if got := slices.Sorted(maps.Keys(filesSecret(t, "cs").Data)); !reflect.DeepEqual(got, []string{module, "world"}) {
		t.Errorf("files %v after a vendor change, want those of the new vendor only", got)
	}
	// An incomplete upload for a new vendor is refused on its files, not on removeFiles.
	wantStatus(t, putHsm(t, h, s, []HsmProfileUpdate{utimacoProfile("cs", hsmEndpoint(t))}), http.StatusAccepted)
	incomplete := nshieldProfile("cs", hsmEndpoint(t))
	delete(*incomplete.Files, module)
	incomplete.RemoveFiles = &[]string{"cs_pkcs11_R3.cfg"}
	rec := putHsm(t, h, s, []HsmProfileUpdate{incomplete})
	wantStatus(t, rec, http.StatusBadRequest)
	wantField(t, rec.Body.Bytes(), "items[0].files", "")
}

// TestHsmPreflightReportsAFailedFilesRead answers an error when the stored files cannot be read.
func TestHsmPreflightReportsAFailedFilesRead(t *testing.T) {
	h := newHarness(t)
	s := h.signIn()
	createAppliance(t, v1alpha1.SetupComplete)
	cs := utimacoProfile("cs", hsmEndpoint(t))
	wantStatus(t, putHsm(t, h, s, []HsmProfileUpdate{cs}), http.StatusAccepted)
	working := h.srv.deps.Reader
	t.Cleanup(func() { h.srv.deps.Reader = working })
	h.srv.deps.Reader = failingGet{Client: testClient, name: getAppliance(t).Spec.Hsm[0].FilesRef}
	wantStatus(t, h.request(http.MethodPost, pathHsmPreflight, cs, s), http.StatusInternalServerError)
}

// TestRefusedFilesLeaveTheRunningOnes: a save refused after it staged new files deletes them and leaves the files
// the profile runs as they were.
func TestRefusedFilesLeaveTheRunningOnes(t *testing.T) {
	refuse := false
	c := interceptor.NewClient(watchingClient(t), interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if err := c.Create(ctx, obj, opts...); err != nil || !refuse || !strings.HasPrefix(obj.GetName(), "hsm-cs-f") {
				return err
			}
			a := getAppliance(t)
			a.Spec.Hsm = append(a.Spec.Hsm, v1alpha1.HsmProfile{Name: "other", Kind: v1alpha1.HsmKindNetwork, Vendor: v1alpha1.HsmVendorSoftHSM, SecretRef: "hsm-other-pin"})
			return c.Update(ctx, a)
		},
	})
	h := newHarnessAs(t, c)
	s := h.signIn()
	createAppliance(t, v1alpha1.SetupComplete)
	cs := utimacoProfile("cs", hsmEndpoint(t))
	wantStatus(t, putHsm(t, h, s, []HsmProfileUpdate{cs}), http.StatusAccepted)
	running := filesSecret(t, "cs")

	refuse = true
	update := withoutFiles(cs)
	update.Files = &map[string][]byte{"cs_pkcs11_R3.cfg": utimacoCfg(hsmEndpoint(t))}
	wantCode(t, putHsm(t, h, s, []HsmProfileUpdate{update}), http.StatusConflict, "hsm_changed")
	if got := filesSecrets(t); !reflect.DeepEqual(got, []string{running.Name}) {
		t.Errorf("files Secrets %v, want the running one only", got)
	}
	if after := hsmSecret(t, running.Name); after.ResourceVersion != running.ResourceVersion {
		t.Error("a refused save rewrote the files the profile runs")
	}
}

// TestHsmSaveUndoOutlivesItsDeadline undoes the Secret writes of a save whose Appliance update ran out of time, with
// time of its own, and keeps them when the update went through all the same.
func TestHsmSaveUndoOutlivesItsDeadline(t *testing.T) {
	defer func(d time.Duration) { hsmSaveTimeout = d }(hsmSaveTimeout)
	hsmSaveTimeout = 300 * time.Millisecond
	for _, committed := range []bool{false, true} {
		c := interceptor.NewClient(watchingClient(t), interceptor.Funcs{
			Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
				if _, ok := obj.(*v1alpha1.Appliance); !ok {
					return c.Update(ctx, obj, opts...)
				}
				if committed {
					if err := c.Update(context.Background(), obj, opts...); err != nil {
						return err
					}
				}
				<-ctx.Done()
				return ctx.Err()
			},
		})
		h := newHarnessAs(t, c)
		s := h.signIn()
		createAppliance(t, v1alpha1.SetupComplete)
		wantStatus(t, putHsm(t, h, s, []HsmProfileUpdate{utimacoProfile("cs", hsmEndpoint(t))}), http.StatusInternalServerError)
		kept := len(filesSecrets(t)) == 1 && hsmSecret(t, "hsm-cs-pin") != nil
		if kept != committed {
			t.Errorf("update committed %t: Secrets kept %t, want them kept only for a committed update", committed, kept)
		}
		deleteAppliance(t)
	}
}

// boundKeyData creates the key data claim of the nShield profile name, bound to the Kubernetes node node.
func boundKeyData(t *testing.T, name, node string) {
	t.Helper()
	claim := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Namespace: "ilm-hsm", Name: "hsm-" + name + "-kmdata",
			Annotations: map[string]string{"volume.kubernetes.io/selected-node": node}},
		Spec: corev1.PersistentVolumeClaimSpec{
			AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			Resources:   corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Gi")}},
		},
	}
	if err := testClient.Create(context.Background(), claim); err != nil {
		t.Fatal(err)
	}
	// Nothing removes the claim protection's finalizer here.
	t.Cleanup(func() {
		_ = testClient.Get(context.Background(), client.ObjectKeyFromObject(claim), claim)
		claim.Finalizers = nil
		_ = testClient.Update(context.Background(), claim)
		_ = testClient.Delete(context.Background(), claim)
	})
}

// TestNShieldPlacementFollowsItsKeyData refuses a new tag of an nShield profile that the node its key data is bound to
// does not carry: the broker could not start anywhere else.
func TestNShieldPlacementFollowsItsKeyData(t *testing.T) {
	h := newHarness(t)
	s := h.signIn()
	createAppliance(t, v1alpha1.SetupComplete)
	a := getAppliance(t)
	a.Spec.Cluster.Nodes = []v1alpha1.ClusterNode{
		{HostName: "appliance.example.com", Tags: []string{"a", "c"}},
		{HostName: "other.example.com", Tags: []string{"b"}},
	}
	if err := testClient.Update(context.Background(), a); err != nil {
		t.Fatal(err)
	}
	shield := nshieldProfile("shield", hsmEndpoint(t))
	shield.NodeTag = ptr("a")
	wantStatus(t, putHsm(t, h, s, []HsmProfileUpdate{shield}), http.StatusAccepted)
	// Before the claim is bound the profile goes anywhere.
	moved := withoutFiles(shield)
	moved.NodeTag = ptr("b")
	wantStatus(t, putHsm(t, h, s, []HsmProfileUpdate{moved}), http.StatusAccepted)
	moved.NodeTag = ptr("a")
	wantStatus(t, putHsm(t, h, s, []HsmProfileUpdate{moved}), http.StatusAccepted)

	boundKeyData(t, "shield", "appliance")
	moved.NodeTag = ptr("b")
	rec := putHsm(t, h, s, []HsmProfileUpdate{moved})
	wantStatus(t, rec, http.StatusBadRequest)
	wantField(t, rec.Body.Bytes(), "items[0].nodeTag", "appliance")
	for _, tag := range []string{"c", ""} {
		moved.NodeTag = ptr(tag)
		wantStatus(t, putHsm(t, h, s, []HsmProfileUpdate{moved}), http.StatusAccepted)
	}
}

// TestHsmPutRefusedAfterWritingUndoesTheFiles deletes the files Secret a save created when the profiles changed
// meanwhile.
func TestHsmPutRefusedAfterWritingUndoesTheFiles(t *testing.T) {
	c := interceptor.NewClient(watchingClient(t), interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if err := c.Create(ctx, obj, opts...); err != nil || !strings.HasPrefix(obj.GetName(), "hsm-cs-f") {
				return err
			}
			a := getAppliance(t)
			a.Spec.Hsm = []v1alpha1.HsmProfile{{Name: "other", Kind: v1alpha1.HsmKindNetwork, Vendor: v1alpha1.HsmVendorSoftHSM, SecretRef: "hsm-other-pin"}}
			return c.Update(ctx, a)
		},
	})
	h := newHarnessAs(t, c)
	s := h.signIn()
	createAppliance(t, v1alpha1.SetupComplete)
	wantCode(t, putHsm(t, h, s, []HsmProfileUpdate{utimacoProfile("cs", hsmEndpoint(t))}), http.StatusConflict, "hsm_changed")
	if got := filesSecrets(t); len(got) != 0 {
		t.Errorf("files Secrets %v of the refused save are kept", got)
	}
}

// TestFilesVolumeNameFitsALabel: the operator mounts the files Secret as the volume secret-<name>, and a volume name
// is a DNS-1123 label, so it must fit for the longest profile name.
func TestFilesVolumeNameFitsALabel(t *testing.T) {
	p := v1alpha1.HsmProfile{Name: strings.Repeat("a", 40), Kind: v1alpha1.HsmKindNetwork, Vendor: v1alpha1.HsmVendorUtimaco, Image: utimacoImage,
		FilesRef: hsmFilesSecretName(strings.Repeat("a", 40), map[string][]byte{"cs_pkcs11_R3.cfg": utimacoCfg(1)})}
	c, err := hsm.Render(p, release.HsmImages{Provider: "registry.example.com/provider:1@sha256:" + strings.Repeat("0", 64)}, "uid/1")
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range c.Spec.Sidecars[0].VolumeMounts {
		if errs := validation.IsDNS1123Label(m.Name); len(errs) > 0 {
			t.Errorf("volume %s: %v", m.Name, errs)
		}
	}
}
