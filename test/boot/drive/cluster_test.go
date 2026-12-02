package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/OmniTrustILM/appliance-ng/internal/recovery"
)

const (
	testCodeVM2 = "CODE2VM2SECRETABCDEFGHJKLMNPQRST"
	testCodeVM3 = "CODE3VM3SECRETABCDEFGHJKLMNPQRST"
	testVirtual = "10.0.1.100"
	testConsole = "10.0.1.101"
	// testConsoleHolder announces the console address; it is a node the run adds.
	testConsoleHolder = "ilm2.appliance.internal"
	testHolder        = "ilm.appliance.internal"
)

// fakeClusterConsole answers the cluster API of a console whose cluster grows to three nodes: the address change and
// every join are done when first read.
type fakeClusterConsole struct {
	mu      sync.Mutex
	reached []map[string]string
	probed  []map[string]string
	added   []map[string]any
	address map[string]string
	failure string
}

func (f *fakeClusterConsole) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch r.Method + " " + r.URL.Path {
	case "PUT " + addressPath:
		_ = json.NewDecoder(r.Body).Decode(&f.address)
		w.WriteHeader(http.StatusAccepted)
	case "GET " + addressPath:
		_ = json.NewEncoder(w).Encode(map[string]any{
			"address": f.address, "holder": testHolder,
			"change": map[string]any{"address": f.address, "step": "done", "startedAt": "2026-12-01T10:00:00Z"},
		})
	case "POST " + fpPath:
		var body map[string]string
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.reached = append(f.reached, body)
		_ = json.NewEncoder(w).Encode(map[string]any{"fingerprint": testFingerprint(body["address"])})
	case "POST " + probePath:
		var body map[string]string
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.probed = append(f.probed, body)
		if body["fingerprint"] != testFingerprint(body["address"]) {
			w.WriteHeader(http.StatusConflict)
			_ = json.NewEncoder(w).Encode(map[string]string{"code": "fingerprint_changed", "message": "changed"})
			return
		}
		last := body["address"][strings.LastIndex(body["address"], ".")+1:]
		_ = json.NewEncoder(w).Encode(map[string]any{
			"fingerprint": body["fingerprint"],
			"info": map[string]any{
				"release": "0.1.0", "installed": last == "12", "cpus": 4, "memoryBytes": 12 << 30,
				"network": map[string]any{"address": body["address"] + "/24", "gateway": "10.0.1.1"},
			},
		})
	case "POST " + nodesPath:
		var body struct{ Nodes []map[string]any }
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.added = body.Nodes
		w.WriteHeader(http.StatusAccepted)
	case "GET " + clusterPath:
		_ = json.NewEncoder(w).Encode(f.state())
	default:
		http.NotFound(w, r)
	}
}

// testFingerprint is the fingerprint the node at address presents.
func testFingerprint(address string) string {
	return "SHA256:fp-" + address[strings.LastIndex(address, ".")+1:]
}

// state is the cluster: the first node and every node added, all joined.
func (f *fakeClusterConsole) state() map[string]any {
	node := func(host string) map[string]any {
		return map[string]any{
			"hostName": host, "role": "voting", "ready": true, "etcdHealthy": true, "talos": "v1.14.5",
			"kubernetes": "v1.37.1", "cpus": 4, "memoryBytes": 12 << 30, "tags": []string{}, "copyBehind": false,
			"configPending": false, "dataVolume": map[string]any{"sizeBytes": 40 << 30, "freeBytes": 30 << 30, "lowSpace": false},
		}
	}
	nodes := []map[string]any{node(testHolder)}
	var joining []map[string]any
	for _, n := range f.added {
		host := n["hostName"].(string)
		nodes = append(nodes, node(host))
		j := map[string]any{"hostName": host, "setupAddress": n["address"], "role": "voting", "step": "done"}
		if f.failure != "" {
			j["step"], j["failure"] = "etcd", f.failure
		}
		joining = append(joining, j)
	}
	st := map[string]any{
		"address": f.address, "holder": testHolder, "consoleHolder": testConsoleHolder, "leader": testHolder,
		"databasePrimary": testHolder,
		"nodes":           nodes, "health": map[string]any{"type": "ClusterHealthy", "status": "True"},
	}
	if joining != nil {
		st["join"] = map[string]any{"nodes": joining, "startedAt": "2026-12-01T10:05:00Z"}
	}
	return st
}

// fakeDatabase is a cluster whose RabbitMQ holds queues and whose PostgreSQL switches over at once.
type fakeDatabase struct {
	queues      []queue
	kubeconfigs []string
	switchedTo  string
}

func (f *fakeDatabase) listQueues(_ context.Context, kubeconfig []byte) ([]queue, error) {
	f.kubeconfigs = append(f.kubeconfigs, string(kubeconfig))
	return f.queues, nil
}

func (f *fakeDatabase) workloads(_ context.Context, kubeconfig []byte) ([]appsv1.Deployment, []appsv1.StatefulSet, error) {
	f.kubeconfigs = append(f.kubeconfigs, string(kubeconfig))
	return []appsv1.Deployment{rolledOutDeployment("core", 2)}, nil, nil
}

func (f *fakeDatabase) switchover(_ context.Context, kubeconfig []byte, host string) (string, error) {
	f.kubeconfigs = append(f.kubeconfigs, string(kubeconfig))
	f.switchedTo = host
	return "ilm-db-2", nil
}

func (f *fakeDatabase) primaryOn(_ context.Context, kubeconfig []byte, instance string) error {
	f.kubeconfigs = append(f.kubeconfigs, string(kubeconfig))
	if instance != "ilm-db-2" {
		return errors.New("unexpected instance")
	}
	return nil
}

// clusterOptions are the options of a cluster run against srv with two nodes to add, whose codes are in files.
func clusterOptions(t *testing.T) options {
	t.Helper()
	dir := t.TempDir()
	o := options{
		user: "admin", password: "console-password-0d2e", seedFile: filepath.Join(dir, "seed"),
		hostName: testHolder, virtual: testVirtual, console: testConsole, nodeCount: 3, out: filepath.Join(dir, "primary-host"),
		nodes: []string{"10.0.1.12", "10.0.1.13"}, joinHosts: []string{"ilm2.appliance.internal", "ilm3.appliance.internal"},
	}
	for i, code := range []string{testCodeVM2, testCodeVM3} {
		file := filepath.Join(dir, "code"+string(rune('2'+i)))
		if err := os.WriteFile(file, []byte(code+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		o.codeFiles = append(o.codeFiles, file)
	}
	return o
}

func TestDriveClusterNeverPrintsSecrets(t *testing.T) {
	fastPolls(t)
	console := &fakeClusterConsole{}
	srv := httptest.NewServer(console)
	t.Cleanup(srv.Close)
	o := clusterOptions(t)
	k := recovery.Kit{Kubeconfig: []byte("token: " + testKubeSecret), Talosconfig: []byte("key: " + testTalosSecret)}
	db := &fakeDatabase{queues: []queue{{VHost: "/", Name: "core.events", Type: "quorum", Members: 3}}}
	c := newClient(srv.URL, nil, "")
	var err error
	out := captureStdout(t, func() {
		err = errors.Join(c.setAddress(context.Background(), o), c.addNodes(context.Background(), o),
			c.waitCluster(context.Background(), o, &k, db), c.switchPrimary(context.Background(), o, k, db))
	})
	if err != nil {
		t.Fatalf("cluster = %v\n%s", err, out)
	}
	if console.address["virtual"] != testVirtual || console.address["console"] != testConsole {
		t.Errorf("address set to %v, want the virtual and the console address", console.address)
	}
	for _, secret := range []string{testCodeVM2, testCodeVM3, o.password, testKubeSecret, testTalosSecret} {
		if strings.Contains(out, secret) {
			t.Errorf("drive printed a secret:\n%s", out)
		}
	}
	for _, want := range []string{
		"cluster address 10.0.1.100 and console address 10.0.1.101 are set", "node 10.0.1.12 fingerprint SHA256:fp-12", "ilm3.appliance.internal voting done",
		"3 nodes ready", "quorum queue / core.events has 3 members", "primary ilm-db-2 on " + testConsoleHolder,
		"lose " + testConsoleHolder + ": console address yes, cluster address no, manager leader no, database primary yes",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("drive printed no %q:\n%s", want, out)
		}
	}
	if len(console.probed) != 2 || console.probed[0]["code"] != testCodeVM2 || console.probed[1]["code"] != testCodeVM3 {
		t.Errorf("probed %d nodes, want both with the codes of their files", len(console.probed))
	}
	if len(console.reached) != 2 || console.reached[0]["code"] != "" || console.probed[1]["fingerprint"] != "SHA256:fp-13" {
		t.Errorf("read the fingerprints of %v and probed %v, want the code only with the fingerprint read", console.reached, console.probed)
	}
	if len(console.added) != 2 || console.added[1]["fingerprint"] != "SHA256:fp-13" ||
		console.added[1]["staticAddress"] != "10.0.1.13/24" || console.added[1]["gateway"] != "10.0.1.1" ||
		console.added[0]["code"] != testCodeVM2 {
		t.Errorf("added %v, want both nodes in one call with their codes, fingerprints and DHCP addresses", console.added)
	}
	if db.switchedTo != testConsoleHolder {
		t.Errorf("switched over to %q, want the console address holder %s", db.switchedTo, testConsoleHolder)
	}
	want := testConsoleHolder + "\nconsole address yes, cluster address no, manager leader no, database primary yes\n"
	if got, _ := os.ReadFile(o.out); string(got) != want {
		t.Errorf("--out holds %q, want the host of the new primary and its roles", got)
	}
	for _, kc := range db.kubeconfigs {
		if !strings.Contains(kc, testKubeSecret) {
			t.Error("the database was reached without the kit's kubeconfig")
		}
	}
}

func TestDriveClusterAddFailsOnAFailedJoin(t *testing.T) {
	fastPolls(t)
	srv := httptest.NewServer(&fakeClusterConsole{failure: "joinTimedOut"})
	t.Cleanup(srv.Close)
	var err error
	out := captureStdout(t, func() { err = newClient(srv.URL, nil, "").addNodes(context.Background(), clusterOptions(t)) })
	if err == nil || !strings.Contains(err.Error(), "joinTimedOut") {
		t.Errorf("addNodes = %v, want the failure named\n%s", err, out)
	}
}

func TestQuorumMembership(t *testing.T) {
	for _, tc := range []struct {
		name   string
		queues []queue
		want   string
	}{
		{"three members each", []queue{{Name: "a", Type: "quorum", Members: 3}, {Name: "b", Type: "quorum", Members: 3}}, ""},
		{"a queue on two members", []queue{{Name: "a", Type: "quorum", Members: 3}, {Name: "b", Type: "quorum", Members: 2}}, "b has 2"},
		{"no quorum queue", []queue{{Name: "a", Type: "classic"}}, "a is classic"},
		{"a classic queue", []queue{{Name: "a", Type: "quorum", Members: 3}, {Name: "b", Type: "classic"}}, "b is classic"},
		{"no queue", nil, "no queue"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var err error
			_ = captureStdout(t, func() { err = quorumMembership(tc.queues, 3) })
			if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
				t.Errorf("quorumMembership = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestValidateRequiresTheClusterFlags(t *testing.T) {
	o := clusterOptions(t)
	signedIn := options{user: o.user, password: o.password, seedFile: o.seedFile, hostName: o.hostName}
	for _, tc := range []struct {
		name   string
		action string
		edit   func(*options)
		ok     bool
	}{
		{"address", "address", func(x *options) { x.virtual, x.console = testVirtual, testConsole }, true},
		{"address without --virtual", "address", func(x *options) { x.console = testConsole }, false},
		{"address without --console", "address", func(x *options) { x.virtual = testVirtual }, false},
		{"add", "add", func(x *options) { x.nodes, x.codeFiles, x.joinHosts = o.nodes, o.codeFiles, o.joinHosts }, true},
		{"add with a code file missing", "add", func(x *options) { x.nodes, x.codeFiles, x.joinHosts = o.nodes, o.codeFiles[:1], o.joinHosts }, false},
		{"wait", "wait", func(x *options) { x.nodeCount = 3 }, true},
		{"wait without --nodes", "wait", func(*options) {}, false},
		{"primary", "primary", func(x *options) { x.kitFile, x.passphraseFile = "kit", "pass" }, true},
		{"primary without the kit", "primary", func(*options) {}, false},
		{"unknown action", "grow", func(*options) {}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			x := signedIn
			x.action = tc.action
			tc.edit(&x)
			if err := x.validate(cmdCluster); (err == nil) != tc.ok {
				t.Errorf("validate = %v, want ok %v", err, tc.ok)
			}
		})
	}
}

func TestSwitchoverPatch(t *testing.T) {
	db := func(current, target string, ready int64) map[string]any {
		return map[string]any{
			"spec":   map[string]any{"instances": int64(3)},
			"status": map[string]any{"currentPrimary": current, "targetPrimary": target, "readyInstances": ready},
		}
	}
	now := time.Date(2026, 12, 1, 10, 0, 0, 123456000, time.UTC)
	patch, err := switchoverPatch(db("ilm-db-1", "ilm-db-1", 3), "ilm-db-2", now)
	if err != nil {
		t.Fatal(err)
	}
	var got struct{ Status map[string]string }
	if err := json.Unmarshal(patch, &got); err != nil {
		t.Fatal(err)
	}
	if got.Status["targetPrimary"] != "ilm-db-2" || got.Status["targetPrimaryTimestamp"] != "2026-12-01T10:00:00.123456Z" ||
		got.Status["phase"] != "Switchover in progress" {
		t.Errorf("patch %s, want the target, the plugin's RFC 3339 microsecond timestamp and the switchover phase", patch)
	}
	if patch, err := switchoverPatch(db("ilm-db-2", "ilm-db-2", 3), "ilm-db-2", now); patch != nil || err != nil {
		t.Errorf("switchoverPatch = %s, %v for the primary itself, want nothing to do", patch, err)
	}
	if _, err := switchoverPatch(db("ilm-db-1", "ilm-db-1", 2), "ilm-db-2", now); err == nil {
		t.Error("switchoverPatch accepted a cluster with an instance not ready")
	}
}

// rolledOutDeployment is a Deployment of replicas that runs its latest template on every replica.
func rolledOutDeployment(name string, replicas int32) appsv1.Deployment {
	return appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: name, Generation: 2},
		Spec:       appsv1.DeploymentSpec{Replicas: &replicas},
		Status: appsv1.DeploymentStatus{ObservedGeneration: 2, Replicas: replicas, UpdatedReplicas: replicas,
			ReadyReplicas: replicas, AvailableReplicas: replicas},
	}
}

// TestWorkloadsRolledOut: the sized platform is settled only once every ILM Deployment and StatefulSet runs its
// latest template on all its replicas; a rollout still running would fail the probe's baseline.
func TestWorkloadsRolledOut(t *testing.T) {
	rolling := rolledOutDeployment("core", 2)
	rolling.Status.Replicas, rolling.Status.UpdatedReplicas = 3, 1
	stale := rolledOutDeployment("auth", 2)
	stale.Status.ObservedGeneration = 1
	three := int32(3)
	sts := appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{Name: "ilm-messaging-server", Generation: 1},
		Spec:       appsv1.StatefulSetSpec{Replicas: &three},
		Status: appsv1.StatefulSetStatus{ObservedGeneration: 1, Replicas: 3, UpdatedReplicas: 3, ReadyReplicas: 2,
			AvailableReplicas: 2, CurrentRevision: "a", UpdateRevision: "a"},
	}
	for _, tc := range []struct {
		name string
		deps []appsv1.Deployment
		sts  []appsv1.StatefulSet
		want string
	}{
		{"rolled out", []appsv1.Deployment{rolledOutDeployment("core", 2)}, nil, ""},
		{"a rollout runs", []appsv1.Deployment{rolling}, nil, "core"},
		{"a generation not observed", []appsv1.Deployment{stale}, nil, "auth"},
		{"a StatefulSet member not ready", nil, []appsv1.StatefulSet{sts}, "ilm-messaging-server"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := workloadsRolledOut(tc.deps, tc.sts)
			if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
				t.Errorf("workloadsRolledOut = %v, want %q", err, tc.want)
			}
		})
	}
}
