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

	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/OmniTrustILM/appliance-ng/internal/recovery"
	"github.com/OmniTrustILM/appliance-ng/internal/secureboot"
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
	case "GET /appliance/api/v1/status":
		_ = json.NewEncoder(w).Encode(map[string]any{"versions": map[string]string{"ilm": "2.21.0"}})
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
			"encryption": "tpm",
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
		ilm    string
		want   string
	}{
		{"three members each", []queue{{Name: "a", Type: "quorum", Members: 3}, {Name: "b", Type: "quorum", Members: 3}}, "2.21.0", ""},
		{"a queue on two members", []queue{{Name: "a", Type: "quorum", Members: 3}, {Name: "b", Type: "quorum", Members: 2}}, "2.21.0", "b has 2"},
		{"only classic queues of an older ILM", []queue{{Name: "a", Type: "classic"}}, "2.20.0", ""},
		{"only classic queues of an ILM that declares quorum queues", []queue{{Name: "a", Type: "classic"}}, "2.21.0", "no quorum queue"},
		{"a classic queue beside", []queue{{Name: "a", Type: "quorum", Members: 3}, {Name: "b", Type: "classic"}}, "2.21.0", ""},
		{"no queue", nil, "2.21.0", "no queue"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var err error
			out := captureStdout(t, func() { err = quorumMembership(tc.queues, 3, tc.ilm) })
			if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
				t.Errorf("quorumMembership = %v, want %q", err, tc.want)
			}
			for _, q := range tc.queues {
				if q.Type == "classic" && err == nil && !strings.Contains(out, q.Name+" is classic, not a quorum queue") {
					t.Errorf("drive printed no line for the classic queue %s:\n%s", q.Name, out)
				}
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
		{"replace", "replace", func(x *options) { x.name = testHolder }, true},
		{"remove without --name", "remove", func(*options) {}, false},
		{"reboot", "reboot", func(x *options) { x.name = testHolder }, true},
		{"reboot without --name", "reboot", func(*options) {}, false},
		{"proxy", "proxy", func(x *options) {
			x.name, x.vias, x.kitFile, x.passphraseFile = testHolder, []string{"a"}, "kit", "pass"
		}, true},
		{"proxy without --via", "proxy", func(x *options) { x.name, x.kitFile, x.passphraseFile = testHolder, "kit", "pass" }, false},
		{"proxy without the kit", "proxy", func(x *options) { x.name, x.vias = testHolder, []string{"a"} }, false},
		{"encryption", "encryption", func(x *options) { x.name, x.encryption = testHolder, "node-key" }, true},
		{"encryption without --name", "encryption", func(x *options) { x.encryption = "tpm" }, false},
		{"encryption of another kind", "encryption", func(x *options) { x.name, x.encryption = testHolder, "luks" }, false},
		{"secureboot", "secureboot", func(*options) {}, true},
		{"secureboot of a node", "secureboot", func(x *options) { x.name = testHolder }, true},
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

// TestWaitEncryption: the wait ends once the node reports the protection asked for, and fails for another one or a
// node the cluster does not have.
func TestWaitEncryption(t *testing.T) {
	fastPolls(t)
	srv := httptest.NewServer(&fakeClusterConsole{})
	t.Cleanup(srv.Close)
	c := newClient(srv.URL, nil, "")
	var err error
	out := captureStdout(t, func() { err = c.waitEncryption(context.Background(), options{name: testHolder, encryption: "tpm"}) })
	if err != nil || !strings.Contains(out, testHolder+" encryption tpm") {
		t.Fatalf("waitEncryption = %v\n%s", err, out)
	}
	if err := nodeEncryption(clusterState{Nodes: []clusterNode{{HostName: testHolder, Encryption: "tpm"}}}, testHolder,
		"node-key"); err == nil || !strings.Contains(err.Error(), `"node-key"`) {
		t.Errorf("nodeEncryption of a TPM node for node-key = %v", err)
	}
	if err := nodeEncryption(clusterState{}, testHolder, "tpm"); err == nil || !strings.Contains(err.Error(), "no node") {
		t.Errorf("nodeEncryption of a missing node = %v", err)
	}
}

// secureBootConsole answers the cluster status with the Secure Boot states in turn, the last one for good.
func secureBootConsole(t *testing.T, states ...string) (*httptest.Server, *int) {
	t.Helper()
	polls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		state := states[min(polls, len(states)-1)]
		polls++
		_ = json.NewEncoder(w).Encode(map[string]any{"nodes": []map[string]any{
			{"hostName": testHolder, "secureBoot": state}, {"hostName": "other", "secureBoot": secureboot.Enabled},
		}})
	}))
	t.Cleanup(srv.Close)
	return srv, &polls
}

// TestWaitSecureBoot: the wait ends once the nodes report Secure Boot enabled, reads an unknown state again and fails
// at once on a disabled one.
func TestWaitSecureBoot(t *testing.T) {
	fastPolls(t)
	for _, tc := range []struct {
		name   string
		states []string
		node   string
		polls  int
		want   string
	}{
		{"enabled", []string{"enabled"}, testHolder, 1, ""},
		{"every node", []string{"enabled"}, "", 1, ""},
		{"unknown then enabled", []string{"", "unknown", "enabled"}, testHolder, 3, ""},
		{"disabled", []string{"disabled", "enabled"}, testHolder, 1, "disabled"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, polls := secureBootConsole(t, tc.states...)
			c := newClient(srv.URL, nil, "")
			var err error
			captureStdout(t, func() { err = c.waitSecureBoot(context.Background(), options{name: tc.node}) })
			switch {
			case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)):
				t.Errorf("waitSecureBoot = %v, want an error naming %q", err, tc.want)
			case tc.want == "" && err != nil:
				t.Errorf("waitSecureBoot = %v", err)
			}
			if *polls != tc.polls {
				t.Errorf("polled %d times, want %d", *polls, tc.polls)
			}
		})
	}
	t.Run("unknown before disabled", func(t *testing.T) {
		polls := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			polls++
			_ = json.NewEncoder(w).Encode(map[string]any{"nodes": []map[string]any{
				{"hostName": testHolder, "secureBoot": "unknown"}, {"hostName": "other", "secureBoot": secureboot.Disabled},
			}})
		}))
		t.Cleanup(srv.Close)
		c := newClient(srv.URL, nil, "")
		var err error
		captureStdout(t, func() { err = c.waitSecureBoot(context.Background(), options{}) })
		if err == nil || !strings.Contains(err.Error(), "other: secure boot is disabled") || polls != 1 {
			t.Errorf("waitSecureBoot = %v after %d polls, want the disabled node at the first poll", err, polls)
		}
	})
	if err := nodesSecureBoot(clusterState{}, ""); err == nil {
		t.Error("nodesSecureBoot of a cluster without nodes succeeded")
	}
	if err := nodesSecureBoot(clusterState{Nodes: []clusterNode{{HostName: testHolder}}}, "absent"); err == nil ||
		!strings.Contains(err.Error(), "no node") {
		t.Errorf("nodesSecureBoot of a missing node = %v", err)
	}
}

// TestWaitWritesTheLeader: with --out, the wait for the cluster writes the host name of the leader's node, which the
// boot test reboots around and removes last.
func TestWaitWritesTheLeader(t *testing.T) {
	fastPolls(t)
	srv := httptest.NewServer(&fakeClusterConsole{})
	t.Cleanup(srv.Close)
	o := options{nodeCount: 1, out: filepath.Join(t.TempDir(), "leader")}
	var err error
	out := captureStdout(t, func() { err = newClient(srv.URL, nil, "").waitCluster(context.Background(), o, nil, nil) })
	if err != nil {
		t.Fatalf("waitCluster = %v\n%s", err, out)
	}
	if got, _ := os.ReadFile(o.out); string(got) != testHolder+"\n" {
		t.Errorf("--out holds %q, want the leader's host name", got)
	}
}

// TestQueueMembers: every quorum queue has a member on each of three voting nodes; below three the broker has one.
func TestQueueMembers(t *testing.T) {
	voting, worker := clusterNode{Role: "voting"}, clusterNode{Role: "worker"}
	for _, tc := range []struct {
		name  string
		nodes []clusterNode
		want  int
	}{
		{"three voting nodes", []clusterNode{voting, voting, voting}, 3},
		{"three voting nodes and a worker", []clusterNode{voting, voting, voting, worker}, 3},
		{"two voting nodes and a worker", []clusterNode{voting, voting, worker}, 1},
	} {
		if got := queueMembers(clusterState{Nodes: tc.nodes}); got != tc.want {
			t.Errorf("%s: %d members, want %d", tc.name, got, tc.want)
		}
	}
}

// TestClusterSettled: a cluster of two voting nodes is settled once its only problem is that it has two voting nodes;
// any other problem keeps it unsettled.
func TestClusterSettled(t *testing.T) {
	node := func(host string) clusterNode {
		return clusterNode{HostName: host, Role: "voting", Ready: true, EtcdHealthy: true, Talos: "v1.14.5",
			Kubernetes: "v1.37.1", CPUs: 4, MemoryBytes: 12 << 30, DataVolume: &struct{ SizeBytes, FreeBytes int64 }{}}
	}
	two := []clusterNode{node(testHolder), node(testConsoleHolder)}
	for _, tc := range []struct {
		name   string
		health condition
		want   string
	}{
		{"healthy", condition{Status: conditionTrue}, ""},
		{"two voting nodes", condition{Status: "False", Reason: "twoVotingNodes"}, ""},
		{"a node down", condition{Status: "False", Reason: "nodeDown"}, "not healthy"},
	} {
		err := clusterSettled(clusterState{Nodes: two, Health: &tc.health}, 2)
		if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
			t.Errorf("%s: clusterSettled = %v, want %q", tc.name, err, tc.want)
		}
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

// fakeActionConsole answers a node action: refused with refusal for the first refusals posts, then started, and read
// back at each step of steps in turn, the last one with failure.
type fakeActionConsole struct {
	mu       sync.Mutex
	refusal  string
	refusals int
	posted   []string
	steps    []string
	failure  string
	reads    int
}

func (f *fakeActionConsole) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, nodesPath+"/"):
		var body map[string]bool
		_ = json.NewDecoder(r.Body).Decode(&body)
		if !body["confirm"] {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		f.posted = append(f.posted, r.URL.Path)
		if len(f.posted) <= f.refusals {
			w.WriteHeader(http.StatusConflict)
			_ = json.NewEncoder(w).Encode(map[string]string{"code": f.refusal, "message": "refused"})
			return
		}
		w.WriteHeader(http.StatusAccepted)
	case r.Method == http.MethodGet && r.URL.Path == clusterPath:
		st := map[string]any{"nodes": []any{}}
		if len(f.posted) > f.refusals {
			i := min(f.reads, len(f.steps)-1)
			f.reads++
			action := map[string]any{"action": "replace", "node": testConsoleHolder, "step": f.steps[i], "startedAt": "2026-12-03T10:00:00Z"}
			if i == len(f.steps)-1 && f.failure != "" {
				action["failure"] = f.failure
			}
			st["action"] = action
		}
		_ = json.NewEncoder(w).Encode(st)
	default:
		http.NotFound(w, r)
	}
}

// TestDriveNodeAction: a replacement is retried while the node still counts as up, then waited for step by step; a
// failure or another refusal fails it.
func TestDriveNodeAction(t *testing.T) {
	fastPolls(t)
	o := options{action: actionReplace, name: testConsoleHolder}
	for _, tc := range []struct {
		name    string
		console *fakeActionConsole
		want    string
	}{
		{"done", &fakeActionConsole{refusal: "node_up", refusals: 2, steps: []string{"etcd", "copies", "done"}}, ""},
		{"failed", &fakeActionConsole{steps: []string{"etcd", "copies"}, failure: "copiesFailed"}, "failed at copies: copiesFailed"},
		{"refused", &fakeActionConsole{refusal: "majority_at_risk", refusals: 1}, "majority_at_risk"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(tc.console)
			t.Cleanup(srv.Close)
			var err error
			out := captureStdout(t, func() { err = newClient(srv.URL, nil, "").nodeAction(context.Background(), o) })
			if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
				t.Fatalf("nodeAction = %v, want %q\n%s", err, tc.want, out)
			}
			if tc.console.posted[0] != nodesPath+"/"+testConsoleHolder+"/replace" {
				t.Errorf("posted to %v, want the replace of %s", tc.console.posted, testConsoleHolder)
			}
			if tc.want == "" && (len(tc.console.posted) != 3 || !strings.Contains(out, "replace "+testConsoleHolder+" step copies") ||
				!strings.Contains(out, "replace of "+testConsoleHolder+" done")) {
				t.Errorf("posted %d times, want 3; printed:\n%s", len(tc.console.posted), out)
			}
		})
	}
}

// TestProxyPod: the web server pod runs on the given node from the image the release pins, serves its page on the
// probed port, meets the restricted Pod Security profile and mounts no service account token.
func TestProxyPod(t *testing.T) {
	p, err := proxyPod("ilm2")
	if err != nil {
		t.Fatal(err)
	}
	c := p.Spec.Containers[0]
	switch {
	case !strings.HasPrefix(c.Image, "docker.io/library/busybox") || !strings.Contains(c.Image, "@sha256:"):
		t.Errorf("image %q, want busybox pinned by digest", c.Image)
	case p.Spec.AutomountServiceAccountToken == nil || *p.Spec.AutomountServiceAccountToken:
		t.Error("the pod mounts a service account token")
	case p.Spec.NodeName != "ilm2" || p.Namespace != proxyNamespace:
		t.Errorf("pod on %q in %q, want ilm2 in %s", p.Spec.NodeName, p.Namespace, proxyNamespace)
	case c.ReadinessProbe.TCPSocket.Port.IntValue() != proxyPort || !strings.Contains(c.Command[2], "-p 8080"):
		t.Errorf("the pod serves %q, probed at %v; want port %d", c.Command[2], c.ReadinessProbe.TCPSocket.Port, proxyPort)
	case !*p.Spec.SecurityContext.RunAsNonRoot || *c.SecurityContext.AllowPrivilegeEscalation ||
		c.SecurityContext.Capabilities.Drop[0] != "ALL" || p.Spec.SecurityContext.SeccompProfile == nil:
		t.Error("the pod does not meet the restricted profile")
	}
}

// TestRestConfigServerName: the API server's certificate is verified for the kubeconfig's server, or for
// --kube-server-name when the API server of another node is reached, and always at the forwarded address.
func TestRestConfigServerName(t *testing.T) {
	kubeconfig := []byte(`apiVersion: v1
kind: Config
clusters: [{name: c, cluster: {server: "https://10.0.1.11:6443"}}]
contexts: [{name: c, context: {cluster: c, user: u}}]
current-context: c
users: [{name: u, user: {}}]
`)
	for _, tc := range []struct{ serverName, want string }{{"", "10.0.1.11"}, {testVirtual, testVirtual}} {
		o := options{kubeAddr: "127.0.0.1:16443", kubeServerName: tc.serverName}
		cfg, err := o.forwardedTo("127.0.0.1:16473").restConfig(kubeconfig)
		if err != nil {
			t.Fatal(err)
		}
		if cfg.ServerName != tc.want || cfg.Host != "https://127.0.0.1:16473" {
			t.Errorf("server name %q at %s, want %q at the forwarded address", cfg.ServerName, cfg.Host, tc.want)
		}
	}
}
