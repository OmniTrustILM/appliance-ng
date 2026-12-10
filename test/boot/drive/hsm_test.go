package main

import (
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

const testPIN = "pin-marker-5d2a"

// hsmConsole fakes the HSM API of the console: polls answers the GETs of /hsm in turn, the last one again once the
// others are used, tests the results of the profile's tests in turn and preflight the pre-flight. The registries
// added are kept by host.
type hsmConsole struct {
	mu          sync.Mutex
	polls       []string
	tests       []string
	preflight   string
	saved       map[string]any
	preflighted map[string]any
	registries  map[string]map[string]string
	// registryAnswer is the body of the answer to a registry added.
	registryAnswer string
	gets           int
}

func (h *hsmConsole) serve(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(h.mux())
	t.Cleanup(srv.Close)
	return srv
}

func (h *hsmConsole) mux() *http.ServeMux {
	next := func(list *[]string) string {
		h.mu.Lock()
		defer h.mu.Unlock()
		answer := (*list)[0]
		if len(*list) > 1 {
			*list = (*list)[1:]
		}
		return answer
	}
	mux := http.NewServeMux()
	mux.HandleFunc("PUT "+hsmPath, func(w http.ResponseWriter, r *http.Request) {
		h.mu.Lock()
		defer h.mu.Unlock()
		_ = json.NewDecoder(r.Body).Decode(&h.saved)
		if h.saved["version"] != "v0" {
			http.Error(w, `{"code":"invalid","field":"version"}`, http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusAccepted)
	})
	mux.HandleFunc("GET "+hsmPath, func(w http.ResponseWriter, _ *http.Request) {
		h.mu.Lock()
		h.gets++
		h.mu.Unlock()
		_, _ = w.Write([]byte(next(&h.polls)))
	})
	mux.HandleFunc("POST "+hsmPreflightPath, func(w http.ResponseWriter, r *http.Request) {
		h.mu.Lock()
		defer h.mu.Unlock()
		_ = json.NewDecoder(r.Body).Decode(&h.preflighted)
		_, _ = w.Write([]byte(h.preflight))
	})
	mux.HandleFunc("PUT "+registriesPath+"{host}", func(w http.ResponseWriter, r *http.Request) {
		h.mu.Lock()
		defer h.mu.Unlock()
		var credentials map[string]string
		_ = json.NewDecoder(r.Body).Decode(&credentials)
		if h.registries == nil {
			h.registries = map[string]map[string]string{}
		}
		h.registries[r.PathValue("host")] = credentials
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte(h.registryAnswer))
	})
	mux.HandleFunc("POST "+hsmPath+"/{name}/test", func(w http.ResponseWriter, r *http.Request) {
		if !slices.Contains([]string{"boot-softhsm", "boot-yubihsm", "boot-utimaco"}, r.PathValue("name")) {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(next(&h.tests)))
	})
	return mux
}

// hsmList is the answer of GET /hsm with the profile name and the status as JSON.
func hsmList(name, status string) string {
	return `{"version":"v0","items":[{"name":"` + name + `","kind":"network","vendor":"softhsm","pinSet":true,"status":` + status + `}]}`
}

const (
	testPassed  = `{"ok":true,"token":"UP"}`
	upAvailable = `{"available":true,"token":"UP"}`
)

func TestHSMProfileSavedAndTested(t *testing.T) {
	fastPolls(t)
	h := &hsmConsole{
		polls: []string{
			`{"items":[],"version":"v0"}`,
			hsmList("boot-softhsm", `{"available":false,"reason":"ConnectorNotReady"}`),
			hsmList("boot-softhsm", upAvailable),
		},
		tests: []string{`{"ok":false,"token":"","reason":"not_running"}`, testPassed},
	}
	c := newClient(h.serve(t).URL, nil, "")
	o := options{vendor: "softhsm"}
	var err error
	out := captureStdout(t, func() {
		if err = c.saveHSMProfile(context.Background(), hsmProfileBody(o, "boot-softhsm", testPIN, nil), hsmSecrets{pin: testPIN}); err == nil {
			err = c.hsmTested(context.Background(), "boot-softhsm", hsmSecrets{pin: testPIN})
		}
	})
	if err != nil {
		t.Fatalf("save and test = %v", err)
	}
	items, _ := h.saved["items"].([]any)
	if len(items) != 1 {
		t.Fatalf("PUT hsm with %v, want one profile", h.saved)
	}
	p, _ := items[0].(map[string]any)
	if p["name"] != "boot-softhsm" || p["kind"] != "network" || p["vendor"] != "softhsm" || p["pin"] != testPIN || p["node"] != nil {
		t.Errorf("PUT hsm with %v, want the network softhsm profile with the PIN", p)
	}
	if strings.Contains(out, testPIN) || !strings.Contains(out, "signed with it") {
		t.Errorf("output %q, want the self test passed and never the PIN", out)
	}
}

func TestYubiHSMProfileNamesTheNode(t *testing.T) {
	h := &hsmConsole{polls: []string{`{"items":[],"version":"v0"}`}, tests: []string{testPassed}}
	c := newClient(h.serve(t).URL, nil, "")
	captureStdout(t, func() {
		o := options{vendor: "yubihsm", name: testHostName}
		if err := c.saveHSMProfile(context.Background(), hsmProfileBody(o, "boot-yubihsm", testPIN, nil), hsmSecrets{pin: testPIN}); err != nil {
			t.Fatalf("saveHSMProfile = %v", err)
		}
	})
	p, _ := h.saved["items"].([]any)[0].(map[string]any)
	if p["kind"] != "usb" || p["vendor"] != "yubihsm" || p["node"] != testHostName {
		t.Errorf("PUT hsm with %v, want the usb yubihsm profile on the node", p)
	}
}

func TestHSMChecksFail(t *testing.T) {
	fastPolls(t)
	cases := map[string]*hsmConsole{
		"a failed sign":        {polls: []string{hsmList("boot-softhsm", upAvailable)}, tests: []string{`{"ok":false,"token":"UP","reason":"sign"}`}},
		"a PIN in the answer":  {polls: []string{hsmList("boot-softhsm", `{"available":true,"token":"UP","reason":"`+testPIN+`"}`)}, tests: []string{testPassed}},
		"a PIN not set":        {polls: []string{strings.Replace(hsmList("boot-softhsm", upAvailable), `"pinSet":true`, `"pinSet":false`, 1)}, tests: []string{testPassed}},
		"a token that is DOWN": {polls: []string{hsmList("boot-softhsm", `{"available":true,"token":"DOWN"}`)}, tests: []string{testPassed}},
		"no profile":           {polls: []string{`{"items":[]}`}, tests: []string{testPassed}},
	}
	for name, h := range cases {
		t.Run(name, func(t *testing.T) {
			c := newClient(h.serve(t).URL, nil, "")
			ctx, cancel := context.WithTimeout(context.Background(), 50*pollInterval)
			defer cancel()
			var err error
			captureStdout(t, func() { err = c.hsmTested(ctx, "boot-softhsm", hsmSecrets{pin: testPIN}) })
			if err == nil {
				t.Fatal("hsmTested passed")
			}
			if strings.Contains(err.Error(), testPIN) {
				t.Errorf("error %q holds the PIN", err)
			}
		})
	}
}

func TestReplugWaitsForTheRecovery(t *testing.T) {
	fastPolls(t)
	yubi := func(status string) string {
		return `{"items":[{"name":"boot-yubihsm","kind":"usb","vendor":"yubihsm","pinSet":true,"status":` + status + `}]}`
	}
	h := &hsmConsole{
		polls: []string{
			yubi(`{"available":true,"devicePresent":true,"token":"UP","lastRecovery":"2026-01-01T00:00:00Z"}`),
			yubi(`{"available":false,"devicePresent":false,"reason":"DeviceAbsent","lastRecovery":"2026-01-01T00:00:00Z"}`),
			yubi(`{"available":true,"devicePresent":true,"token":"UP","lastRecovery":"2026-01-01T00:00:00Z"}`),
			yubi(`{"available":false,"devicePresent":true,"reason":"ConnectorNotReady","lastRecovery":"2026-01-01T00:05:00Z"}`),
			yubi(`{"available":true,"devicePresent":true,"token":"UP","lastRecovery":"2026-01-01T00:05:00Z"}`),
		},
		tests: []string{testPassed},
	}
	c := newClient(h.serve(t).URL, nil, "")
	var err error
	out := captureStdout(t, func() { err = c.replugged(context.Background(), "boot-yubihsm", hsmSecrets{pin: testPIN}) })
	if err != nil {
		t.Fatalf("replugged = %v", err)
	}
	if h.gets != 5 {
		t.Errorf("replugged read the status %d times, want until the recreated pod is available", h.gets)
	}
	for _, want := range []string{"unplug the YubiHSM", "plug the YubiHSM", "recreated the pod", "signed with it"} {
		if !strings.Contains(out, want) {
			t.Errorf("output %q does not say %q", out, want)
		}
	}
}

func TestValidateRequiresTheHSMFlags(t *testing.T) {
	o := options{user: "u", password: "p", seedFile: "s", hostName: "h"}
	cases := []struct {
		vendor, pinFile, name, image, user, passwordFile string
		files                                            []string
		replug, ok                                       bool
	}{
		{vendor: "softhsm", pinFile: "f", ok: true},
		{vendor: "yubihsm", pinFile: "f", name: "n", replug: true, ok: true},
		{vendor: "utimaco", pinFile: "f", image: testSidecar, files: []string{"c"}, ok: true},
		{vendor: "utimaco", pinFile: "f", image: testSidecar, files: []string{"c"}, user: "u", passwordFile: "p", ok: true},
		{vendor: "other", pinFile: "f"},
		{vendor: "softhsm"},
		{vendor: "yubihsm", pinFile: "f"},
		{vendor: "softhsm", pinFile: "f", replug: true},
		{vendor: "utimaco", pinFile: "f", files: []string{"c"}},
		{vendor: "utimaco", pinFile: "f", image: testSidecar},
		{vendor: "utimaco", pinFile: "f", image: "library/x@sha256:" + strings.Repeat("0", 64), files: []string{"c"}},
		{vendor: "utimaco", pinFile: "f", image: "pkcs11-sidecar-utimaco@sha256:" + strings.Repeat("0", 64), files: []string{"c"}},
		{vendor: "utimaco", pinFile: "f", image: testSidecar, files: []string{"c"}, user: "u"},
		{vendor: "utimaco", pinFile: "f", image: testSidecar, files: []string{"c"}, replug: true},
		{vendor: "softhsm", pinFile: "f", image: testSidecar},
		{vendor: "softhsm", pinFile: "f", files: []string{"c"}},
	}
	for _, tc := range cases {
		o.vendor, o.pinFile, o.name, o.replug = tc.vendor, tc.pinFile, tc.name, tc.replug
		o.image, o.vendorFiles, o.registryUser, o.registryPasswordFile = tc.image, tc.files, tc.user, tc.passwordFile
		if err := o.validate(cmdHSM); (err == nil) != tc.ok {
			t.Errorf("validate hsm %+v = %v, want ok %v", tc, err, tc.ok)
		}
	}
}

// hsmCommandConsole serves the HSM API of h behind the built-in certificate for testHostName, with a sign-in, and the
// audit log answer audit.
func hsmCommandConsole(t *testing.T, h *hsmConsole, audit string) *httptest.Server {
	t.Helper()
	_, rootPEM, served := builtinCA(t, testHostName)
	mux := h.mux()
	mux.HandleFunc("GET /appliance/api/v1/ca.pem", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(rootPEM) })
	mux.HandleFunc("GET /healthz", func(http.ResponseWriter, *http.Request) {})
	mux.HandleFunc("POST /appliance/api/v1/session", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"csrfToken":"t"}`))
	})
	mux.HandleFunc("GET /appliance/api/v1/audit", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(audit)) })
	mux.HandleFunc("GET /appliance/api/v1/status", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`{}`)) })
	srv := httptest.NewUnstartedServer(mux)
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{served}}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return srv
}

// hsmOptions returns the options of drive hsm against url with the PIN and a TOTP seed in files of a test directory.
func hsmOptions(t *testing.T, url string) options {
	t.Helper()
	dir := t.TempDir()
	o := options{url: url, user: "admin", password: "p", hostName: testHostName, vendor: "softhsm",
		seedFile: filepath.Join(dir, "seed"), pinFile: filepath.Join(dir, "pin")}
	if err := writeSeed(o.seedFile, "JBSWY3DPEHPK3PXP", time.Unix(0, 0)); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(o.pinFile, []byte(testPIN+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return o
}

func TestHSMCommand(t *testing.T) {
	fastPolls(t)
	h := &hsmConsole{polls: []string{hsmList("boot-softhsm", upAvailable)}, tests: []string{testPassed}}
	o := hsmOptions(t, hsmCommandConsole(t, h, `{"items":[]}`).URL)
	var err error
	out := captureStdout(t, func() { err = hsmCommand(context.Background(), o) })
	if err != nil {
		t.Fatalf("hsmCommand = %v", err)
	}
	if h.saved == nil || strings.Contains(out, testPIN) || !strings.Contains(out, "no answer holds the PIN") {
		t.Errorf("saved %v, output %q, want the profile saved and tested and the PIN never printed", h.saved, out)
	}

	h = &hsmConsole{polls: []string{hsmList("boot-softhsm", upAvailable)}, tests: []string{testPassed}}
	o = hsmOptions(t, hsmCommandConsole(t, h, `{"items":[]}`).URL)
	o.present = true
	captureStdout(t, func() { err = hsmCommand(context.Background(), o) })
	if err != nil || h.saved != nil {
		t.Errorf("hsmCommand --present = %v, saved %v, want the saved profile tested without a save", err, h.saved)
	}
}

func TestHSMCommandFindsThePINInTheAuditLog(t *testing.T) {
	fastPolls(t)
	h := &hsmConsole{polls: []string{hsmList("boot-softhsm", upAvailable)}, tests: []string{testPassed}}
	o := hsmOptions(t, hsmCommandConsole(t, h, `{"items":[{"details":"`+testPIN+`"}]}`).URL)
	var err error
	captureStdout(t, func() { err = hsmCommand(context.Background(), o) })
	if err == nil || !strings.Contains(err.Error(), "audit") || strings.Contains(err.Error(), testPIN) {
		t.Errorf("hsmCommand = %v, want the audit log's answer named, not the PIN", err)
	}
	if err := os.WriteFile(o.pinFile, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := hsmCommand(context.Background(), o); err == nil {
		t.Error("hsmCommand with an empty PIN file passed")
	}
}

func TestHoldsPINFindsAnEscapedPIN(t *testing.T) {
	pin := `0001pass"word\x`
	for _, tc := range []struct {
		data string
		want bool
	}{
		{`{"pin":"0001pass\"word\\x"}`, true},
		{"0001pass\"word\\x", true},
		{`{"pinSet":true}`, false},
	} {
		if got := holdsPIN([]byte(tc.data), pin); got != tc.want {
			t.Errorf("holdsPIN(%s) = %v, want %v", tc.data, got, tc.want)
		}
	}
}

func TestWaitUntilStopsAtADisclosedSecret(t *testing.T) {
	for _, disclosed := range []error{errPINDisclosed, errFileDisclosed, errPasswordDisclosed} {
		calls := 0
		err := waitUntil(context.Background(), time.Hour, func() error {
			calls++
			return fmt.Errorf("GET /hsm: %w", disclosed)
		})
		if !errors.Is(err, disclosed) || calls != 1 {
			t.Errorf("waitUntil after %q: %v after %d calls, want the disclosure after one", disclosed, err, calls)
		}
	}
}

func TestAnswerWithoutPINChecksAnErrorAnswer(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, `{"code":"invalid","message":"PIN `+testPIN+` refused"}`, http.StatusBadRequest)
	}))
	t.Cleanup(srv.Close)
	_, err := newClient(srv.URL, nil, "").answerWithoutPIN(context.Background(), http.MethodPut, hsmPath, nil, testPIN)
	if !errors.Is(err, errPINDisclosed) || strings.Contains(err.Error(), testPIN) {
		t.Errorf("an error answer holding the PIN: %v, want errPINDisclosed without the PIN", err)
	}
}

const (
	testSidecar = "hub.example.com/hsm/pkcs11-sidecar-utimaco@sha256:" +
		"0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	testRegistryPassword = "registry-secret-7c1e"
	testCfg              = "# marker-line-of-the-test-cfg\n[HSMCluster]\nDevices = 3001@10.0.2.2\n"
	testPreflightPassed  = `{"ok":true,"warnings":["The registry hub.example.com is not on the Registries page."]}`
)

// utimacoOptions returns the options of drive hsm --vendor utimaco against url with a cfg and the registry's
// credentials in files of a test directory.
func utimacoOptions(t *testing.T, url string) options {
	t.Helper()
	o := hsmOptions(t, url)
	dir := filepath.Dir(o.pinFile)
	o.vendor, o.image, o.registryUser = "utimaco", testSidecar, "robot"
	o.registryPasswordFile = filepath.Join(dir, "registry.password")
	o.vendorFiles = []string{filepath.Join(dir, "cs_pkcs11_R3.cfg")}
	if err := os.WriteFile(o.registryPasswordFile, []byte(testRegistryPassword+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(o.vendorFiles[0], []byte(testCfg), 0o600); err != nil {
		t.Fatal(err)
	}
	return o
}

func TestUtimacoProfileSavedWithImageAndFiles(t *testing.T) {
	fastPolls(t)
	h := &hsmConsole{polls: []string{hsmList("boot-utimaco", upAvailable)}, tests: []string{testPassed}, preflight: testPreflightPassed}
	o := utimacoOptions(t, hsmCommandConsole(t, h, `{"items":[]}`).URL)
	var err error
	out := captureStdout(t, func() { err = hsmCommand(context.Background(), o) })
	if err != nil {
		t.Fatalf("hsmCommand = %v", err)
	}
	if got := h.registries["hub.example.com"]; got["username"] != "robot" || got["password"] != testRegistryPassword {
		t.Errorf("registries added %v, want hub.example.com with the user and the password", h.registries)
	}
	items, _ := h.saved["items"].([]any)
	if len(items) != 1 {
		t.Fatalf("PUT hsm with %v, want one profile", h.saved)
	}
	cfg := base64.StdEncoding.EncodeToString([]byte(testCfg))
	for what, p := range map[string]any{"pre-flight": h.preflighted, "save": items[0]} {
		profile, _ := p.(map[string]any)
		files, _ := profile["files"].(map[string]any)
		if profile["name"] != "boot-utimaco" || profile["kind"] != "network" || profile["vendor"] != "utimaco" ||
			profile["image"] != testSidecar || profile["pin"] != testPIN || files["cs_pkcs11_R3.cfg"] != cfg || len(files) != 1 {
			t.Errorf("%s with %v, want the network utimaco profile with the image, the PIN and the cfg", what, profile)
		}
	}
	for _, secret := range []string{testPIN, testRegistryPassword, "marker-line"} {
		if strings.Contains(out, secret) {
			t.Errorf("output %q holds %q", out, secret)
		}
	}
	for _, want := range []string{"pre-flight warning: The registry hub.example.com", "signed with it", "no answer holds"} {
		if !strings.Contains(out, want) {
			t.Errorf("output %q does not say %q", out, want)
		}
	}
}

func TestUtimacoRunStops(t *testing.T) {
	fastPolls(t)
	cfgLine := "# marker-line-of-the-test-cfg"
	cases := map[string]struct {
		preflight, audit, poll, test, registry string
		saved                                  bool
		want                                   string
	}{
		"at a failed pre-flight": {
			preflight: `{"ok":false,"field":"files","name":"cs_pkcs11_R3.cfg","reason":"cs_pkcs11_R3.cfg: has no [HSMCluster] block","warnings":[]}`,
			audit:     `{"items":[]}`, want: "files cs_pkcs11_R3.cfg: cs_pkcs11_R3.cfg: has no",
		},
		"at a registry answer that holds the password": {
			preflight: testPreflightPassed, audit: `{"items":[]}`, registry: `{"message":"` + testRegistryPassword + `"}`,
			want: errPasswordDisclosed.Error(),
		},
		// The save reads the version from the same list, so the run stops before it.
		"at a list that holds a line of the cfg": {
			preflight: testPreflightPassed, audit: `{"items":[]}`, poll: `{"available":true,"token":"UP","reason":"` + cfgLine + `"}`,
			want: errFileDisclosed.Error(),
		},
		"at a self test that holds a line of the cfg": {
			preflight: testPreflightPassed, audit: `{"items":[]}`, test: `{"ok":true,"token":"UP","reason":"` + cfgLine + `"}`,
			saved: true, want: errFileDisclosed.Error(),
		},
		"at a pre-flight that holds the PIN": {
			preflight: `{"ok":true,"reason":"` + testPIN + `"}`, audit: `{"items":[]}`, want: errPINDisclosed.Error(),
		},
		"at a pre-flight that holds the cfg": {
			preflight: `{"ok":true,"reason":"` + base64.StdEncoding.EncodeToString([]byte(testCfg)) + `"}`,
			audit:     `{"items":[]}`, want: errFileDisclosed.Error(),
		},
		"at an audit log that holds a line of the cfg": {
			preflight: testPreflightPassed, audit: `{"items":[{"details":"# marker-line-of-the-test-cfg"}]}`,
			saved: true, want: errFileDisclosed.Error(),
		},
		"at an audit log that holds the registry password": {
			preflight: testPreflightPassed, audit: `{"items":[{"details":"` + testRegistryPassword + `"}]}`,
			saved: true, want: errPasswordDisclosed.Error(),
		},
		"at a pre-flight that holds the registry password": {
			preflight: `{"ok":true,"reason":"` + testRegistryPassword + `"}`, audit: `{"items":[]}`, want: errPasswordDisclosed.Error(),
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			poll, test := upAvailable, testPassed
			if tc.poll != "" {
				poll = tc.poll
			}
			if tc.test != "" {
				test = tc.test
			}
			h := &hsmConsole{polls: []string{hsmList("boot-utimaco", poll)}, tests: []string{test}, preflight: tc.preflight, registryAnswer: tc.registry}
			o := utimacoOptions(t, hsmCommandConsole(t, h, tc.audit).URL)
			var err error
			out := captureStdout(t, func() { err = hsmCommand(context.Background(), o) })
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("hsmCommand = %v, want %q", err, tc.want)
			}
			if (h.saved != nil) != tc.saved {
				t.Errorf("saved %v, want saved %v", h.saved, tc.saved)
			}
			for _, secret := range []string{testPIN, "marker-line", testRegistryPassword} {
				if strings.Contains(err.Error(), secret) || strings.Contains(out, secret) {
					t.Errorf("error %q or output %q holds %q", err, out, secret)
				}
			}
		})
	}
}

func TestUtimacoRunNeedsItsFiles(t *testing.T) {
	h := &hsmConsole{preflight: testPreflightPassed}
	o := utimacoOptions(t, hsmCommandConsole(t, h, `{"items":[]}`).URL)
	o.vendorFiles = append(o.vendorFiles, filepath.Join(t.TempDir(), "missing"))
	if err := hsmCommand(context.Background(), o); err == nil || h.preflighted != nil {
		t.Errorf("hsmCommand with a missing vendor file = %v, pre-flight %v, want it refused before any call", err, h.preflighted)
	}
	o = utimacoOptions(t, hsmCommandConsole(t, h, `{"items":[]}`).URL)
	if err := os.WriteFile(o.registryPasswordFile, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	captureStdout(t, func() {
		if err := hsmCommand(context.Background(), o); err == nil || h.registries != nil {
			t.Errorf("hsmCommand with an empty registry password = %v, registries %v, want it refused", err, h.registries)
		}
	})
}

func TestHoldsFile(t *testing.T) {
	content := []byte("[Global]\nDevices = 3001@10.0.2.2\n")
	for _, tc := range []struct {
		data string
		want bool
	}{
		{string(content), true},
		{base64.StdEncoding.EncodeToString(content), true},
		{`{"reason":"Devices = 3001@10.0.2.2 failed"}`, true},
		{`{"files":[{"name":"cs_pkcs11_R3.cfg","size":34}],"reason":"[Global]"}`, false},
	} {
		if got := holdsFile([]byte(tc.data), content); got != tc.want {
			t.Errorf("holdsFile(%s) = %v, want %v", tc.data, got, tc.want)
		}
	}
	quoted := []byte("[Global]\nLabel = \"canary\\token\"\n")
	for _, data := range []string{
		`{"reason":"[Global]\nLabel = \"canary\\token\"\n"}`,
		`{"reason":"Label = \"canary\\token\" failed"}`,
	} {
		if !holdsFile([]byte(data), quoted) {
			t.Errorf("holdsFile(%s) of a quoted line = false, want true", data)
		}
	}
	if holdsFile([]byte("anything"), nil) {
		t.Error("holdsFile of an empty file = true")
	}
}

func TestImageRegistry(t *testing.T) {
	for image, want := range map[string]string{
		testSidecar:                 "hub.example.com",
		"registry:5000/x@sha256:00": "registry:5000",
		"localhost/x@sha256:00":     "localhost",
		"library/x@sha256:00":       "",
		"x@sha256:00":               "",
		"hub.example.com/":          "",
		"hub.example.com@sha256:00": "",
	} {
		host, ok := imageRegistry(image)
		if host != want || ok != (want != "") {
			t.Errorf("imageRegistry(%s) = %q, %v, want %q", image, host, ok, want)
		}
	}
}

func TestReadVendorFilesRefusesTwoOfOneName(t *testing.T) {
	a, b := filepath.Join(t.TempDir(), "cs_pkcs11_R3.cfg"), filepath.Join(t.TempDir(), "cs_pkcs11_R3.cfg")
	for _, path := range []string{a, b} {
		if err := os.WriteFile(path, []byte(testCfg), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := readVendorFiles([]string{a, b}); err == nil || !strings.Contains(err.Error(), "two vendor files are named cs_pkcs11_R3.cfg") {
		t.Errorf("readVendorFiles of two files of one name = %v, want it refused", err)
	}
	files, err := readVendorFiles([]string{a})
	if err != nil || string(files["cs_pkcs11_R3.cfg"]) != testCfg {
		t.Errorf("readVendorFiles = %v, %v, want the file under its base name", files, err)
	}
}
