package main

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/OmniTrustILM/appliance-ng/internal/recovery"
	"github.com/OmniTrustILM/appliance-ng/internal/setup"
)

// platformConsole models the updates API through an update and its rollback: the uploaded bundle is loaded, an
// update steps to done, a rollback waits for its kit once, is resumed and steps to done, and the status shows the ILM
// version that runs. A system bundle, uploaded as one, is loaded as system bundle 0.1.0; once its update is done the
// status shows the versions of that release. On a cluster the update shows the next of rolling as its nodes' progress
// on each poll, keeping the last, and the cluster lists clusterNodes.
type platformConsole struct {
	mu                  sync.Mutex
	started             map[string]any
	rolledBack, resumed map[string]string
	steps               []string
	failAt              string
	offer               map[string]any
	ilm                 string
	kind, from, to      string
	uploadKind          string
	versions            map[string]string
	rolling             [][]map[string]any
	clusterNodes        []map[string]any
}

// systemVersions are the versions of system bundle 0.1.0.
var systemVersions = map[string]string{"appliance": "0.1.0", "talos": "v1.14.5", "kubernetes": "v1.37.1"}

func (pc *platformConsole) serve(t *testing.T) *httptest.Server {
	t.Helper()
	reply := func(w http.ResponseWriter, body any) { _ = json.NewEncoder(w).Encode(body) }
	mux := http.NewServeMux()
	mux.HandleFunc("PUT /appliance/api/v1/updates/upload", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		pc.mu.Lock()
		pc.uploadKind = r.URL.Query().Get("kind")
		pc.mu.Unlock()
		w.WriteHeader(http.StatusAccepted)
	})
	mux.HandleFunc("GET /appliance/api/v1/updates", func(w http.ResponseWriter, _ *http.Request) {
		pc.mu.Lock()
		defer pc.mu.Unlock()
		load := map[string]any{"state": "loaded", "kind": "platform", "version": "0.1.1"}
		if pc.uploadKind == kindSystem {
			load = map[string]any{"state": "loaded", "kind": kindSystem, "version": "0.1.0"}
		}
		body := map[string]any{
			"available": []any{}, "loaded": []map[string]any{{"kind": "platform", "version": "0.1.1", "arch": "arm64", "ilm": "2.20.0"}},
			"load":     load,
			"rollback": pc.offer,
		}
		if pc.kind != "" {
			u := map[string]any{"kind": pc.kind, "from": pc.from, "to": pc.to, "step": pc.steps[0]}
			if pc.steps[0] == pc.failAt {
				u["message"] = "timeout"
			}
			if pc.kind == kindSystem && len(pc.rolling) > 0 {
				u["nodes"] = pc.rolling[0]
				if len(pc.rolling) > 1 {
					pc.rolling = pc.rolling[1:]
				}
			}
			if len(pc.steps) > 1 && pc.steps[0] != restoreStepPause {
				pc.steps = pc.steps[1:]
			}
			if pc.steps[0] == restoreStepDone {
				pc.ilm = map[string]string{kindPlatform: "2.20.0", kindRollback: "2.19.0", kindSystem: "2.20.0"}[pc.kind]
				if pc.kind == kindSystem {
					pc.versions = systemVersions
				}
			}
			body["update"] = u
		}
		reply(w, body)
	})
	mux.HandleFunc("POST /appliance/api/v1/updates/platform", func(w http.ResponseWriter, r *http.Request) {
		pc.mu.Lock()
		defer pc.mu.Unlock()
		_ = json.NewDecoder(r.Body).Decode(&pc.started)
		pc.kind, pc.from, pc.to = kindPlatform, "0.1.0", "0.1.1"
		pc.steps = []string{"backup", "images", "operator", "version", "wait", restoreStepDone}
		w.WriteHeader(http.StatusAccepted)
	})
	mux.HandleFunc("POST /appliance/api/v1/updates/system", func(w http.ResponseWriter, r *http.Request) {
		pc.mu.Lock()
		defer pc.mu.Unlock()
		_ = json.NewDecoder(r.Body).Decode(&pc.started)
		pc.kind, pc.from, pc.to = kindSystem, "0.0.0-test", "0.1.0"
		pc.steps = []string{"backup", "images", "manager", "talos", "health", "kubernetes", "addons", restoreStepDone}
		w.WriteHeader(http.StatusAccepted)
	})
	mux.HandleFunc("POST /appliance/api/v1/updates/rollback", func(w http.ResponseWriter, r *http.Request) {
		fields := multipartFields(t, r)
		pc.mu.Lock()
		defer pc.mu.Unlock()
		pc.rolledBack = fields
		pc.kind, pc.from, pc.to = kindRollback, "0.1.1", "0.1.0"
		pc.steps = []string{"stop", "uninstall", restoreStepPause}
		w.WriteHeader(http.StatusAccepted)
	})
	mux.HandleFunc("POST /appliance/api/v1/restore/resume", func(w http.ResponseWriter, r *http.Request) {
		fields := multipartFields(t, r)
		pc.mu.Lock()
		defer pc.mu.Unlock()
		pc.resumed = fields
		pc.steps = []string{"reinstall", "database", "start", restoreStepDone}
		w.WriteHeader(http.StatusAccepted)
	})
	mux.HandleFunc("GET "+clusterPath, func(w http.ResponseWriter, _ *http.Request) {
		reply(w, map[string]any{"nodes": pc.clusterNodes})
	})
	mux.HandleFunc("GET /appliance/api/v1/status", func(w http.ResponseWriter, _ *http.Request) {
		pc.mu.Lock()
		defer pc.mu.Unlock()
		versions := map[string]string{"ilm": pc.ilm}
		for k, v := range pc.versions {
			versions[k] = v
		}
		reply(w, map[string]any{"versions": versions})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

// updateSecrets writes a kit and its passphrase and returns the options of an update and a rollback, the kit and
// the secrets drive must not print.
func updateSecrets(t *testing.T) (options, []byte, []string) {
	t.Helper()
	key, err := recovery.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	kit, err := recovery.Build(recovery.Kit{
		BackupKey: key, Kubeconfig: []byte("token: " + testKubeSecret), Talosconfig: []byte("key: " + testTalosSecret),
	}, testPassphrase)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	path, _ := writeTestBundle(t)
	o := options{
		bundleFile: path, kitFile: filepath.Join(dir, "kit.tar.age"), passphraseFile: filepath.Join(dir, "kit.pass"),
		password: "console-password-0d2e", ilmVersion: "2.19.0",
	}
	for file, content := range map[string][]byte{o.kitFile: kit, o.passphraseFile: []byte(testPassphrase + "\n")} {
		if err := os.WriteFile(file, content, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return o, kit, []string{testPassphrase, testKubeSecret, testTalosSecret, key.String(), backupKeyPrefix, o.password}
}

func TestDriveUpdateNeverPrintsSecrets(t *testing.T) {
	fastPolls(t)
	o, kit, secrets := updateSecrets(t)
	pc := &platformConsole{offer: map[string]any{"available": true}}
	c := newClient(pc.serve(t).URL, nil, "")
	var err error
	out := captureStdout(t, func() {
		if err = c.update(context.Background(), o); err == nil {
			err = c.rollBack(context.Background(), o, kit, testPassphrase)
		}
	})
	if err != nil {
		t.Fatalf("update and rollback = %v\n%s", err, out)
	}
	for _, secret := range secrets {
		if strings.Contains(out, secret) {
			t.Errorf("drive printed a secret:\n%s", out)
		}
	}
	for _, want := range []string{
		"platform bundle 0.1.1-arm64 with ILM 2.20.0", "platform from 0.1.0 to 0.1.1 at step backup", "runs ILM 2.20.0",
		"rollback from 0.1.1 to 0.1.0 at step uninstall", "waitingForKit", "at step database", "runs ILM 2.19.0",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("drive printed no %q:\n%s", want, out)
		}
	}
	if pc.started["version"] != "0.1.1" || pc.started["confirm"] != true {
		t.Errorf("update started with %v, want the loaded bundle confirmed", pc.started)
	}
	if pc.rolledBack["kit"] != string(kit) || pc.rolledBack[partPassphrase] != testPassphrase || pc.rolledBack["confirm"] != "true" {
		t.Errorf("rolled back with parts %v, want the kit, its passphrase and the confirmation", keys(pc.rolledBack))
	}
	if pc.resumed["kit"] != string(kit) || pc.resumed[partPassphrase] != testPassphrase {
		t.Error("the rollback that waited for its kit was not resumed with the kit and its passphrase")
	}
}

func TestDriveSystemUpdateNeverPrintsSecrets(t *testing.T) {
	fastPolls(t)
	o, _, secrets := updateSecrets(t)
	o.kind, o.talosVersion, o.kubernetesVersion = kindSystem, systemVersions["talos"], systemVersions["kubernetes"]
	pc := &platformConsole{}
	c := newClient(pc.serve(t).URL, nil, "")
	var err error
	out := captureStdout(t, func() { err = c.update(context.Background(), o) })
	if err != nil {
		t.Fatalf("system update = %v\n%s", err, out)
	}
	for _, secret := range secrets {
		if strings.Contains(out, secret) {
			t.Errorf("drive printed a secret:\n%s", out)
		}
	}
	for _, want := range []string{
		"load loaded system 0.1.0", "system from 0.0.0-test to 0.1.0 at step manager", "at step talos",
		"runs appliance 0.1.0, Talos v1.14.5, Kubernetes v1.37.1",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("drive printed no %q:\n%s", want, out)
		}
	}
	if pc.uploadKind != kindSystem {
		t.Errorf("uploaded as a %q bundle, want system", pc.uploadKind)
	}
	if pc.started["version"] != "0.1.0" || pc.started["confirm"] != true {
		t.Errorf("system update started with %v, want the loaded bundle confirmed", pc.started)
	}
}

// rollingConsole is a console whose system update rolls over the nodes ilm and ilm2 of a cluster that lists the nodes
// with the Talos versions talos.
func rollingConsole(talos map[string]string) *platformConsole {
	node := func(name, step string, done bool) map[string]any {
		return map[string]any{"name": name, "step": step, "done": done}
	}
	pc := &platformConsole{rolling: [][]map[string]any{
		{node("ilm2", "", false), node("ilm", "", false)},
		{node("ilm2", "drain", false), node("ilm", "", false)},
		{node("ilm2", "undrain", true), node("ilm", "reboot", false)},
		{node("ilm2", "undrain", true), node("ilm", "undrain", true)},
	}}
	for _, name := range []string{"ilm", "ilm2"} {
		pc.clusterNodes = append(pc.clusterNodes, map[string]any{
			"hostName": name, "talos": talos[name], "kubernetes": systemVersions["kubernetes"],
		})
	}
	return pc
}

func TestDriveRollingSystemUpdate(t *testing.T) {
	fastPolls(t)
	o, _, _ := updateSecrets(t)
	o.kind, o.talosVersion, o.kubernetesVersion = kindSystem, systemVersions["talos"], systemVersions["kubernetes"]
	pc := rollingConsole(map[string]string{"ilm": systemVersions["talos"], "ilm2": systemVersions["talos"]})
	c := newClient(pc.serve(t).URL, nil, "")
	var err error
	out := captureStdout(t, func() { err = c.update(context.Background(), o) })
	if err != nil {
		t.Fatalf("rolling system update = %v\n%s", err, out)
	}
	for _, want := range []string{
		"system update started at ", "node ilm2 at step drain at ", "node ilm2 at step done at ", "node ilm at step reboot at ", "node ilm at step done at ",
		"versions on every node", "ilm runs Talos v1.14.5, Kubernetes v1.37.1", "ilm2 runs Talos v1.14.5, Kubernetes v1.37.1",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("drive printed no %q:\n%s", want, out)
		}
	}
	if strings.Count(out, "node ilm2 at step done") != 1 {
		t.Errorf("drive printed a node's unchanged step again:\n%s", out)
	}
}

func TestDriveRollingSystemUpdateFails(t *testing.T) {
	fastPolls(t)
	old := map[string]string{"ilm": systemVersions["talos"], "ilm2": "v1.14.4"}
	notDone := rollingConsole(old)
	notDone.rolling = notDone.rolling[:3]
	for name, tc := range map[string]struct {
		pc   *platformConsole
		want string
	}{
		"a node not done":       {notDone, "node ilm is not, at step \"reboot\""},
		"a node on old Talos":   {rollingConsole(old), `node ilm2 runs Talos "v1.14.4"`},
		"a node not recorded":   {func() *platformConsole { pc := rollingConsole(old); pc.clusterNodes[1]["hostName"] = "ilm3"; return pc }(), "did not record node ilm3"},
		"a node fewer recorded": {func() *platformConsole { pc := rollingConsole(old); pc.clusterNodes = pc.clusterNodes[:1]; return pc }(), "has 1 nodes, the update recorded 2"},
	} {
		t.Run(name, func(t *testing.T) {
			o, _, _ := updateSecrets(t)
			o.kind, o.talosVersion, o.kubernetesVersion = kindSystem, systemVersions["talos"], systemVersions["kubernetes"]
			saved := versionsTimeout
			versionsTimeout = 50 * time.Millisecond
			t.Cleanup(func() { versionsTimeout = saved })
			c := newClient(tc.pc.serve(t).URL, nil, "")
			var err error
			out := captureStdout(t, func() { err = c.update(context.Background(), o) })
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want one naming %q\n%s", err, tc.want, out)
			}
		})
	}
}

func TestDriveSystemUpdateFails(t *testing.T) {
	fastPolls(t)
	for name, tc := range map[string]struct {
		pc    *platformConsole
		talos string
		want  string
	}{
		"a failed update":    {&platformConsole{failAt: "health"}, systemVersions["talos"], "stopped at step health: timeout"},
		"another Talos runs": {&platformConsole{}, "v1.14.6", "want 0.1.0, v1.14.6, v1.37.1"},
	} {
		t.Run(name, func(t *testing.T) {
			o, _, _ := updateSecrets(t)
			o.kind, o.talosVersion, o.kubernetesVersion = kindSystem, tc.talos, systemVersions["kubernetes"]
			saved := versionsTimeout
			versionsTimeout = 50 * time.Millisecond
			t.Cleanup(func() { versionsTimeout = saved })
			c := newClient(tc.pc.serve(t).URL, nil, "")
			var err error
			out := captureStdout(t, func() { err = c.update(context.Background(), o) })
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want one naming %q\n%s", err, tc.want, out)
			}
		})
	}
}

func TestDriveUpdateFails(t *testing.T) {
	fastPolls(t)
	for name, tc := range map[string]struct {
		pc       *platformConsole
		rollback bool
		want     string
	}{
		"a failed update":        {&platformConsole{failAt: "images"}, false, "stopped at step images: timeout"},
		"a rollback not offered": {&platformConsole{offer: map[string]any{"available": false, "reason": "operatorChanged"}}, true, "operatorChanged"},
		"no rollback in answer":  {&platformConsole{}, true, "no rollback"},
		"a failed rollback":      {&platformConsole{offer: map[string]any{"available": true}, failAt: "uninstall"}, true, "stopped at step uninstall"},
	} {
		t.Run(name, func(t *testing.T) {
			o, kit, secrets := updateSecrets(t)
			c := newClient(tc.pc.serve(t).URL, nil, "")
			var err error
			out := captureStdout(t, func() {
				if tc.rollback {
					err = c.rollBack(context.Background(), o, kit, testPassphrase)
				} else {
					err = c.update(context.Background(), o)
				}
			})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want one naming %q\n%s", err, tc.want, out)
			}
			for _, secret := range secrets {
				if strings.Contains(err.Error()+out, secret) {
					t.Errorf("drive showed a secret: %v\n%s", err, out)
				}
			}
		})
	}
}

// TestCoreClientSendsTheCertificateAsURLEncodedPEM sends the credential's certificate in the header ILM 2.19.0 Core
// decodes, on every request.
func TestCoreClientSendsTheCertificateAsURLEncodedPEM(t *testing.T) {
	cert, _, err := setup.SelfSigned([]string{testNodeIP})
	if err != nil {
		t.Fatal(err)
	}
	cert.Leaf, err = x509.ParseCertificate(cert.Certificate[0])
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = append(got, r.Header.Get(clientCertHeader))
		_, _ = w.Write([]byte(`[{"name":"` + markerGroup + `"}]`))
	}))
	t.Cleanup(srv.Close)
	out := captureStdout(t, func() { err = markerPresent(context.Background(), coreClient(cert), srv.URL) })
	if err != nil {
		t.Fatalf("markerPresent = %v\n%s", err, out)
	}
	if len(got) != 1 {
		t.Fatalf("%d requests, want 1", len(got))
	}
	decoded, err := url.QueryUnescape(got[0])
	if err != nil {
		t.Fatal(err)
	}
	block, _ := pem.Decode([]byte(decoded))
	if block == nil || string(block.Bytes) != string(cert.Leaf.Raw) || strings.ContainsAny(got[0], "\n +/") {
		t.Errorf("header %q is not the URL-encoded PEM of the certificate", got[0])
	}
}

func TestValidateRequiresTheUpdateFlags(t *testing.T) {
	signedIn := options{user: "u", password: "p", seedFile: "s", hostName: "h"}
	for cmd, complete := range map[string]func(*options){
		cmdUpdate:     func(o *options) { o.bundleFile = "b" },
		cmdRollback:   func(o *options) { o.kitFile, o.passphraseFile, o.ilmVersion = "k", "p", "2.19.0" },
		cmdCredential: func(o *options) { o.credential, o.credentialPasswordFile = "c", "p" },
	} {
		if err := signedIn.validate(cmd); err == nil {
			t.Errorf("%s without its flags passed validation", cmd)
		}
		o := signedIn
		complete(&o)
		if err := o.validate(cmd); err != nil {
			t.Errorf("%s with its flags = %v", cmd, err)
		}
	}
	marker := options{hostName: "h", credential: "c", credentialPasswordFile: "p", uiURL: "u", uiAddr: "a"}
	for _, o := range []options{
		{}, {present: true, check: true}, {direct: true, present: true}, {direct: true, check: true, kitFile: "k", passphraseFile: "p"},
	} {
		o.hostName, o.credential, o.credentialPasswordFile, o.uiURL, o.uiAddr = marker.hostName, marker.credential, marker.credentialPasswordFile, marker.uiURL, marker.uiAddr
		if err := o.validate("ilm-marker"); err == nil {
			t.Errorf("ilm-marker %+v passed validation", o)
		}
	}
	marker.present, marker.direct, marker.kitFile, marker.passphraseFile = true, true, "k", "p"
	if err := marker.validate("ilm-marker"); err != nil {
		t.Errorf("ilm-marker --present --direct with the kit = %v", err)
	}
}
