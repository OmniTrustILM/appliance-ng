package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const (
	supportPassword = "correct horse battery staple"
	supportSeed     = "JBSWY3DPEHPK3PXPJBSWY3DPEHPK3PXP"
	supportCode     = "setup-code-0123456789"
	supportILMPass  = "ilm admin pass/+ word"
)

func supportSecretsUnderTest() []knownSecret {
	return []knownSecret{
		{"the administrator password", supportPassword}, {"the TOTP seed", supportSeed},
		{"the setup code", supportCode}, {"the ILM administrator password", supportILMPass},
	}
}

// bundleFiles are the files of a healthy bundle, by name below its root.
func bundleFiles() map[string]string {
	return map[string]string{
		"manifest.json":                `{"appliance":"ilm","files":[],"errors":["talos/ilm: unreachable"]}`,
		"appliance/appliance.json":     `{"spec":{}}`,
		"audit/appliance-audit.jsonl":  `{"action":"sign-in"}` + "\n",
		"kubernetes/nodes.json":        `[]`,
		"logs/cert-manager/cm/app.log": "started\n",
		"talos/ilm/services.yaml":      "services\n",
	}
}

func buildBundle(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for name, body := range files {
		if err := tw.WriteHeader(&tar.Header{Name: "appliance-support-ilm-20261214T150405Z/" + name, Mode: 0o600, Size: int64(len(body)), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

type supportConsole struct {
	bundle []byte
	// audit is the answer to the audit export.
	audit string
	// states are the states the bundle reports one after the other; the last one repeats.
	states []string
	reads  atomic.Int32
	posted atomic.Value
	query  atomic.Value
}

func (s *supportConsole) serve(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "POST /appliance/api/v1/support/bundle":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			s.posted.Store(body)
			w.WriteHeader(http.StatusAccepted)
		case "GET /appliance/api/v1/support/bundle":
			i := min(int(s.reads.Add(1))-1, len(s.states)-1)
			st := map[string]any{"state": s.states[i], "progress": 50, "encryptAvailable": false}
			switch s.states[i] {
			case "ready":
				st["fileName"], st["sizeBytes"] = "appliance-support-ilm-20261214T150405Z.tar.gz", len(s.bundle)
			case "failed":
				st["error"] = "kubernetes: refused"
			}
			_ = json.NewEncoder(w).Encode(st)
		case "GET /appliance/api/v1/support/bundle/file":
			_, _ = w.Write(s.bundle)
		case "GET /appliance/api/v1/audit/export":
			s.query.Store(r.URL.Query())
			_, _ = w.Write([]byte(s.audit))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func fastPolling(t *testing.T) {
	t.Helper()
	savedPoll, savedTimeout := pollInterval, supportTimeout
	pollInterval, supportTimeout = time.Millisecond, 200*time.Millisecond
	t.Cleanup(func() { pollInterval, supportTimeout = savedPoll, savedTimeout })
}

func TestDriveSupportChecksTheBundleAndTheAuditExport(t *testing.T) {
	fastPolling(t)
	console := &supportConsole{bundle: buildBundle(t, bundleFiles()), audit: `{"action":"sign-in"}` + "\n", states: []string{"running", "running", "ready"}}
	srv := console.serve(t)
	dir := filepath.Join(t.TempDir(), "support")

	var runErr error
	out := captureStdout(t, func() {
		runErr = newClient(srv.URL, nil, "").checkSupport(context.Background(), dir, supportSecretsUnderTest())
	})
	if runErr != nil {
		t.Fatalf("checkSupport = %v", runErr)
	}
	posted, _ := console.posted.Load().(map[string]any)
	if posted["window"] != "24h" || posted["includeIlmLogs"] != true {
		t.Errorf("the bundle was asked for with %v, want window 24h and the ILM logs", posted)
	}
	query, _ := console.query.Load().(url.Values)
	from, errFrom := time.Parse(time.RFC3339, query.Get("from"))
	to, errTo := time.Parse(time.RFC3339, query.Get("to"))
	if errFrom != nil || errTo != nil || to.Sub(from) < 23*time.Hour || to.Sub(from) > 25*time.Hour || query.Get("format") != "jsonl" {
		t.Errorf("the audit export was asked for with %v, want the last day as JSON lines", query)
	}
	for _, name := range []string{"appliance-support-ilm-20261214T150405Z.tar.gz", "appliance-audit.jsonl"} {
		if info, err := os.Stat(filepath.Join(dir, name)); err != nil || info.Mode().Perm() != 0o600 {
			t.Errorf("%s = %v, %v, want a file with mode 0600", name, info, err)
		}
	}
	for _, s := range supportSecretsUnderTest() {
		if strings.Contains(out, s.value) {
			t.Errorf("drive printed %s:\n%s", s.label, out)
		}
	}
	for _, want := range []string{"kubernetes", "logs", "talos", "audit"} {
		if !strings.Contains(out, want) {
			t.Errorf("drive printed no count of %s:\n%s", want, out)
		}
	}
}

func TestDriveSupportRefusesASecretInTheBundle(t *testing.T) {
	fastPolling(t)
	for _, s := range supportSecretsUnderTest() {
		for encoding, form := range secretForms(s.value) {
			t.Run(s.label+" as "+encoding, func(t *testing.T) {
				files := bundleFiles()
				files["logs/cert-manager/cm/app.log"] = "line one\nleaked " + form + " here\n"
				srv := (&supportConsole{bundle: buildBundle(t, files), audit: "{}\n", states: []string{"ready"}}).serve(t)
				dir := t.TempDir()
				err := newClient(srv.URL, nil, "").checkSupport(context.Background(), dir, supportSecretsUnderTest())
				if err == nil {
					t.Fatal("checkSupport passed a bundle that holds a secret")
				}
				if strings.Contains(err.Error(), form) || strings.Contains(err.Error(), s.value) {
					t.Errorf("the error shows the secret: %v", err)
				}
				if !strings.Contains(err.Error(), s.label) || !strings.Contains(err.Error(), "app.log") {
					t.Errorf("the error = %v, want the secret's label and the file", err)
				}
				if entries, _ := os.ReadDir(dir); len(entries) != 0 {
					t.Errorf("a bundle that leaks was kept: %v", entries)
				}
			})
		}
	}
}

func TestDriveSupportRefusesASecretInTheAuditExport(t *testing.T) {
	fastPolling(t)
	srv := (&supportConsole{bundle: buildBundle(t, bundleFiles()), audit: `{"details":"` + supportPassword + `"}` + "\n", states: []string{"ready"}}).serve(t)
	err := newClient(srv.URL, nil, "").checkSupport(context.Background(), t.TempDir(), supportSecretsUnderTest())
	if err == nil || strings.Contains(err.Error(), supportPassword) || !strings.Contains(err.Error(), "audit export") {
		t.Errorf("checkSupport = %v, want an error about the audit export that does not show the secret", err)
	}
}

func TestDriveSupportBundleProblems(t *testing.T) {
	fastPolling(t)
	without := func(name string) map[string]string {
		files := bundleFiles()
		delete(files, name)
		return files
	}
	badManifest := bundleFiles()
	badManifest["manifest.json"] = "not json"
	big := bundleFiles()
	big["logs/cert-manager/cm/app.log"] = strings.Repeat("x", 4<<10)
	for name, tc := range map[string]struct {
		console *supportConsole
		limit   int64
		want    string
	}{
		"never ready": {&supportConsole{bundle: nil, states: []string{"running"}}, 0, "did not finish"},
		"failed":      {&supportConsole{bundle: nil, states: []string{"running", "failed"}}, 0, "kubernetes: refused"},
		"no manifest": {&supportConsole{bundle: buildBundle(t, without("manifest.json")), audit: "{}\n", states: []string{"ready"}}, 0, "manifest.json"},
		"bad manifest": {&supportConsole{bundle: buildBundle(t, badManifest), audit: "{}\n", states: []string{"ready"}}, 0,
			"manifest.json"},
		"no talos":  {&supportConsole{bundle: buildBundle(t, without("talos/ilm/services.yaml")), audit: "{}\n", states: []string{"ready"}}, 0, "talos"},
		"no logs":   {&supportConsole{bundle: buildBundle(t, without("logs/cert-manager/cm/app.log")), audit: "{}\n", states: []string{"ready"}}, 0, "logs"},
		"too large": {&supportConsole{bundle: buildBundle(t, big), audit: "{}\n", states: []string{"ready"}}, 1 << 10, "larger than"},
		"not a bundle": {&supportConsole{bundle: []byte("plain"), audit: "{}\n", states: []string{"ready"}}, 0,
			"read the bundle"},
	} {
		t.Run(name, func(t *testing.T) {
			if tc.limit > 0 {
				saved := supportSizeLimit
				supportSizeLimit = tc.limit
				t.Cleanup(func() { supportSizeLimit = saved })
			}
			srv := tc.console.serve(t)
			err := newClient(srv.URL, nil, "").checkSupport(context.Background(), t.TempDir(), supportSecretsUnderTest())
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("checkSupport = %v, want an error with %q", err, tc.want)
			}
		})
	}
}

func TestDriveSupportCapsOnlyTheLogs(t *testing.T) {
	fastPolling(t)
	saved := supportSizeLimit
	supportSizeLimit = 1 << 10
	t.Cleanup(func() { supportSizeLimit = saved })
	files := bundleFiles()
	files["kubernetes/ilm/events.json"] = "[" + strings.Repeat(`"event",`, 1<<10) + `"event"]`
	console := &supportConsole{bundle: buildBundle(t, files), audit: "{}\n", states: []string{"ready"}}
	srv := console.serve(t)
	if err := newClient(srv.URL, nil, "").checkSupport(context.Background(), t.TempDir(), supportSecretsUnderTest()); err != nil {
		t.Errorf("checkSupport of a bundle whose logs keep within the cap = %v", err)
	}
}

func TestDriveSupportAuditExportMustBeJSONLines(t *testing.T) {
	fastPolling(t)
	for name, audit := range map[string]string{"empty": "", "not JSON": "time,user\n"} {
		t.Run(name, func(t *testing.T) {
			srv := (&supportConsole{bundle: buildBundle(t, bundleFiles()), audit: audit, states: []string{"ready"}}).serve(t)
			if err := newClient(srv.URL, nil, "").checkSupport(context.Background(), t.TempDir(), supportSecretsUnderTest()); err == nil {
				t.Error("checkSupport passed an audit export that is not JSON lines")
			}
		})
	}
}

func TestSecretFormsCoverEveryEncoding(t *testing.T) {
	forms := secretForms(supportILMPass)
	raw := []byte(supportILMPass)
	for encoding, want := range map[string]string{
		"plain":              supportILMPass,
		"base64":             base64.StdEncoding.EncodeToString(raw),
		"unpadded base64":    base64.RawStdEncoding.EncodeToString(raw),
		"base64url":          base64.URLEncoding.EncodeToString(raw),
		"unpadded base64url": base64.RawURLEncoding.EncodeToString(raw),
		"hex":                hex.EncodeToString(raw),
		"upper-case hex":     strings.ToUpper(hex.EncodeToString(raw)),
		"URL query escaped":  url.QueryEscape(supportILMPass),
		"URL path escaped":   url.PathEscape(supportILMPass),
		"JSON escaped":       strings.ReplaceAll(supportILMPass, "&", `\u0026`),
	} {
		if forms[encoding] != want {
			t.Errorf("form %q = %q, want %q", encoding, forms[encoding], want)
		}
	}
}

func TestSupportNeedsTheKitAndADirectory(t *testing.T) {
	base := options{user: "admin", password: "p", seedFile: "s", hostName: "h", kitFile: "k", passphraseFile: "p", dir: "d"}
	if err := base.validate(cmdSupport); err != nil {
		t.Errorf("validate = %v, want the flags of support accepted", err)
	}
	for name, mutate := range map[string]func(*options){
		"kit": func(o *options) { o.kitFile = "" }, "passphrase": func(o *options) { o.passphraseFile = "" },
		"dir": func(o *options) { o.dir = "" },
	} {
		o := base
		mutate(&o)
		if err := o.validate(cmdSupport); err == nil {
			t.Errorf("validate passed without the %s", name)
		}
	}
}

func TestDriveSupportFindsASecretPastTheLogCapInAnotherFile(t *testing.T) {
	fastPolling(t)
	saved := supportSizeLimit
	supportSizeLimit = 1 << 10
	t.Cleanup(func() { supportSizeLimit = saved })
	files := bundleFiles()
	files["kubernetes/ilm/events.json"] = `["` + strings.Repeat("e", 4<<10) + `","` + supportPassword + `"]`
	srv := (&supportConsole{bundle: buildBundle(t, files), audit: "{}\n", states: []string{"ready"}}).serve(t)
	err := newClient(srv.URL, nil, "").checkSupport(context.Background(), t.TempDir(), supportSecretsUnderTest())
	if err == nil || strings.Contains(err.Error(), supportPassword) || !strings.Contains(err.Error(), "events.json") {
		t.Errorf("checkSupport = %v, want an error about events.json that does not show the secret", err)
	}
}
