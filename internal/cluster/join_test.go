package cluster

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	goruntime "runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	otilm "github.com/OmniTrustILM/operator/api/v1alpha1"
	configdoc "github.com/siderolabs/talos/pkg/machinery/config/config"
	"github.com/siderolabs/talos/pkg/machinery/config/configloader"
	"github.com/siderolabs/talos/pkg/machinery/config/generate/secrets"
	"github.com/siderolabs/talos/pkg/machinery/config/types/cri"
	"github.com/siderolabs/talos/pkg/machinery/config/types/k8s"
	"github.com/siderolabs/talos/pkg/machinery/config/types/meta"
	"github.com/siderolabs/talos/pkg/machinery/config/types/network"
	"github.com/siderolabs/talos/pkg/machinery/config/types/runtime"
	"github.com/siderolabs/talos/pkg/machinery/config/types/security"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/OmniTrustILM/appliance-ng/api/v1alpha1"
	"github.com/OmniTrustILM/appliance-ng/internal/api/setupapi"
	"github.com/OmniTrustILM/appliance-ng/internal/audit"
	"github.com/OmniTrustILM/appliance-ng/internal/auth"
	"github.com/OmniTrustILM/appliance-ng/internal/certs"
	"github.com/OmniTrustILM/appliance-ng/internal/diskkey"
	"github.com/OmniTrustILM/appliance-ng/internal/machineconfig"
	"github.com/OmniTrustILM/appliance-ng/internal/nodeconfig"
	"github.com/OmniTrustILM/appliance-ng/internal/platform"
	"github.com/OmniTrustILM/appliance-ng/internal/setup"
	"github.com/OmniTrustILM/appliance-ng/internal/talos"
)

const (
	clusterRelease = "0.2.0"
	installerImage = "localhost:5005/installer:0.2.0-arm64"
	gb             = 1000 * 1000 * 1000
)

// joinCA is a PEM CA standing in for the built-in CA zot's certificates are issued by.
var joinCA = func() []byte {
	cert, _, err := setup.SelfSigned([]string{"ca"})
	if err != nil {
		panic(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Certificate[0]})
}()

// behaviour is how a simulated node joins once it got its configuration.
type behaviour struct {
	// neverRegisters keeps the node from installing; neverPromoted keeps its etcd member a learner; stalled keeps its
	// promoted member unhealthy.
	neverRegisters, neverPromoted, stalled bool
	// promote, when set, holds the promotion until it is closed.
	promote chan struct{}
	// networking, when set, keeps the node's Cilium agent unready until it is closed.
	networking chan struct{}
}

// joinNode is a fresh appliance waiting in wizard part 1: its first-boot service on a TLS server whose certificate
// the test may replace.
type joinNode struct {
	t       *testing.T
	addr    string
	display string
	fp      string
	cert    atomic.Pointer[tls.Certificate]
	info    setup.NodeInfo
	srv     *httptest.Server
	applied chan machineconfig.Input
	do      behaviour
	// skew moves the node's clock ahead, to let its setup session expire.
	skew atomic.Int64
}

func newJoinNode(t *testing.T, release string, installed bool, wrap func(http.Handler) http.Handler) *joinNode {
	t.Helper()
	code, display := setup.NewCode(rand.Reader)
	cert, fp, err := setup.SelfSigned([]string{"127.0.0.1"})
	if err != nil {
		t.Fatal(err)
	}
	n := &joinNode{t: t, display: display, fp: fp, applied: make(chan machineconfig.Input, 1)}
	n.cert.Store(&cert)
	n.info = setup.NodeInfo{
		Release:  release,
		Arch:     goruntime.GOARCH,
		Hardware: talos.Hardware{CPUs: 4, MemoryBytes: 8 << 30, Installed: installed},
		Disks: []talos.Disk{
			{ID: "sys", DevPath: "/dev/vda", SizeBytes: 50 * gb, System: true},
			{ID: "ilm-data", DevPath: "/dev/vdb", SizeBytes: 100 * gb, Empty: true, Probed: true},
		},
		Network: talos.Network{
			Link: "enp0s17", Address: netip.MustParsePrefix("10.0.1.50/24"), Gateway: netip.MustParseAddr("10.0.1.1"),
			DNS: []netip.Addr{netip.MustParseAddr("10.0.1.3")},
		},
	}
	server := setup.NewServer(code, setup.ServerDeps{
		Cert: cert, Console: fstest.MapFS{}, Log: slog.New(slog.DiscardHandler),
		Network: func(context.Context) (talos.Network, error) { return n.info.Network, nil },
		Info:    func(context.Context) (setup.NodeInfo, error) { return n.info, nil },
		Apply:   func(in machineconfig.Input) { n.applied <- in },
		Now:     func() time.Time { return time.Now().Add(time.Duration(n.skew.Load())) },
	})
	handler := server.Handler
	if wrap != nil {
		handler = wrap(handler)
	}
	// The listener serves the certificate the test holds, which httptest's own TLS would not let it replace.
	n.srv = httptest.NewUnstartedServer(handler)
	n.srv.Listener = tls.NewListener(n.srv.Listener, &tls.Config{
		GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) { return n.cert.Load(), nil },
	})
	n.srv.Start()
	t.Cleanup(n.srv.Close)
	n.addr = n.srv.Listener.Addr().String()
	return n
}

// replaceCertificate makes the node present another certificate from its next connection on.
func (n *joinNode) replaceCertificate() {
	cert, _, err := setup.SelfSigned([]string{"127.0.0.1"})
	if err != nil {
		n.t.Fatal(err)
	}
	n.cert.Store(&cert)
	n.srv.CloseClientConnections()
}

// fakeJoinCluster is the Talos API of the cluster: the first node's configuration and the etcd members.
type fakeJoinCluster struct {
	talos.Cluster
	local   *localNode
	bundle  *secrets.Bundle
	mu      sync.Mutex
	members []talos.EtcdMember
	removed []uint64
	resets  []string
	nextID  uint64
}

type localNode struct{ *fakeNode }

func (*localNode) Versions(context.Context) (string, string, error) { return "v1.14.5", "1.37.1", nil }

func (c *fakeJoinCluster) Local() talos.Node { return c.local }

func (c *fakeJoinCluster) EtcdMembers(context.Context) ([]talos.EtcdMember, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.members), nil
}

func (c *fakeJoinCluster) RemoveEtcdMember(_ context.Context, id uint64) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.removed = append(c.removed, id)
	c.members = slices.DeleteFunc(c.members, func(m talos.EtcdMember) bool { return m.ID == id })
	return nil
}

func (c *fakeJoinCluster) Reset(_ context.Context, node string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.resets = append(c.resets, node)
	return nil
}

func (c *fakeJoinCluster) SecretsBundle(context.Context) (*secrets.Bundle, error) {
	return c.bundle, nil
}

// setMember adds or changes the member of host.
func (c *fakeJoinCluster) setMember(host string, learner, healthy bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for i := range c.members {
		if c.members[i].HostName == host {
			c.members[i].Learner, c.members[i].Healthy = learner, healthy
			return
		}
	}
	c.nextID++
	c.members = append(c.members, talos.EtcdMember{ID: c.nextID, HostName: host, Learner: learner, Healthy: healthy})
}

func (c *fakeJoinCluster) snapshot() (removed []uint64, resets []string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.removed), slices.Clone(c.resets)
}

// firstNodeDocuments returns the running documents of a first node at nodeIP behind the virtual address, and the
// cluster's secrets bundle.
func firstNodeDocuments(t *testing.T) ([]configdoc.Document, *secrets.Bundle) {
	t.Helper()
	passphrase, err := diskkey.New()
	if err != nil {
		t.Fatal(err)
	}
	out, err := machineconfig.Generate(machineconfig.Input{ClusterName: "ilm", NodeIP: nodeIP, InstallerImage: installerImage, Passphrase: passphrase})
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := configloader.NewFromBytes(out)
	if err != nil {
		t.Fatal(err)
	}
	bundle, err := secrets.NewBundleFromConfig(secrets.NewFixedClock(time.Now()), cfg)
	if err != nil {
		t.Fatal(err)
	}
	docs := nodeconfig.RegistryMirrors(joinCA, []string{"ghcr.io"}, nil)
	for _, doc := range cfg.Documents() {
		switch d := doc.(type) {
		case *k8s.KubeClusterConfigV1Alpha1:
			d = d.DeepCopy()
			d.ClusterEndpointConfig = meta.URL{URL: &url.URL{Scheme: "https", Host: virtual + ":6443"}}
			doc = d
		case *k8s.KubeAPIServerConfigV1Alpha1:
			d = d.DeepCopy()
			d.PodCertExtraSANs = []string{nodeIP, virtual}
			doc = d
		}
		docs = append(docs, doc)
	}
	return docs, bundle
}

type recordedAudit struct {
	mu      sync.Mutex
	entries []audit.Entry
}

func (a *recordedAudit) Write(e audit.Entry) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.entries = append(a.entries, e)
	return nil
}

func (a *recordedAudit) snapshot() []audit.Entry {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Clone(a.entries)
}

// joinWorld is a one-node cluster with a virtual address that nodes join.
type joinWorld struct {
	t       *testing.T
	c       client.Client
	adm     *fakeAdmission
	talos   *fakeJoinCluster
	audit   *recordedAudit
	jobs    *Joins
	mu      sync.Mutex
	inZot   bool
	copies  []string
	reannou int
	// order records the joining nodes' host names as they got their configurations.
	order []string
	// grown are the nodes whose broker member joined ILM's quorum queues; queuesErr fails that.
	grown     []string
	queuesErr error
}

func joinedAppliance() *v1alpha1.Appliance {
	a := newAppliance(v1alpha1.SetupComplete)
	a.Spec.Cluster.Address.Virtual, a.Spec.Cluster.Address.Console = virtual, console
	a.Status.Cluster = &v1alpha1.ClusterStatus{
		AddressChange: &v1alpha1.AddressChange{Address: a.Spec.Cluster.Address, Step: v1alpha1.AddressStepDone, StartedAt: metav1.Now()},
		Nodes:         []v1alpha1.NodeStatus{{HostName: "ilm.example.com", CopyBehind: true, ConfigPending: true}},
	}
	return a
}

func readyKubeNode(name, address string, voting bool) *corev1.Node {
	n := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{}},
		Status: corev1.NodeStatus{
			Addresses:  []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: address}},
			Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}},
		},
	}
	if voting {
		n.Labels[controlPlaneLabel] = ""
	}
	return n
}

func newJoinWorld(t *testing.T, a *v1alpha1.Appliance, objs ...client.Object) *joinWorld {
	t.Helper()
	docs, bundle := firstNodeDocuments(t)
	c := fake.NewClientBuilder().WithScheme(newScheme(t)).WithStatusSubresource(&v1alpha1.Appliance{}).
		WithObjects(append([]client.Object{a, readyKubeNode("ilm", nodeIP, true), sizedPlatform(Sizing(votingNodes))}, objs...)...).Build()
	w := &joinWorld{
		t: t, c: c, adm: &fakeAdmission{}, audit: &recordedAudit{},
		talos: &fakeJoinCluster{local: &localNode{&fakeNode{docs: docs}}, bundle: bundle},
	}
	w.talos.setMember("ilm", false, true)
	w.jobs = w.newJobs()
	return w
}

func (w *joinWorld) newJobs() *Joins {
	return NewJoins(JoinDeps{
		Client:    w.c,
		Admission: w.adm,
		Nodes:     func(context.Context) (talos.Cluster, error) { return w.talos, nil },
		FirstBoot: NewFirstBoot(),
		Installer: func(_ context.Context, image string) (bool, error) {
			w.mu.Lock()
			defer w.mu.Unlock()
			if image != installerImage {
				w.t.Errorf("checked zot for %s, want the cluster's installer", image)
			}
			return w.inZot, nil
		},
		Copies: func(_ context.Context, addr string) (bool, error) {
			w.mu.Lock()
			defer w.mu.Unlock()
			w.copies = append(w.copies, addr)
			return false, nil
		},
		Queues: func(_ context.Context, node string) error {
			w.mu.Lock()
			defer w.mu.Unlock()
			w.grown = append(w.grown, node)
			return w.queuesErr
		},
		Announce: func(context.Context) error {
			w.mu.Lock()
			defer w.mu.Unlock()
			w.reannou++
			return nil
		},
		Dial:          func(context.Context, string) error { return nil },
		Audit:         w.audit,
		Upstreams:     []string{"ghcr.io"},
		Release:       clusterRelease,
		Log:           slog.New(slog.NewTextHandler(io.Discard, nil)),
		Poll:          time.Millisecond,
		JoinTimeout:   5 * time.Second,
		ReadyTimeout:  5 * time.Second,
		CopyTimeout:   5 * time.Second,
		SizingTimeout: 5 * time.Second,
	})
}

// sizedPlatform is the Platform as the reconcile applied s and the operator made it available.
func sizedPlatform(s platform.Sizing) *otilm.Platform {
	p := &otilm.Platform{
		ObjectMeta: metav1.ObjectMeta{Namespace: platform.Namespace, Name: platform.Name, Generation: 2},
		Spec: otilm.PlatformSpec{
			Database: otilm.DatabaseSpec{Managed: &otilm.ManagedDatabaseSpec{Instances: s.Database},
				PgBouncer: &otilm.PgBouncerSpec{Managed: true, Instances: s.Pooler}},
			Messaging: otilm.MessagingSpec{Managed: &otilm.ManagedMessagingSpec{Replicas: s.Messaging}},
			Keycloak:  &otilm.KeycloakSpec{Managed: &otilm.ManagedKeycloakSpec{Instances: s.Keycloak}},
		},
		Status: otilm.PlatformStatus{
			ObservedGeneration: 2,
			Conditions:         []metav1.Condition{{Type: "Available", Status: metav1.ConditionTrue}},
		},
	}
	if s.HighAvailability {
		p.Spec.HighAvailability = &otilm.HighAvailabilitySpec{Enabled: true}
	}
	return p
}

// size makes the Platform the reconcile applied with s.
func (w *joinWorld) size(s platform.Sizing) {
	w.t.Helper()
	ctx := context.Background()
	current := &otilm.Platform{}
	if err := w.c.Get(ctx, client.ObjectKey{Namespace: platform.Namespace, Name: platform.Name}, current); err != nil {
		w.t.Fatal(err)
	}
	p := sizedPlatform(s)
	p.ResourceVersion = current.ResourceVersion
	if err := w.c.Update(ctx, p); err != nil {
		w.t.Fatal(err)
	}
}

func (w *joinWorld) appliance() *v1alpha1.Appliance {
	w.t.Helper()
	return readAppliance(w.t, w.c)
}

// readAppliance reads the Appliance with c.
func readAppliance(t *testing.T, c client.Client) *v1alpha1.Appliance {
	t.Helper()
	a, err := appliance(context.Background(), c)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

// boot simulates node: once it gets a configuration it installs, registers, joins etcd and gets ready, as its
// behaviour allows.
func (w *joinWorld) boot(n *joinNode) {
	go func() {
		var in machineconfig.Input
		select {
		case in = <-n.applied:
		case <-time.After(10 * time.Second):
			return
		}
		cfg, err := configloader.NewFromBytes(in.Join)
		if err != nil {
			w.t.Errorf("the node got a configuration that does not load: %v", err)
			return
		}
		var host, address string
		for _, doc := range cfg.Documents() {
			switch d := doc.(type) {
			case *network.HostnameConfigV1Alpha1:
				host = d.Hostname()
			case *network.LinkConfigV1Alpha1:
				address = d.LinkAddresses[0].AddressAddress.Addr().String()
			}
		}
		w.mu.Lock()
		w.order = append(w.order, host)
		w.mu.Unlock()
		if n.do.neverRegisters {
			return
		}
		name, _, _ := strings.Cut(host, ".")
		voting := cfg.Machine().Type().IsControlPlane()
		if voting {
			w.talos.setMember(name, true, false)
			if n.do.neverPromoted {
				return
			}
			if n.do.promote != nil {
				<-n.do.promote
			}
			w.talos.setMember(name, false, !n.do.stalled)
		}
		w.create(readyKubeNode(name, address, voting))
		w.startCilium(n, name)
		if voting {
			w.create(readyPod("kube-system", "kube-apiserver-"+name, name, map[string]string{"component": "kube-apiserver"}))
			for _, app := range []string{"appliance-manager", "zot"} {
				w.create(readyPod("appliance-system", app+"-"+name, name, map[string]string{"app.kubernetes.io/name": app}))
			}
		}
	}()
}

// startCilium runs the Cilium agent on the node named name, unready until n's networking is closed.
func (w *joinWorld) startCilium(n *joinNode, name string) {
	pod := readyPod("kube-system", "cilium-"+name, name, map[string]string{"app.kubernetes.io/name": "cilium-agent"})
	if n.do.networking == nil {
		w.create(pod)
		return
	}
	pod.Status.Conditions[0].Status = corev1.ConditionFalse
	w.create(pod)
	<-n.do.networking
	pod.Status.Conditions[0].Status = corev1.ConditionTrue
	if err := w.c.Status().Update(context.Background(), pod); err != nil {
		w.t.Errorf("make the Cilium agent on %s ready: %v", name, err)
	}
}

func readyPod(namespace, name, node string, labels map[string]string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name, Labels: labels},
		Spec:       corev1.PodSpec{NodeName: node},
		Status:     corev1.PodStatus{Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}},
	}
}

func (w *joinWorld) create(obj client.Object) {
	if err := w.c.Create(context.Background(), obj); err != nil && !apierrors.IsAlreadyExists(err) {
		w.t.Errorf("create %s: %v", obj.GetName(), err)
	}
}

// probe probes n and returns the request that adds it as host at the static address.
func (w *joinWorld) probe(n *joinNode, host, address string) NewNode {
	w.t.Helper()
	fp, err := w.jobs.Fingerprint(context.Background(), n.addr)
	if err != nil {
		w.t.Fatalf("fingerprint of %s: %v", n.addr, err)
	}
	if fp != n.fp {
		w.t.Fatalf("probe saw %s, want %s", fp, n.fp)
	}
	p, err := w.jobs.Probe(context.Background(), n.addr, n.display, fp)
	if err != nil {
		w.t.Fatalf("probe %s: %v", n.addr, err)
	}
	return NewNode{SetupAddress: n.addr, Code: n.display, Fingerprint: p.Fingerprint, HostName: host, Address: address, Gateway: "10.0.1.1", Tags: []string{"edge"}}
}

// wait waits until the join ended and returns it.
func (w *joinWorld) wait() *v1alpha1.NodeJoin {
	w.t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if j := w.appliance().Status.Cluster.Join; j != nil && !j.Running() && !w.jobs.busy() {
			return j
		}
		time.Sleep(2 * time.Millisecond)
	}
	w.t.Fatal("the join did not end")
	return nil
}

// waitStep waits until the node host of the join is at step.
func (w *joinWorld) waitStep(host, step string) {
	w.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if j := w.appliance().Status.Cluster.Join; j != nil {
			for _, n := range j.Nodes {
				if n.HostName == host && n.Step == step {
					return
				}
			}
		}
		time.Sleep(2 * time.Millisecond)
	}
	w.t.Fatalf("%s did not reach step %s", host, step)
}

func wantReason(t *testing.T, err error, reason string) {
	t.Helper()
	if Reason(err) != reason {
		t.Errorf("error %v, want reason %s", err, reason)
	}
}

// wantRelease checks that err names the cluster's release, the one to boot.
func wantRelease(t *testing.T, err error) {
	t.Helper()
	var e *Error
	if !errors.As(err, &e) || e.Release != clusterRelease {
		t.Errorf("error %v, want it to name release %s", err, clusterRelease)
	}
}

func nodeOf(j *v1alpha1.NodeJoin, host string) v1alpha1.JoiningNode {
	for _, n := range j.Nodes {
		if n.HostName == host {
			return n
		}
	}
	return v1alpha1.JoiningNode{}
}

// TestSeveralNodesJoinInOrder: nodes join one after the other, each recorded in the spec and copied to once ready,
// and the status of the other writers is kept.
func TestSeveralNodesJoinInOrder(t *testing.T) {
	w := newJoinWorld(t, joinedAppliance())
	first, second := newJoinNode(t, clusterRelease, false, nil), newJoinNode(t, clusterRelease, true, nil)
	w.boot(first)
	w.boot(second)
	nodes := []NewNode{w.probe(first, "ilm2.example.com", "10.0.1.12/24"), w.probe(second, "ilm3.example.com", "10.0.1.13/24")}

	if err := w.jobs.Start(context.Background(), nodes, "admin"); err != nil {
		t.Fatalf("Start: %v", err)
	}
	j := w.wait()

	for _, n := range j.Nodes {
		if n.Step != v1alpha1.JoinStepDone || n.Failure != "" || n.Role != v1alpha1.NodeRoleVoting || n.SentAt == nil {
			t.Errorf("node %+v, want a voting node done", n)
		}
	}
	if j.StartedBy != "admin" {
		t.Errorf("started by %q", j.StartedBy)
	}
	w.mu.Lock()
	order, copies, reannounced := slices.Clone(w.order), slices.Clone(w.copies), w.reannou
	w.mu.Unlock()
	if !slices.Equal(order, []string{"ilm2.example.com", "ilm3.example.com"}) {
		t.Errorf("configured in the order %v", order)
	}
	if !slices.Contains(copies, "10.0.1.12") || !slices.Contains(copies, "10.0.1.13") || reannounced != 2 {
		t.Errorf("copies to %v, announcement refreshed %d times; want both voting nodes", copies, reannounced)
	}
	a := w.appliance()
	if len(a.Spec.Cluster.Nodes) != 3 {
		t.Fatalf("spec nodes %+v, want the two joined", a.Spec.Cluster.Nodes)
	}
	if got := a.Spec.Cluster.Nodes[1]; got.HostName != "ilm2.example.com" || got.Address != "10.0.1.12/24" ||
		got.Gateway != "10.0.1.1" || got.Role != v1alpha1.NodeRoleVoting || !slices.Equal(got.Tags, []string{"edge"}) {
		t.Errorf("spec entry %+v", got)
	}
	if st := a.Status.Cluster; len(st.Nodes) != 1 || !st.Nodes[0].CopyBehind || !st.Nodes[0].ConfigPending || st.AddressChange == nil {
		t.Errorf("the other writers' status was dropped: %+v", st)
	}
	var joined int
	for _, e := range w.audit.snapshot() {
		if e.Action == AuditNodeJoin && e.Result == "success" && e.User == audit.SystemUser {
			joined++
		}
	}
	if joined != 2 {
		t.Errorf("audit %+v, want a join entry per node", w.audit.snapshot())
	}
	if w.adm.held {
		t.Error("the admission is still held")
	}
}

// TestJoinRoles: a node joins as a voting node while the cluster has fewer than three, else as a worker; a worker
// has no etcd member nor copies, and a cluster has at most 7 nodes.
func TestJoinRoles(t *testing.T) {
	w := newJoinWorld(t, joinedAppliance())
	var nodes []NewNode
	for i := 2; i <= 4; i++ {
		n := newJoinNode(t, clusterRelease, false, nil)
		w.boot(n)
		nodes = append(nodes, w.probe(n, fmt.Sprintf("ilm%d.example.com", i), fmt.Sprintf("10.0.1.1%d/24", i)))
	}
	if err := w.jobs.Start(context.Background(), nodes, "admin"); err != nil {
		t.Fatal(err)
	}
	j := w.wait()
	roles := []v1alpha1.NodeRole{}
	for _, n := range j.Nodes {
		roles = append(roles, n.Role)
	}
	if !slices.Equal(roles, []v1alpha1.NodeRole{v1alpha1.NodeRoleVoting, v1alpha1.NodeRoleVoting, v1alpha1.NodeRoleWorker}) {
		t.Errorf("roles %v, want voting, voting, worker", roles)
	}
	if n := nodeOf(j, "ilm4.example.com"); n.Step != v1alpha1.JoinStepDone {
		t.Errorf("worker %+v", n)
	}
	w.mu.Lock()
	if slices.Contains(w.copies, "10.0.1.14") {
		t.Errorf("copies to the worker: %v", w.copies)
	}
	w.mu.Unlock()

	// Four nodes; four more would be eight.
	var more []NewNode
	for i := 5; i <= 8; i++ {
		more = append(more, NewNode{SetupAddress: fmt.Sprintf("127.0.0.%d:8443", i), Code: "C", Fingerprint: "F", HostName: fmt.Sprintf("ilm%d.example.com", i)})
	}
	wantReason(t, w.jobs.Start(context.Background(), more, "admin"), ReasonTooManyNodes)
}

// TestJoinRecordsTheSigningKey records the signing key of the cluster's release for every node that joins, over a key
// recorded under its name before, whatever the progress of an update: the node boots the cluster's installer.
func TestJoinRecordsTheSigningKey(t *testing.T) {
	a := joinedAppliance()
	a.Status.Cluster.Nodes = append(a.Status.Cluster.Nodes, v1alpha1.NodeStatus{HostName: "ilm2.example.com", SigningKeyFingerprint: "OLD"})
	w := newJoinWorld(t, a)
	w.jobs.deps.SigningKey = "AA:BB"
	var nodes []NewNode
	for i := 2; i <= 4; i++ {
		n := newJoinNode(t, clusterRelease, false, nil)
		w.boot(n)
		nodes = append(nodes, w.probe(n, fmt.Sprintf("ilm%d.example.com", i), fmt.Sprintf("10.0.1.1%d/24", i)))
	}
	if err := w.jobs.Start(context.Background(), nodes, "admin"); err != nil {
		t.Fatal(err)
	}
	w.wait()
	got := map[string]string{}
	for _, n := range w.appliance().Status.Cluster.Nodes {
		got[n.HostName] = n.SigningKeyFingerprint
	}
	want := map[string]string{"ilm.example.com": "", "ilm2.example.com": "AA:BB", "ilm3.example.com": "AA:BB", "ilm4.example.com": "AA:BB"}
	if !maps.Equal(got, want) {
		t.Errorf("signing keys %v, want %v", got, want)
	}
}

func TestJoinFailures(t *testing.T) {
	ctx := context.Background()

	t.Run("wrong code", func(t *testing.T) {
		w := newJoinWorld(t, joinedAppliance())
		n := newJoinNode(t, clusterRelease, false, nil)
		_, err := w.jobs.Probe(ctx, n.addr, "WRONG-CODE0", n.fp)
		wantReason(t, err, ReasonInvalidCode)
		req := w.probe(n, "ilm2.example.com", "10.0.1.12/24")
		req.Code = "WRONG-CODE0"
		wantReason(t, w.jobs.Start(ctx, []NewNode{req}, "admin"), ReasonInvalidCode)
	})

	t.Run("unconfirmed fingerprint", func(t *testing.T) {
		w := newJoinWorld(t, joinedAppliance())
		n := newJoinNode(t, clusterRelease, false, nil)
		req := w.probe(n, "ilm2.example.com", "10.0.1.12/24")
		req.Fingerprint = ""
		wantReason(t, w.jobs.Start(ctx, []NewNode{req}, "admin"), ReasonFingerprintUnconfirmed)
		req.Fingerprint = strings.Repeat("AB:", 31) + "AB"
		wantReason(t, w.jobs.Start(ctx, []NewNode{req}, "admin"), ReasonFingerprintChanged)
	})

	t.Run("fingerprint changed between probe and join", func(t *testing.T) {
		w := newJoinWorld(t, joinedAppliance())
		n := newJoinNode(t, clusterRelease, false, nil)
		req := w.probe(n, "ilm2.example.com", "10.0.1.12/24")
		n.replaceCertificate()
		wantReason(t, w.jobs.Start(ctx, []NewNode{req}, "admin"), ReasonFingerprintChanged)
		if len(n.applied) != 0 {
			t.Error("the configuration went to a node whose certificate changed")
		}
	})

	t.Run("node that cannot join", func(t *testing.T) {
		w := newJoinWorld(t, joinedAppliance())
		n := newJoinNode(t, clusterRelease, false, func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
				if strings.Contains(r.URL.Path, "/setup/join") {
					http.NotFound(rw, r)
					return
				}
				next.ServeHTTP(rw, r)
			})
		})
		_, err := w.jobs.Probe(ctx, n.addr, n.display, n.fp)
		wantReason(t, err, ReasonNodeTooOld)
	})

	t.Run("cluster unhealthy at start", func(t *testing.T) {
		w := newJoinWorld(t, joinedAppliance())
		n := newJoinNode(t, clusterRelease, false, nil)
		req := w.probe(n, "ilm2.example.com", "10.0.1.12/24")
		w.talos.setMember("ilm", false, false)
		wantReason(t, w.jobs.Start(ctx, []NewNode{req}, "admin"), ReasonClusterUnhealthy)
	})

	t.Run("etcd member without a voting node", func(t *testing.T) {
		w := newJoinWorld(t, joinedAppliance())
		n := newJoinNode(t, clusterRelease, false, nil)
		req := w.probe(n, "ilm2.example.com", "10.0.1.12/24")
		w.talos.setMember("ilm3", false, true)
		err := w.jobs.Start(ctx, []NewNode{req}, "admin")
		wantReason(t, err, ReasonClusterUnhealthy)
		var refused *Error
		if !errors.As(err, &refused) || refused.Node != "ilm3" {
			t.Errorf("refusal %v; want it to name the etcd member ilm3", err)
		}
	})

	t.Run("address taken", func(t *testing.T) {
		w := newJoinWorld(t, joinedAppliance())
		n := newJoinNode(t, clusterRelease, false, nil)
		for _, address := range []string{nodeIP + "/24", virtual + "/24", console + "/24"} {
			wantReason(t, w.jobs.Start(ctx, []NewNode{w.probe(n, "ilm2.example.com", address)}, "admin"), ReasonAddressTaken)
		}
		wantReason(t, w.jobs.Start(ctx, []NewNode{w.probe(n, "ilm.other.example", "10.0.1.12/24")}, "admin"), ReasonHostNameTaken)
	})

	t.Run("address of a DHCP node taken", func(t *testing.T) {
		a := joinedAppliance()
		a.Spec.Cluster.Nodes[0].Address = ""
		w := newJoinWorld(t, a)
		n := newJoinNode(t, clusterRelease, false, nil)
		wantReason(t, w.jobs.Start(ctx, []NewNode{w.probe(n, "ilm2.example.com", nodeIP+"/24")}, "admin"), ReasonAddressTaken)
	})

	t.Run("host name of a live node outside the spec taken", func(t *testing.T) {
		w := newJoinWorld(t, joinedAppliance(), readyKubeNode("orphan", "10.0.1.30", false))
		n := newJoinNode(t, clusterRelease, false, nil)
		for _, host := range []string{"orphan", "orphan.example.com"} {
			wantReason(t, w.jobs.Start(ctx, []NewNode{w.probe(n, host, "10.0.1.12/24")}, "admin"), ReasonHostNameTaken)
		}
	})

	t.Run("no cluster address", func(t *testing.T) {
		for name, edit := range map[string]func(*v1alpha1.Appliance) string{
			"never set": func(a *v1alpha1.Appliance) string {
				a.Status.Cluster.AddressChange = nil
				return ReasonNoClusterAddress
			},
			"changing": func(a *v1alpha1.Appliance) string {
				a.Status.Cluster.AddressChange.Step = v1alpha1.AddressStepEndpoint
				return ReasonAddressChanging
			},
			"change failed": func(a *v1alpha1.Appliance) string {
				a.Status.Cluster.AddressChange.Step, a.Status.Cluster.AddressChange.Failure = v1alpha1.AddressStepReady, ReasonNotReady
				return ReasonNoClusterAddress
			},
			"not bootstrapped": func(a *v1alpha1.Appliance) string { a.Status.Setup = ""; return ReasonNotBootstrapped },
		} {
			t.Run(name, func(t *testing.T) {
				a := joinedAppliance()
				want := edit(a)
				w := newJoinWorld(t, a)
				n := newJoinNode(t, clusterRelease, false, nil)
				wantReason(t, w.jobs.Start(ctx, []NewNode{w.probe(n, "ilm2.example.com", "10.0.1.12/24")}, "admin"), want)
			})
		}
	})

	t.Run("other release without installer in zot", func(t *testing.T) {
		w := newJoinWorld(t, joinedAppliance())
		n := newJoinNode(t, "0.1.0", false, nil)
		err := w.jobs.Start(ctx, []NewNode{w.probe(n, "ilm2.example.com", "10.0.1.12/24")}, "admin")
		wantReason(t, err, ReasonReleaseMismatch)
		wantRelease(t, err)

		w.inZot = true
		w.boot(n)
		if err := w.jobs.Start(ctx, []NewNode{w.probe(n, "ilm2.example.com", "10.0.1.12/24")}, "admin"); err != nil {
			t.Fatalf("an ISO of another release with the installer in zot: %v", err)
		}
		if j := w.wait(); j.Nodes[0].Step != v1alpha1.JoinStepDone {
			t.Errorf("join %+v", j.Nodes[0])
		}
	})

	t.Run("ISO sealing under another PCR key", func(t *testing.T) {
		for name, tc := range map[string]struct {
			release, clusterKey, key, want string
			// peerKey is the key a second node of the cluster reports; pin the key the cluster's release names.
			peerKey, pin string
		}{
			"same release, peers of mixed keys":            {release: clusterRelease, clusterKey: "AA:AA", peerKey: "BB:BB", key: "BB:BB", want: ReasonReleaseMismatch},
			"other release, peers of mixed keys":           {release: "0.1.0", clusterKey: "AA:AA", peerKey: "BB:BB", key: "AA:AA", want: ReasonReleaseMismatch},
			"the release's key, a peer of another":         {release: clusterRelease, clusterKey: "BB:BB", pin: "AA:AA", key: "AA:AA"},
			"another than the release's key, as the peers": {release: clusterRelease, clusterKey: "BB:BB", pin: "AA:AA", key: "BB:BB", want: ReasonReleaseMismatch},
			"other release, another key":                   {release: "0.1.0", clusterKey: "AA:AA", key: "BB:BB", want: ReasonReleaseMismatch},
			"other release, the cluster's key":             {release: "0.1.0", clusterKey: "AA:AA", key: "AA:AA", want: ""},
			"other release, no key in cluster":             {release: "0.1.0", clusterKey: "", key: "BB:BB", want: ReasonReleaseMismatch},
			"same release, another key":                    {release: clusterRelease, clusterKey: "AA:AA", key: "BB:BB", want: ReasonReleaseMismatch},
			"same release, the cluster's key":              {release: clusterRelease, clusterKey: "AA:AA", key: "AA:AA", want: ""},
			"same release, no key in the cluster":          {release: clusterRelease, clusterKey: "", key: "BB:BB", want: ""},
		} {
			t.Run(name, func(t *testing.T) {
				a := joinedAppliance()
				a.Status.Cluster.Nodes[0].PCRKeyFingerprint = tc.clusterKey
				if tc.peerKey != "" {
					a.Status.Cluster.Nodes = append(a.Status.Cluster.Nodes, v1alpha1.NodeStatus{HostName: "ilm3.example.com", PCRKeyFingerprint: tc.peerKey})
				}
				key, want := tc.key, tc.want
				w := newJoinWorld(t, a)
				w.jobs.deps.PCRKey = tc.pin
				w.inZot = true
				n := newJoinNode(t, tc.release, false, nil)
				n.info.PCRKeyFingerprint = key
				err := w.jobs.Start(ctx, []NewNode{w.probe(n, "ilm2.example.com", "10.0.1.12/24")}, "admin")
				if want == "" {
					if err != nil {
						t.Fatalf("an ISO sealing under the cluster's PCR key: %v", err)
					}
					return
				}
				wantReason(t, err, want)
				wantRelease(t, err)
				if len(n.applied) != 0 {
					t.Error("a configuration went to a node that could not unlock its volumes after the install")
				}
			})
		}
	})

	t.Run("ISO that does not encrypt its volumes", func(t *testing.T) {
		w := newJoinWorld(t, joinedAppliance())
		w.inZot = true
		n := newJoinNode(t, "0.1.0", false, withoutVolumeEncryption)
		err := w.jobs.Start(ctx, []NewNode{w.probe(n, "ilm2.example.com", "10.0.1.12/24")}, "admin")
		wantReason(t, err, ReasonNodeTooOld)
		if len(n.applied) != 0 {
			t.Error("a configuration went to a node that applies it with plaintext volumes")
		}
	})

	t.Run("other arch", func(t *testing.T) {
		w := newJoinWorld(t, joinedAppliance())
		n := newJoinNode(t, clusterRelease, false, nil)
		req := w.probe(n, "ilm2.example.com", "10.0.1.12/24")
		n.info.Arch = otherArch()
		wantReason(t, w.jobs.Start(ctx, []NewNode{req}, "admin"), ReasonArchMismatch)
	})

	t.Run("qcow2 of another release", func(t *testing.T) {
		w := newJoinWorld(t, joinedAppliance())
		w.inZot = true
		n := newJoinNode(t, "0.1.0", true, nil)
		err := w.jobs.Start(ctx, []NewNode{w.probe(n, "ilm2.example.com", "10.0.1.12/24")}, "admin")
		wantReason(t, err, ReasonReleaseMismatch)
		wantRelease(t, err)
	})

	t.Run("busy", func(t *testing.T) {
		w := newJoinWorld(t, joinedAppliance())
		w.adm.err = errors.New("a backup runs")
		n := newJoinNode(t, clusterRelease, false, nil)
		wantReason(t, w.jobs.Start(ctx, []NewNode{w.probe(n, "ilm2.example.com", "10.0.1.12/24")}, "admin"), ReasonBusy)
	})

	t.Run("node never promoted", func(t *testing.T) {
		w := newJoinWorld(t, joinedAppliance())
		w.jobs.deps.JoinTimeout = 300 * time.Millisecond
		n := newJoinNode(t, clusterRelease, false, nil)
		n.do.neverPromoted = true
		w.boot(n)
		if err := w.jobs.Start(ctx, []NewNode{w.probe(n, "ilm2.example.com", "10.0.1.12/24")}, "admin"); err != nil {
			t.Fatal(err)
		}
		j := w.wait()
		if got := j.Nodes[0]; got.Failure != ReasonJoinTimedOut {
			t.Errorf("node %+v, want %s", got, ReasonJoinTimedOut)
		}
		removed, _ := w.talos.snapshot()
		members, _ := w.talos.EtcdMembers(ctx)
		if len(removed) != 1 || len(members) != 1 || members[0].HostName != "ilm" {
			t.Errorf("removed %v, members %v; want the learner removed", removed, members)
		}
		if len(w.appliance().Spec.Cluster.Nodes) != 1 {
			t.Error("the aborted node is in the spec")
		}
	})

	t.Run("promoted then stalled", func(t *testing.T) {
		w := newJoinWorld(t, joinedAppliance())
		w.jobs.deps.JoinTimeout = 300 * time.Millisecond
		n := newJoinNode(t, clusterRelease, false, nil)
		n.do.stalled = true
		w.boot(n)
		if err := w.jobs.Start(ctx, []NewNode{w.probe(n, "ilm2.example.com", "10.0.1.12/24")}, "admin"); err != nil {
			t.Fatal(err)
		}
		j := w.wait()
		if got := j.Nodes[0]; got.Failure != ReasonJoinStalled || got.Step != v1alpha1.JoinStepEtcd {
			t.Errorf("node %+v, want %s at etcd", got, ReasonJoinStalled)
		}
		removed, resets := w.talos.snapshot()
		if len(removed) != 0 || len(resets) != 0 {
			t.Errorf("removed %v and reset %v; a promoted member is never removed", removed, resets)
		}
		if err := w.c.Get(ctx, client.ObjectKey{Name: "ilm2"}, &corev1.Node{}); err != nil {
			t.Errorf("the stalled node's Kubernetes node: %v", err)
		}
		var failed bool
		for _, e := range w.audit.snapshot() {
			failed = failed || e.Action == AuditNodeJoin && e.Result == "failure" && e.Details["reason"] == ReasonJoinStalled
		}
		if !failed {
			t.Errorf("audit %+v, want the failure", w.audit.snapshot())
		}
	})

	t.Run("worker never registers", func(t *testing.T) {
		a := joinedAppliance()
		for i := 2; i <= 3; i++ {
			a.Spec.Cluster.Nodes = append(a.Spec.Cluster.Nodes, v1alpha1.ClusterNode{HostName: fmt.Sprintf("ilm%d.example.com", i), Address: fmt.Sprintf("10.0.1.1%d/24", i), Role: v1alpha1.NodeRoleVoting})
		}
		w := newJoinWorld(t, a, readyKubeNode("ilm2", "10.0.1.12", true), readyKubeNode("ilm3", "10.0.1.13", true))
		w.talos.setMember("ilm2", false, true)
		w.talos.setMember("ilm3", false, true)
		w.jobs.deps.JoinTimeout = 300 * time.Millisecond
		n := newJoinNode(t, clusterRelease, false, nil)
		n.do.neverRegisters = true
		w.boot(n)
		if err := w.jobs.Start(ctx, []NewNode{w.probe(n, "ilm4.example.com", "10.0.1.14/24")}, "admin"); err != nil {
			t.Fatal(err)
		}
		if got := w.wait().Nodes[0]; got.Failure != ReasonJoinTimedOut || got.Role != v1alpha1.NodeRoleWorker || got.Step != v1alpha1.JoinStepInstall {
			t.Errorf("worker %+v, want timed out at install", got)
		}
	})

	t.Run("half-joined node", func(t *testing.T) {
		w := newJoinWorld(t, joinedAppliance())
		w.jobs.deps.JoinTimeout = 300 * time.Millisecond
		n := newJoinNode(t, clusterRelease, false, nil)
		n.do.neverPromoted = true
		w.boot(n)
		if err := w.jobs.Start(ctx, []NewNode{w.probe(n, "ilm2.example.com", "10.0.1.12/24")}, "admin"); err != nil {
			t.Fatal(err)
		}
		w.wait()
		// The aborted node's first-boot service took the configuration and closed the wizard.
		_, err := w.newJobs().Fingerprint(ctx, n.addr)
		wantReason(t, err, ReasonNodeNotFresh)
	})

	t.Run("unreachable", func(t *testing.T) {
		w := newJoinWorld(t, joinedAppliance())
		n := newJoinNode(t, clusterRelease, false, nil)
		n.srv.Close()
		_, err := w.jobs.Probe(ctx, n.addr, n.display, n.fp)
		wantReason(t, err, ReasonNodeUnreachable)
	})

	t.Run("cluster turns unhealthy between nodes", func(t *testing.T) {
		w := newJoinWorld(t, joinedAppliance())
		first, second := newJoinNode(t, clusterRelease, false, nil), newJoinNode(t, clusterRelease, false, nil)
		first.do.promote = make(chan struct{})
		w.boot(first)
		w.boot(second)
		nodes := []NewNode{w.probe(first, "ilm2.example.com", "10.0.1.12/24"), w.probe(second, "ilm3.example.com", "10.0.1.13/24")}
		if err := w.jobs.Start(ctx, nodes, "admin"); err != nil {
			t.Fatal(err)
		}
		w.waitStep("ilm2.example.com", v1alpha1.JoinStepEtcd)
		w.talos.setMember("ilm", false, false)
		close(first.do.promote)
		j := w.wait()
		if got := nodeOf(j, "ilm2.example.com"); got.Step != v1alpha1.JoinStepDone {
			t.Errorf("first node %+v, want it done", got)
		}
		if got := nodeOf(j, "ilm3.example.com"); got.Failure != ReasonClusterUnhealthy || got.SentAt != nil {
			t.Errorf("second node %+v, want it refused before its configuration was sent", got)
		}
		if len(second.applied) != 0 {
			t.Error("the second node got a configuration from an unhealthy cluster")
		}
	})

	t.Run("joining", func(t *testing.T) {
		w := newJoinWorld(t, joinedAppliance())
		n := newJoinNode(t, clusterRelease, false, nil)
		n.do.promote = make(chan struct{})
		w.boot(n)
		if err := w.jobs.Start(ctx, []NewNode{w.probe(n, "ilm2.example.com", "10.0.1.12/24")}, "admin"); err != nil {
			t.Fatal(err)
		}
		w.waitStep("ilm2.example.com", v1alpha1.JoinStepEtcd)
		other := newJoinNode(t, clusterRelease, false, nil)
		wantReason(t, w.jobs.Start(ctx, []NewNode{w.probe(other, "ilm3.example.com", "10.0.1.13/24")}, "admin"), ReasonJoining)
		close(n.do.promote)
		w.wait()
	})
}

func TestWorkerWaitsForItsNetworking(t *testing.T) {
	ctx := context.Background()
	start := func(t *testing.T, readyTimeout time.Duration) (*joinWorld, *joinNode) {
		a := joinedAppliance()
		for i := 2; i <= 3; i++ {
			a.Spec.Cluster.Nodes = append(a.Spec.Cluster.Nodes, v1alpha1.ClusterNode{HostName: fmt.Sprintf("ilm%d.example.com", i), Address: fmt.Sprintf("10.0.1.1%d/24", i), Role: v1alpha1.NodeRoleVoting})
		}
		w := newJoinWorld(t, a, readyKubeNode("ilm2", "10.0.1.12", true), readyKubeNode("ilm3", "10.0.1.13", true))
		w.talos.setMember("ilm2", false, true)
		w.talos.setMember("ilm3", false, true)
		w.jobs.deps.ReadyTimeout = readyTimeout
		n := newJoinNode(t, clusterRelease, false, nil)
		n.do.networking = make(chan struct{})
		w.boot(n)
		if err := w.jobs.Start(ctx, []NewNode{w.probe(n, "ilm4.example.com", "10.0.1.14/24")}, "admin"); err != nil {
			t.Fatal(err)
		}
		w.waitStep("ilm4.example.com", v1alpha1.JoinStepReady)
		return w, n
	}

	t.Run("done once Cilium is ready", func(t *testing.T) {
		w, n := start(t, 5*time.Second)
		time.Sleep(100 * time.Millisecond)
		if got := nodeOf(w.appliance().Status.Cluster.Join, "ilm4.example.com"); got.Step != v1alpha1.JoinStepReady || got.Failure != "" {
			t.Errorf("worker %+v, want it waiting for its Cilium agent", got)
		}
		close(n.do.networking)
		if got := nodeOf(w.wait(), "ilm4.example.com"); got.Step != v1alpha1.JoinStepDone {
			t.Errorf("worker %+v, want it done", got)
		}
	})

	t.Run("Cilium never ready", func(t *testing.T) {
		w, n := start(t, 300*time.Millisecond)
		defer close(n.do.networking)
		if got := nodeOf(w.wait(), "ilm4.example.com"); got.Failure != ReasonNotReady || got.Step != v1alpha1.JoinStepReady {
			t.Errorf("worker %+v, want %s at ready", got, ReasonNotReady)
		}
	})
}

// TestAbortLeavesAnotherNodeAlone: a node whose join is undone is reset only when the Kubernetes node found for it is
// its own, never a cluster node at the same address.
func TestAbortLeavesAnotherNodeAlone(t *testing.T) {
	ctx := context.Background()
	a := joinedAppliance()
	a.Spec.Cluster.Nodes[0].Address = ""
	w := newJoinWorld(t, a)
	n := &v1alpha1.JoiningNode{HostName: "ilm2.example.com", Address: nodeIP + "/24", Role: v1alpha1.NodeRoleWorker}
	wantReason(t, w.jobs.abort(ctx, n), ReasonJoinTimedOut)
	if _, resets := w.talos.snapshot(); len(resets) != 0 {
		t.Errorf("reset %v; the node at the joining node's address is a cluster node", resets)
	}
	if err := w.c.Get(ctx, client.ObjectKey{Name: "ilm"}, &corev1.Node{}); err != nil {
		t.Errorf("the cluster node's Kubernetes node: %v", err)
	}
}

// TestQueuedNodeSignsInAgain: a node whose setup session expired while the nodes before it joined is signed in again
// with its code, pinned to its confirmed fingerprint, when its turn comes.
func TestQueuedNodeSignsInAgain(t *testing.T) {
	ctx := context.Background()
	w := newJoinWorld(t, joinedAppliance())
	first, second := newJoinNode(t, clusterRelease, false, nil), newJoinNode(t, clusterRelease, false, nil)
	first.do.promote = make(chan struct{})
	w.boot(first)
	w.boot(second)
	nodes := []NewNode{w.probe(first, "ilm2.example.com", "10.0.1.12/24"), w.probe(second, "ilm3.example.com", "10.0.1.13/24")}
	if err := w.jobs.Start(ctx, nodes, "admin"); err != nil {
		t.Fatal(err)
	}
	w.waitStep("ilm2.example.com", v1alpha1.JoinStepEtcd)
	second.skew.Store(int64(time.Hour))
	close(first.do.promote)
	j := w.wait()
	for _, host := range []string{"ilm2.example.com", "ilm3.example.com"} {
		if got := nodeOf(j, host); got.Step != v1alpha1.JoinStepDone {
			t.Errorf("node %+v, want it done", got)
		}
	}
}

// TestJoinResumesAfterLeaderChange: a join cut off by the end of the leadership resumes on the next leader from its
// recorded step; a node whose turn had not come is refused then, as its setup code stayed with the old leader.
func TestJoinResumesAfterLeaderChange(t *testing.T) {
	w := newJoinWorld(t, joinedAppliance())
	first, second := newJoinNode(t, clusterRelease, false, nil), newJoinNode(t, clusterRelease, false, nil)
	first.do.promote = make(chan struct{})
	w.boot(first)
	w.boot(second)
	leading, stop := context.WithCancel(context.Background())
	resumed := make(chan struct{})
	go func() { _ = w.jobs.KeepResuming(leading); close(resumed) }()
	nodes := []NewNode{w.probe(first, "ilm2.example.com", "10.0.1.12/24"), w.probe(second, "ilm3.example.com", "10.0.1.13/24")}
	if err := w.jobs.Start(context.Background(), nodes, "admin"); err != nil {
		t.Fatal(err)
	}
	w.waitStep("ilm2.example.com", v1alpha1.JoinStepEtcd)

	stop()
	<-resumed
	deadline := time.Now().Add(5 * time.Second)
	for w.jobs.busy() && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if j := w.appliance().Status.Cluster.Join; !j.Running() || nodeOf(j, "ilm2.example.com").Step != v1alpha1.JoinStepEtcd {
		t.Fatalf("join %+v after the leadership ended, want it running at etcd", j)
	}
	if w.adm.held {
		t.Fatal("the old leader still holds the admission")
	}

	next := w.newJobs()
	w.jobs = next
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = next.KeepResuming(ctx) }()
	close(first.do.promote)
	j := w.wait()
	if got := nodeOf(j, "ilm2.example.com"); got.Step != v1alpha1.JoinStepDone || got.Failure != "" {
		t.Errorf("first node %+v, want it done", got)
	}
	if got := nodeOf(j, "ilm3.example.com"); got.Failure != ReasonInterrupted || got.SentAt != nil {
		t.Errorf("second node %+v, want it refused as interrupted", got)
	}
	if len(second.applied) != 0 {
		t.Error("the second node got a configuration")
	}
}

// TestSizingAfterTheThirdVotingNode: once the third voting node is ready, its join waits until the Platform reconcile
// applied the sizing of three voting nodes, before the nodes after it; the second voting node does not wait.
func TestSizingAfterTheThirdVotingNode(t *testing.T) {
	w := newJoinWorld(t, joinedAppliance())
	w.size(Sizing(1))
	var nodes []NewNode
	for i := 2; i <= 4; i++ {
		n := newJoinNode(t, clusterRelease, false, nil)
		w.boot(n)
		nodes = append(nodes, w.probe(n, fmt.Sprintf("ilm%d.example.com", i), fmt.Sprintf("10.0.1.1%d/24", i)))
	}
	if err := w.jobs.Start(context.Background(), nodes, "admin"); err != nil {
		t.Fatal(err)
	}
	w.waitStep("ilm3.example.com", v1alpha1.JoinStepSizing)
	time.Sleep(50 * time.Millisecond)
	j := w.appliance().Status.Cluster.Join
	if got := nodeOf(j, "ilm3.example.com"); got.Step != v1alpha1.JoinStepSizing || got.Failure != "" {
		t.Errorf("third voting node %+v, want it waiting for the sizing", got)
	}
	if got := nodeOf(j, "ilm2.example.com"); got.Step != v1alpha1.JoinStepDone {
		t.Errorf("second voting node %+v, want it done without waiting", got)
	}
	if got := nodeOf(j, "ilm4.example.com"); got.Step != "" {
		t.Errorf("worker %+v, want it waiting for its turn", got)
	}

	w.size(Sizing(3))
	j = w.wait()
	for _, n := range j.Nodes {
		if n.Step != v1alpha1.JoinStepDone || n.Failure != "" {
			t.Errorf("node %+v, want it done", n)
		}
	}
	// Only the third voting node's broker member joins ILM's quorum queues; below three there are none to join.
	w.mu.Lock()
	defer w.mu.Unlock()
	if !slices.Equal(w.grown, []string{"ilm3.example.com"}) {
		t.Errorf("queues grown onto %v, want the third voting node's member", w.grown)
	}
}

// TestQueuesNotGrown: the third voting node fails its join when its broker member does not join ILM's quorum queues.
func TestQueuesNotGrown(t *testing.T) {
	w := newJoinWorld(t, joinedAppliance())
	w.queuesErr = errors.New("no ready broker member runs on the node")
	var nodes []NewNode
	for i := 2; i <= 3; i++ {
		n := newJoinNode(t, clusterRelease, false, nil)
		w.boot(n)
		nodes = append(nodes, w.probe(n, fmt.Sprintf("ilm%d.example.com", i), fmt.Sprintf("10.0.1.1%d/24", i)))
	}
	if err := w.jobs.Start(context.Background(), nodes, "admin"); err != nil {
		t.Fatal(err)
	}
	j := w.wait()
	if got := nodeOf(j, "ilm3.example.com"); got.Step != v1alpha1.JoinStepSizing || got.Failure != ReasonPlatformNotSized {
		t.Errorf("third voting node %+v, want it failed at the sizing", got)
	}
}

// TestSizingNotAppliedInTime: the third voting node fails its join when the Platform is not sized in time.
func TestSizingNotAppliedInTime(t *testing.T) {
	w := newJoinWorld(t, joinedAppliance())
	w.size(Sizing(1))
	w.jobs.deps.SizingTimeout = 50 * time.Millisecond
	var nodes []NewNode
	for i := 2; i <= 3; i++ {
		n := newJoinNode(t, clusterRelease, false, nil)
		w.boot(n)
		nodes = append(nodes, w.probe(n, fmt.Sprintf("ilm%d.example.com", i), fmt.Sprintf("10.0.1.1%d/24", i)))
	}
	if err := w.jobs.Start(context.Background(), nodes, "admin"); err != nil {
		t.Fatal(err)
	}
	j := w.wait()
	if got := nodeOf(j, "ilm3.example.com"); got.Step != v1alpha1.JoinStepSizing || got.Failure != ReasonPlatformNotSized {
		t.Errorf("third voting node %+v, want it failed at the sizing", got)
	}
	if a := w.appliance(); a.Spec.NodeNamed("ilm3.example.com") == nil {
		t.Error("the third voting node is not recorded; it joined before the sizing")
	}
}

// TestProbeAnswersNothingSecret: the probe returns the node's fingerprint and what it reports, never its code.
func TestProbeAnswersNothingSecret(t *testing.T) {
	w := newJoinWorld(t, joinedAppliance())
	n := newJoinNode(t, clusterRelease, false, nil)
	p, err := w.jobs.Probe(context.Background(), n.addr, n.display, n.fp)
	if err != nil {
		t.Fatal(err)
	}
	if p.Info.Release != clusterRelease || p.Info.Cpus != 4 || p.Info.Installed || len(p.Info.Disks) != 2 {
		t.Errorf("probe %+v", p)
	}
	if strings.Contains(fmt.Sprintf("%+v", p), n.display) {
		t.Error("the probe answers the setup code")
	}
}

// TestProbeRefusesAnotherArch: a node of another CPU architecture is refused when probed, naming the cluster's.
func TestProbeRefusesAnotherArch(t *testing.T) {
	w := newJoinWorld(t, joinedAppliance())
	n := newJoinNode(t, clusterRelease, false, nil)
	n.info.Arch = otherArch()
	_, err := w.jobs.Probe(context.Background(), n.addr, n.display, n.fp)
	wantReason(t, err, ReasonArchMismatch)
	var e *Error
	if !errors.As(err, &e) || e.Arch != goruntime.GOARCH {
		t.Errorf("error %v, want it to name the cluster's architecture %s", err, goruntime.GOARCH)
	}
	if w.jobs.signedIn(n.addr) != nil {
		t.Error("the sign-in at a refused node is kept")
	}
}

// otherArch is a CPU architecture the tests do not run on.
func otherArch() string {
	if goruntime.GOARCH == "amd64" {
		return "arm64"
	}
	return "amd64"
}

// codeRecorder counts the setup codes a node was sent.
func codeRecorder(codes *atomic.Int32) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/setup/code") {
				codes.Add(1)
			}
			next.ServeHTTP(rw, r)
		})
	}
}

// TestSetupCodeOnlyToConfirmedFingerprint: reading a node's fingerprint sends no setup code, and the code goes only
// over a connection pinned to the fingerprint the administrator confirmed.
func TestSetupCodeOnlyToConfirmedFingerprint(t *testing.T) {
	ctx := context.Background()
	w := newJoinWorld(t, joinedAppliance())
	var codes atomic.Int32
	n := newJoinNode(t, clusterRelease, false, codeRecorder(&codes))

	fp, err := w.jobs.Fingerprint(ctx, n.addr)
	if err != nil {
		t.Fatal(err)
	}
	if fp != n.fp {
		t.Errorf("fingerprint %s, want %s", fp, n.fp)
	}
	if codes.Load() != 0 {
		t.Fatal("reading the fingerprint sent the setup code")
	}

	// An impostor at the node's address presents another certificate: the code must not reach it.
	_, err = w.jobs.Probe(ctx, n.addr, n.display, strings.Repeat("AB:", 31)+"AB")
	wantReason(t, err, ReasonFingerprintChanged)
	_, err = w.jobs.Probe(ctx, n.addr, n.display, "")
	wantReason(t, err, ReasonFingerprintUnconfirmed)
	if _, err := NewFirstBoot().Open(ctx, n.addr, n.display, ""); err == nil {
		t.Error("a sign-in without a confirmed fingerprint opened")
	}
	if codes.Load() != 0 {
		t.Fatal("the setup code went to a node whose fingerprint was not confirmed")
	}

	if _, err := w.jobs.Probe(ctx, n.addr, n.display, fp); err != nil {
		t.Fatal(err)
	}
	if codes.Load() != 1 {
		t.Errorf("sent the code %d times over the pinned sign-in, want once", codes.Load())
	}
}

// TestFingerprintOfANodeNotInSetup: a service without a setup state, such as a cluster's console, and one that does
// not answer are refused before a fingerprint is read.
func TestFingerprintOfANodeNotInSetup(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		http.NotFound(rw, r)
	}))
	addr := strings.TrimPrefix(srv.URL, "https://")
	_, err := NewFirstBoot().Fingerprint(context.Background(), addr)
	wantReason(t, err, ReasonNodeNotFresh)
	srv.Close()
	_, err = NewFirstBoot().Fingerprint(context.Background(), addr)
	wantReason(t, err, ReasonNodeUnreachable)
}

// TestSetupCodeNotToAnotherCertificate: a node that presents another certificate than the one whose fingerprint was
// read, before the sign-in or on the sign-in's own connection, gets no setup code.
func TestSetupCodeNotToAnotherCertificate(t *testing.T) {
	ctx := context.Background()
	w := newJoinWorld(t, joinedAppliance())
	var codes atomic.Int32
	n := newJoinNode(t, clusterRelease, false, codeRecorder(&codes))
	fp, err := w.jobs.Fingerprint(ctx, n.addr)
	if err != nil {
		t.Fatal(err)
	}
	n.replaceCertificate()
	_, err = w.jobs.Probe(ctx, n.addr, n.display, fp)
	wantReason(t, err, ReasonFingerprintChanged)

	// The certificate read first matches the pin, and the sign-in's connection meets another.
	first, pin, err := setup.SelfSigned([]string{"127.0.0.1"})
	if err != nil {
		t.Fatal(err)
	}
	other, _, err := setup.SelfSigned([]string{"127.0.0.1"})
	if err != nil {
		t.Fatal(err)
	}
	var handshakes atomic.Int32
	addr := serveFirstBoot(t, &codes, func() *tls.Certificate {
		if handshakes.Add(1) == 1 {
			return &first
		}
		return &other
	})
	_, err = NewFirstBoot().Open(ctx, addr, "C", pin)
	wantReason(t, err, ReasonFingerprintChanged)
	if codes.Load() != 0 {
		t.Fatal("the setup code went to a node that presented another certificate")
	}
}

// TestCertificateWithoutNamesRefused: a service whose certificate names no address is not a first-boot service.
func TestCertificateWithoutNamesRefused(t *testing.T) {
	ctx := context.Background()
	unnamed, err := certs.SelfSigned("unnamed", nil, time.Now().Add(-time.Hour), time.Now().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	var codes atomic.Int32
	addr := serveFirstBoot(t, &codes, func() *tls.Certificate { return &unnamed })
	_, err = NewFirstBoot().Fingerprint(ctx, addr)
	wantReason(t, err, ReasonNodeNotFresh)
	_, err = NewFirstBoot().Open(ctx, addr, "C", setup.Fingerprint(unnamed.Certificate[0]))
	wantReason(t, err, ReasonNodeNotFresh)
	if codes.Load() != 0 {
		t.Fatal("the setup code went to a service whose certificate names no address")
	}
}

// serveFirstBoot serves a service that counts setup codes over TLS with the certificate cert returns per handshake.
func serveFirstBoot(t *testing.T, codes *atomic.Int32, cert func() *tls.Certificate) string {
	t.Helper()
	srv := httptest.NewUnstartedServer(codeRecorder(codes)(http.NotFoundHandler()))
	srv.Listener = tls.NewListener(srv.Listener, &tls.Config{
		GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) { return cert(), nil },
	})
	srv.Start()
	t.Cleanup(srv.Close)
	return srv.Listener.Addr().String()
}

func TestSameFingerprint(t *testing.T) {
	if !sameFingerprint("ab:CD:ef", "AB:cd:EF") || sameFingerprint("AB:CD", "AB:CE") || sameFingerprint("", "") {
		t.Error("fingerprints compared wrongly")
	}
}

// TestSetupSessionAnswers maps the answers of a first-boot service to the reasons of a refusal.
func TestSetupSessionAnswers(t *testing.T) {
	var info, join, code int
	var joinBody string
	srv := httptest.NewTLSServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		rw.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/setup/code"):
			rw.WriteHeader(code)
			_, _ = io.WriteString(rw, `{"csrfToken":"t","code":"unauthorized"}`)
		case strings.HasSuffix(r.URL.Path, "/setup/join/info"):
			rw.WriteHeader(info)
			_, _ = io.WriteString(rw, `{}`)
		case strings.HasSuffix(r.URL.Path, "/setup/join"):
			rw.WriteHeader(join)
			_, _ = io.WriteString(rw, joinBody)
		}
	}))
	t.Cleanup(srv.Close)
	addr := strings.TrimPrefix(srv.URL, "https://")
	ctx := context.Background()

	pin := setup.Fingerprint(srv.Certificate().Raw)
	code = http.StatusUnauthorized
	_, err := NewFirstBoot().Open(ctx, addr, "C", pin)
	wantReason(t, err, ReasonNodeNotFresh)
	code = http.StatusOK
	s, err := NewFirstBoot().Open(ctx, addr, "C", pin)
	if err != nil {
		t.Fatal(err)
	}
	for status, reason := range map[int]string{
		http.StatusUnauthorized: ReasonNodeBusy, http.StatusInternalServerError: ReasonNodeUnreachable,
	} {
		info = status
		_, err := s.Info(ctx)
		wantReason(t, err, reason)
	}
	for _, tc := range []struct {
		status int
		body   string
		reason string
	}{
		{http.StatusAccepted, "", ""},
		{http.StatusNotFound, "", ReasonNodeTooOld},
		{http.StatusUnauthorized, `{"code":"invalid_code"}`, ReasonInvalidCode},
		{http.StatusConflict, "", ReasonNodeNotFresh},
		{http.StatusBadRequest, `{"code":"invalid"}`, ReasonFailed},
		{http.StatusBadGateway, "", ReasonNodeUnreachable},
	} {
		join, joinBody = tc.status, tc.body
		wantReason(t, s.Join(ctx, "C", []byte("config")), tc.reason)
	}
	if got := withSetupPort("192.0.2.50"); got != "192.0.2.50:"+setup.Port {
		t.Errorf("setup address %s", got)
	}
}

// TestJoinSurvivesALostAnswer: a node that took its configuration but whose answer was lost is waited for, not
// failed, so that it never joins outside the spec.
func TestJoinSurvivesALostAnswer(t *testing.T) {
	w := newJoinWorld(t, joinedAppliance())
	n := newJoinNode(t, clusterRelease, false, func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
			if !strings.HasSuffix(r.URL.Path, "/setup/join") {
				next.ServeHTTP(rw, r)
				return
			}
			next.ServeHTTP(httptest.NewRecorder(), r)
			conn, _, err := http.NewResponseController(rw).Hijack()
			if err == nil {
				_ = conn.Close()
			}
		})
	})
	w.boot(n)
	if err := w.jobs.Start(context.Background(), []NewNode{w.probe(n, "ilm2.example.com", "10.0.1.12/24")}, "admin"); err != nil {
		t.Fatal(err)
	}
	if got := w.wait().Nodes[0]; got.Step != v1alpha1.JoinStepDone || got.Failure != "" {
		t.Errorf("node %+v, want it joined", got)
	}
	if w.appliance().Spec.NodeNamed("ilm2.example.com") == nil {
		t.Error("the node joined outside the spec")
	}
}

// withoutVolumeEncryption serves the join info of a first-boot service that does not add the encryption of the
// node's volumes, as one of a release before it did.
func withoutVolumeEncryption(next http.Handler) http.Handler {
	return http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/join/info") {
			next.ServeHTTP(rw, r)
			return
		}
		rec := httptest.NewRecorder()
		next.ServeHTTP(rec, r)
		var info map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &info); err != nil {
			http.Error(rw, err.Error(), http.StatusInternalServerError)
			return
		}
		delete(info, "encryptsVolumes")
		rw.Header().Set("Content-Type", "application/json")
		rw.WriteHeader(rec.Code)
		_ = json.NewEncoder(rw).Encode(info)
	})
}

// recordingSession is a sign-in that records the configurations sent.
type recordingSession struct{ joins int }

func (*recordingSession) Info(context.Context) (setupapi.JoinInfo, error) {
	return setupapi.JoinInfo{EncryptsVolumes: new(true)}, nil
}
func (s *recordingSession) Join(context.Context, string, []byte) error {
	s.joins++
	return nil
}

// TestRunningAdditionKeepsItsPins: a probe during an addition never replaces a node's pinned sign-in, and a node is
// sent nothing over a sign-in pinned to another fingerprint than the confirmed one.
func TestRunningAdditionKeepsItsPins(t *testing.T) {
	w := newJoinWorld(t, joinedAppliance())
	pinned := &signIn{session: &recordingSession{}, fingerprint: "AA:BB", code: "C"}
	w.jobs.keep("192.0.2.50", pinned)
	if !w.jobs.begin() {
		t.Fatal("an addition runs")
	}
	w.jobs.keep("192.0.2.50", &signIn{session: &recordingSession{}, fingerprint: "CC:DD", code: "C"})
	if got := w.jobs.signedIn("192.0.2.50"); got != pinned {
		t.Errorf("sign-in %+v replaced while the addition runs", got)
	}

	other := &recordingSession{}
	w.jobs.signIns["192.0.2.50"] = &signIn{session: other, fingerprint: "CC:DD", code: "C"}
	n := &v1alpha1.JoiningNode{HostName: "ilm2.example.com", SetupAddress: "192.0.2.50", Fingerprint: "AA:BB", Role: v1alpha1.NodeRoleVoting}
	err := w.jobs.configure(context.Background(), &v1alpha1.NodeJoin{Nodes: []v1alpha1.JoiningNode{*n}}, n)
	wantReason(t, err, ReasonFingerprintChanged)
	if other.joins != 0 || n.SentAt != nil {
		t.Error("the configuration went over a sign-in pinned to another fingerprint")
	}
}

// TestJoinInputResolvesTheExternalName: a joining node takes the hosts entry the running nodes resolve the external
// name of the endpoint with, so that it reaches the cluster where DNS does not know the name.
func TestJoinInputResolvesTheExternalName(t *testing.T) {
	w := newJoinWorld(t, joinedAppliance())
	local := w.talos.local.fakeNode
	local.docs = append(local.docs, staticHost(v1alpha1.ClusterAddress{External: "cluster.example.com", ExternalAddress: "192.0.2.50"}))
	facts, err := w.jobs.facts(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	in, err := joinInput(&v1alpha1.JoiningNode{HostName: "ilm2.example.com", Role: v1alpha1.NodeRoleVoting}, facts, setupapi.JoinInfo{}, w.appliance())
	if err != nil {
		t.Fatal(err)
	}
	if h := in.StaticHosts; len(h) != 1 || h[0].MetaName != "192.0.2.50" || !slices.Equal(h[0].Hostnames, []string{"cluster.example.com"}) {
		t.Errorf("hosts entries %v, want cluster.example.com at 192.0.2.50", h)
	}
}

// TestJoinInputDataDisk: a node takes the disk it reports for the data volume, unless that is its system disk.
func TestJoinInputDataDisk(t *testing.T) {
	w := newJoinWorld(t, joinedAppliance())
	facts, err := w.jobs.facts(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	sys, data := "sys", "ilm-data"
	for name, tt := range map[string]struct {
		disks []setupapi.JoinDisk
		want  string
	}{
		"dedicated":   {[]setupapi.JoinDisk{{Id: &sys, System: true}, {Id: &data, Data: true}}, data},
		"system disk": {[]setupapi.JoinDisk{{Id: &sys, System: true, Data: true}}, ""},
	} {
		in, err := joinInput(&v1alpha1.JoiningNode{HostName: "ilm2.example.com", Role: v1alpha1.NodeRoleVoting}, facts, setupapi.JoinInfo{Disks: tt.disks}, w.appliance())
		if err != nil || in.DataDisk != tt.want {
			t.Errorf("%s: data disk %q, %v, want %q", name, in.DataDisk, err, tt.want)
		}
	}
}

// releaseSession is a sign-in at a node of the cluster's release with a DHCP address that records the configuration.
type releaseSession struct{ config []byte }

func (*releaseSession) Info(context.Context) (setupapi.JoinInfo, error) {
	address := "10.0.1.12/24"
	return setupapi.JoinInfo{Release: clusterRelease, EncryptsVolumes: new(true), Network: setupapi.DhcpSettings{Address: &address}}, nil
}
func (s *releaseSession) Join(_ context.Context, _ string, config []byte) error {
	s.config = config
	return nil
}

// TestJoinConfigCarriesTheNodeEnvironment: a joining node gets the Appliance's proxy, with its DHCP address and the
// voting node's in the no-proxy list, and the trusted CA certificates and registry credentials the running nodes get.
func TestJoinConfigCarriesTheNodeEnvironment(t *testing.T) {
	a := joinedAppliance()
	a.Spec.Proxy = &v1alpha1.ProxySpec{HTTPS: "http://proxy.example.com:3128"}
	w := newJoinWorld(t, a)
	creds := nodeconfig.Secrets{TrustedRoots: string(joinCA), Registries: []nodeconfig.RegistryAuth{{Host: "registry.example.com", Username: "pull", Password: "secret"}}}
	w.jobs.deps.Secrets = func(context.Context, *v1alpha1.Appliance) (nodeconfig.Secrets, error) { return creds, nil }
	n := &v1alpha1.JoiningNode{HostName: "ilm2.example.com", Role: v1alpha1.NodeRoleWorker}
	out, err := w.jobs.joinConfig(context.Background(), n, &signIn{session: &releaseSession{}})
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := configloader.NewFromBytes(out)
	if err != nil {
		t.Fatal(err)
	}
	var env map[string]string
	var roots, auths int
	for _, doc := range cfg.Documents() {
		switch d := doc.(type) {
		case *runtime.EnvironmentV1Alpha1:
			env = d.EnvironmentVariables
		case *security.TrustedRootsConfigV1Alpha1:
			roots++
		case *cri.RegistryAuthConfigV1Alpha1:
			if d.MetaName == "registry.example.com" && d.RegistryPassword == "secret" {
				auths++
			}
		}
	}
	if env["HTTPS_PROXY"] != "http://proxy.example.com:3128" || env["NO_PROXY"] != nodeconfig.NoProxy("10.0.1.12", nodeIP) {
		t.Errorf("environment %v, want the proxy with the node's DHCP address and the voting node's in the no-proxy list", env)
	}
	if roots != 1 || auths != 1 {
		t.Errorf("%d trusted roots and %d registry credentials, want one each", roots, auths)
	}
}

// TestAdditionForgetsOnlyItsSignIns: the end of an addition forgets the sign-ins of its nodes and keeps that of a
// node probed meanwhile, whose setup session stays open.
func TestAdditionForgetsOnlyItsSignIns(t *testing.T) {
	w := newJoinWorld(t, joinedAppliance())
	probed := &signIn{session: &recordingSession{}, fingerprint: "CC:DD", code: "B"}
	w.jobs.keep("192.0.2.50", &signIn{session: &recordingSession{}, fingerprint: "AA:BB", code: "A"})
	w.jobs.keep("192.0.2.51", probed)
	if !w.jobs.begin() {
		t.Fatal("an addition runs")
	}
	join := &v1alpha1.NodeJoin{Nodes: []v1alpha1.JoiningNode{{HostName: "ilm2.example.com", SetupAddress: "192.0.2.50", Step: v1alpha1.JoinStepDone}}}
	w.jobs.run(context.Background(), join, func() {})

	if got := w.jobs.signedIn("192.0.2.50"); got != nil {
		t.Errorf("sign-in %+v of the added node kept", got)
	}
	if got := w.jobs.signedIn("192.0.2.51"); got != probed {
		t.Errorf("sign-in of the probed node %+v, want it kept", got)
	}
}

// TestIdleSignInsAreForgotten: a sign-in left unused for longer than a setup session stays open is forgotten with its
// code, once no addition runs.
func TestIdleSignInsAreForgotten(t *testing.T) {
	w := newJoinWorld(t, joinedAppliance())
	now := time.Now()
	w.jobs.deps.Now = func() time.Time { return now }
	w.jobs.keep("192.0.2.50", &signIn{session: &recordingSession{}, fingerprint: "AA:BB", code: "A"})
	w.jobs.keep("192.0.2.51", &signIn{session: &recordingSession{}, fingerprint: "CC:DD", code: "B"})
	now = now.Add(auth.IdleTimeout)
	w.jobs.signedIn("192.0.2.51")
	now = now.Add(time.Minute)

	if !w.jobs.begin() {
		t.Fatal("an addition runs")
	}
	w.jobs.forgetIdle()
	if w.jobs.signIns["192.0.2.50"] == nil {
		t.Error("an idle sign-in was forgotten while an addition runs")
	}
	w.jobs.end()
	w.jobs.forgetIdle()
	if got := w.jobs.signIns["192.0.2.50"]; got != nil {
		t.Errorf("idle sign-in %+v kept", got)
	}
	if w.jobs.signIns["192.0.2.51"] == nil {
		t.Error("a sign-in used since was forgotten")
	}
}

// trustBundleOf returns a PEM bundle of copies of joinCA no larger than size.
func trustBundleOf(size int) string {
	var b strings.Builder
	for b.Len()+len(joinCA) <= size {
		b.Write(joinCA)
	}
	return b.String()
}

// TestLargestTrustBundleJoins: a configuration with the largest trust bundle the appliance keeps and registry
// credentials is sent, and the node's first-boot service takes it.
func TestLargestTrustBundleJoins(t *testing.T) {
	ctx := context.Background()
	w := newJoinWorld(t, joinedAppliance())
	creds := nodeconfig.Secrets{TrustedRoots: trustBundleOf(certs.MaxTrustBundle)}
	for i := range 8 {
		creds.Registries = append(creds.Registries, nodeconfig.RegistryAuth{
			Host: fmt.Sprintf("registry%d.example.com", i), Username: "pull", Password: strings.Repeat("p", 4<<10),
		})
	}
	w.jobs.deps.Secrets = func(context.Context, *v1alpha1.Appliance) (nodeconfig.Secrets, error) { return creds, nil }
	n := newJoinNode(t, clusterRelease, false, nil)
	session, err := NewFirstBoot().Open(ctx, n.addr, n.display, n.fp)
	if err != nil {
		t.Fatal(err)
	}
	joining := &v1alpha1.JoiningNode{HostName: "ilm2.example.com", Role: v1alpha1.NodeRoleVoting}
	config, err := w.jobs.joinConfig(ctx, joining, &signIn{session: session})
	if err != nil {
		t.Fatal(err)
	}
	if err := checkJoinSize(n.display, config); err != nil {
		t.Fatalf("the configuration with the largest trust bundle was refused: %v", err)
	}
	if err := session.Join(ctx, n.display, config); err != nil {
		t.Fatalf("the node refused the configuration with the largest trust bundle: %v", err)
	}
	if len(n.applied) != 1 {
		t.Error("the node did not apply the configuration")
	}
}

// TestOversizedConfigNotSent: a configuration larger than a first-boot service takes fails the node at configure
// before anything is sent: the code went only with the probe, and the node still waits in setup.
func TestOversizedConfigNotSent(t *testing.T) {
	ctx := context.Background()
	w := newJoinWorld(t, joinedAppliance())
	creds := nodeconfig.Secrets{TrustedRoots: trustBundleOf(setup.MaxJoinBody)}
	w.jobs.deps.Secrets = func(context.Context, *v1alpha1.Appliance) (nodeconfig.Secrets, error) { return creds, nil }
	var codes, joins atomic.Int32
	n := newJoinNode(t, clusterRelease, false, func(next http.Handler) http.Handler {
		return codeRecorder(&codes)(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/setup/join") {
				joins.Add(1)
			}
			next.ServeHTTP(rw, r)
		}))
	})
	if err := w.jobs.Start(ctx, []NewNode{w.probe(n, "ilm2.example.com", "10.0.1.12/24")}, "admin"); err != nil {
		t.Fatal(err)
	}
	got := nodeOf(w.wait(), "ilm2.example.com")
	if got.Failure != ReasonConfigTooLarge || got.Step != v1alpha1.JoinStepConfigure || got.SentAt != nil {
		t.Errorf("node %+v, want it failed at configure with %s and nothing sent", got, ReasonConfigTooLarge)
	}
	if joins.Load() != 0 || len(n.applied) != 0 {
		t.Error("the oversized configuration reached the node")
	}
	if codes.Load() != 1 {
		t.Errorf("sent the setup code %d times, want once with the probe", codes.Load())
	}
	if len(w.appliance().Spec.Cluster.Nodes) != 1 {
		t.Errorf("spec nodes %+v, want the node not added", w.appliance().Spec.Cluster.Nodes)
	}
	if _, err := NewFirstBoot().Fingerprint(ctx, n.addr); err != nil {
		t.Errorf("the node no longer waits in setup: %v", err)
	}
}
