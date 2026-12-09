package main

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

const testPIN = "pin-marker-5d2a"

// hsmConsole fakes the HSM API of the console: polls answers the GETs of /hsm in turn, the last one again once the
// others are used, and tests the results of the profile's tests in turn.
type hsmConsole struct {
	mu    sync.Mutex
	polls []string
	tests []string
	saved map[string]any
	gets  int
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
	mux.HandleFunc("POST "+hsmPath+"/{name}/test", func(w http.ResponseWriter, r *http.Request) {
		if r.PathValue("name") != "boot-softhsm" && r.PathValue("name") != "boot-yubihsm" {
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
		if err = c.saveHSMProfile(context.Background(), o, "boot-softhsm", testPIN); err == nil {
			err = c.hsmTested(context.Background(), "boot-softhsm", testPIN)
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
		if err := c.saveHSMProfile(context.Background(), options{vendor: "yubihsm", name: testHostName}, "boot-yubihsm", testPIN); err != nil {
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
			captureStdout(t, func() { err = c.hsmTested(ctx, "boot-softhsm", testPIN) })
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
	out := captureStdout(t, func() { err = c.replugged(context.Background(), "boot-yubihsm", testPIN) })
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
		vendor, pinFile, name string
		replug, ok            bool
	}{
		{vendor: "softhsm", pinFile: "f", ok: true},
		{vendor: "yubihsm", pinFile: "f", name: "n", replug: true, ok: true},
		{vendor: "other", pinFile: "f"},
		{vendor: "softhsm"},
		{vendor: "yubihsm", pinFile: "f"},
		{vendor: "softhsm", pinFile: "f", replug: true},
	}
	for _, tc := range cases {
		o.vendor, o.pinFile, o.name, o.replug = tc.vendor, tc.pinFile, tc.name, tc.replug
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

func TestWaitUntilStopsAtADisclosedPIN(t *testing.T) {
	calls := 0
	err := waitUntil(context.Background(), time.Hour, func() error {
		calls++
		return fmt.Errorf("GET /hsm: %w", errPINDisclosed)
	})
	if !errors.Is(err, errPINDisclosed) || calls != 1 {
		t.Errorf("waitUntil after a disclosed PIN: %v after %d calls, want the disclosure after one", err, calls)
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
