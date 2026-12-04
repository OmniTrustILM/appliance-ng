package cluster

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"net/url"
	"slices"
	"sync"
	"testing"
	"time"

	otilm "github.com/OmniTrustILM/operator/api/v1alpha1"
	configdoc "github.com/siderolabs/talos/pkg/machinery/config/config"
	"github.com/siderolabs/talos/pkg/machinery/config/types/k8s"
	"github.com/siderolabs/talos/pkg/machinery/config/types/meta"
	"github.com/siderolabs/talos/pkg/machinery/config/types/network"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/OmniTrustILM/appliance-ng/api/v1alpha1"
	"github.com/OmniTrustILM/appliance-ng/internal/backup"
	"github.com/OmniTrustILM/appliance-ng/internal/talos"
)

const (
	nodeIP   = "10.0.1.11"
	virtual  = "10.0.1.100"
	console  = "10.0.1.101"
	external = "cluster.example.com"
)

// fakeNode is the Talos API of one node: its machine configuration documents and its network.
type fakeNode struct {
	talos.Node
	mu      sync.Mutex
	docs    []configdoc.Document
	link    string
	prefix  netip.Prefix
	applies int
	// onApply runs before each change of the documents, onApplied after it.
	onApply, onApplied func()
}

func (n *fakeNode) Documents(_ context.Context, kinds ...string) ([]configdoc.Document, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	var out []configdoc.Document
	for _, d := range n.docs {
		if slices.Contains(kinds, d.Kind()) {
			out = append(out, d)
		}
	}
	return out, nil
}

func (n *fakeNode) ReplaceDocuments(_ context.Context, docs []configdoc.Document, remove []string) error {
	if n.onApply != nil {
		n.onApply()
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	n.applies++
	next := slices.DeleteFunc(slices.Clone(n.docs), func(d configdoc.Document) bool {
		id := talos.DocumentID(d)
		return slices.Contains(remove, id) || slices.ContainsFunc(docs, func(r configdoc.Document) bool { return talos.DocumentID(r) == id })
	})
	n.docs = append(next, docs...)
	if n.onApplied != nil {
		go n.onApplied()
	}
	return nil
}

func (n *fakeNode) Network(_ context.Context, addr netip.Addr) (talos.Network, error) {
	if addr != n.prefix.Addr() {
		return talos.Network{}, nil
	}
	return talos.Network{Link: n.link, Address: n.prefix}, nil
}

func (n *fakeNode) find(kind string) configdoc.Document {
	n.mu.Lock()
	defer n.mu.Unlock()
	for _, d := range n.docs {
		if d.Kind() == kind {
			return d
		}
	}
	return nil
}

func (n *fakeNode) endpoint() string {
	return n.find(k8s.KubeClusterConfig).(*k8s.KubeClusterConfigV1Alpha1).ClusterEndpoint().String()
}

func (n *fakeNode) sans() []string {
	return n.find(k8s.KubeAPIServerConfig).(*k8s.KubeAPIServerConfigV1Alpha1).CertSANs()
}

type fakeCluster struct {
	talos.Cluster
	nodes map[string]*fakeNode
}

func (c *fakeCluster) Node(name string) talos.Node { return c.nodes[name] }

// newFakeNode runs the configuration of a first node at nodeIP whose endpoint is host.
func newFakeNode(t *testing.T, host string, sans ...string) *fakeNode {
	t.Helper()
	cluster := k8s.NewKubeClusterConfigV1Alpha1()
	u, err := url.Parse("https://" + host + ":6443")
	if err != nil {
		t.Fatal(err)
	}
	cluster.ClusterEndpointConfig = meta.URL{URL: u}
	apiServer := k8s.NewKubeAPIServerConfigV1Alpha1()
	apiServer.PodCertExtraSANs = sans
	issuer := k8s.NewKubeServiceAccountConfigV1Alpha1()
	issuer.ServiceIssuer.IssuerURL = meta.URL{URL: &url.URL{Scheme: "https", Host: nodeIP + ":6443"}}
	return &fakeNode{
		docs: []configdoc.Document{cluster, apiServer, issuer}, link: "enp0s17",
		prefix: netip.MustParsePrefix(nodeIP + "/24"),
	}
}

type fakeAdmission struct {
	err  error
	held bool
}

func (a *fakeAdmission) Hold() (func(), error) {
	if a.err != nil {
		return nil, a.err
	}
	a.held = true
	return func() { a.held = false }, nil
}

func newScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	if err := v1alpha1.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	if err := otilm.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	return s
}

func newAppliance(setup string) *v1alpha1.Appliance {
	return &v1alpha1.Appliance{
		ObjectMeta: metav1.ObjectMeta{Name: v1alpha1.ApplianceName},
		Spec: v1alpha1.ApplianceSpec{
			Cluster:  v1alpha1.ClusterSpec{Nodes: []v1alpha1.ClusterNode{{HostName: "ilm.example.com", Address: nodeIP + "/24", Role: v1alpha1.NodeRoleVoting}}},
			Platform: &v1alpha1.PlatformSpec{HostName: "pki.example.com"},
		},
		Status: v1alpha1.ApplianceStatus{Setup: setup},
	}
}

func kubeNode() *corev1.Node {
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "ilm", Labels: map[string]string{"node-role.kubernetes.io/control-plane": ""}},
		Status:     corev1.NodeStatus{Addresses: []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: nodeIP}}},
	}
}

// announcement is the Lease Cilium takes for announcing the API servers' Service, held by holder.
func announcement(holder string, renewed time.Time) *coordinationv1.Lease {
	return serviceAnnouncement("kube-system", holder, renewed)
}

// consoleAnnouncement is the Lease Cilium takes for announcing the console's Service, held by holder.
func consoleAnnouncement(holder string, renewed time.Time) *coordinationv1.Lease {
	return serviceAnnouncement("appliance-system", holder, renewed)
}

func serviceAnnouncement(namespace, holder string, renewed time.Time) *coordinationv1.Lease {
	duration := int32(15)
	renew := metav1.NewMicroTime(renewed)
	return &coordinationv1.Lease{
		ObjectMeta: metav1.ObjectMeta{Namespace: "kube-system", Name: "cilium-l2announce-" + namespace + "-" + AddressName},
		Spec:       coordinationv1.LeaseSpec{HolderIdentity: &holder, LeaseDurationSeconds: &duration, RenewTime: &renew},
	}
}

type harness struct {
	t     *testing.T
	c     client.Client
	node  *fakeNode
	adm   *fakeAdmission
	jobs  *Addresses
	mu    sync.Mutex
	dials []string
}

func newHarness(t *testing.T, a *v1alpha1.Appliance, node *fakeNode, objs ...client.Object) *harness {
	t.Helper()
	c := fake.NewClientBuilder().WithScheme(newScheme(t)).WithStatusSubresource(&v1alpha1.Appliance{}).
		WithObjects(append([]client.Object{a, kubeNode()}, objs...)...).Build()
	h := &harness{t: t, c: c, node: node, adm: &fakeAdmission{}}
	h.jobs = NewAddresses(AddressDeps{
		Client:    c,
		Admission: h.adm,
		Nodes: func(context.Context) (talos.Cluster, error) {
			return &fakeCluster{nodes: map[string]*fakeNode{"ilm": node}}, nil
		},
		Dial: func(_ context.Context, address string) error {
			h.mu.Lock()
			defer h.mu.Unlock()
			h.dials = append(h.dials, address)
			return nil
		},
		Log:          slog.New(slog.NewTextHandler(io.Discard, nil)),
		Poll:         time.Millisecond,
		ReachTimeout: 5 * time.Second,
		ReadyTimeout: 5 * time.Second,
	})
	return h
}

// rendersAPIServer makes node's apply do what Talos and the kubelet do: the mirror pod of its API server, named for
// the Kubernetes node name, comes back with another config hash and gets ready a moment later.
func (h *harness) rendersAPIServer(node *fakeNode, name string) {
	node.onApplied = func() {
		time.Sleep(20 * time.Millisecond)
		ctx := context.Background()
		p := &corev1.Pod{}
		key := client.ObjectKey{Namespace: "kube-system", Name: "kube-apiserver-" + name}
		switch err := h.c.Get(ctx, key, p); {
		case apierrors.IsNotFound(err):
			p = &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: key.Namespace, Name: key.Name}}
			if err := h.c.Create(ctx, p); err != nil {
				h.t.Error(err)
				return
			}
		case err != nil:
			h.t.Error(err)
			return
		}
		p.Annotations = map[string]string{"kubernetes.io/config.hash": fmt.Sprintf("rendered-%d", time.Now().UnixNano())}
		if err := h.c.Update(ctx, p); err != nil {
			h.t.Error(err)
			return
		}
		time.Sleep(20 * time.Millisecond)
		p.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
		if err := h.c.Status().Update(ctx, p); err != nil {
			h.t.Error(err)
		}
	}
}

func (h *harness) appliance() *v1alpha1.Appliance {
	h.t.Helper()
	a := &v1alpha1.Appliance{}
	if err := h.c.Get(context.Background(), client.ObjectKey{Name: v1alpha1.ApplianceName}, a); err != nil {
		h.t.Fatal(err)
	}
	return a
}

// reportReady does what the Appliance reconciler does after the API servers restarted: it reports the conditions
// the change rechecks as true again, until ctx ends.
func (h *harness) reportReady(ctx context.Context) {
	go func() {
		for ctx.Err() == nil {
			_ = retry.RetryOnConflict(retry.DefaultRetry, func() error {
				a := &v1alpha1.Appliance{}
				if err := h.c.Get(ctx, client.ObjectKey{Name: v1alpha1.ApplianceName}, a); err != nil {
					return err
				}
				for _, ct := range []string{v1alpha1.ConditionAddonsReady, v1alpha1.ConditionPlatformReady} {
					apimeta.SetStatusCondition(&a.Status.Conditions, metav1.Condition{Type: ct, Status: metav1.ConditionTrue, Reason: "Ready"})
				}
				return h.c.Status().Update(ctx, a)
			})
			time.Sleep(2 * time.Millisecond)
		}
	}()
}

// change starts a change to address and waits for it to end.
func (h *harness) change(address v1alpha1.ClusterAddress) *v1alpha1.AddressChange {
	h.t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h.reportReady(ctx)
	if err := h.jobs.Start(ctx, address, "admin"); err != nil {
		h.t.Fatalf("Start: %v", err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if ch := h.appliance().Status.Cluster.AddressChange; ch != nil && !ch.Running() && !h.jobs.busy() {
			return ch
		}
		time.Sleep(5 * time.Millisecond)
	}
	h.t.Fatal("the address change did not end")
	return nil
}

func (h *harness) object(apiVersion, kind, namespace, name string) (*unstructured.Unstructured, bool) {
	h.t.Helper()
	u := &unstructured.Unstructured{}
	u.SetAPIVersion(apiVersion)
	u.SetKind(kind)
	err := h.c.Get(context.Background(), client.ObjectKey{Namespace: namespace, Name: name}, u)
	if client.IgnoreNotFound(err) != nil {
		h.t.Fatal(err)
	}
	return u, err == nil
}

func (h *harness) service(namespace string) (*corev1.Service, bool) {
	h.t.Helper()
	svc := &corev1.Service{}
	err := h.c.Get(context.Background(), client.ObjectKey{Namespace: namespace, Name: AddressName}, svc)
	if client.IgnoreNotFound(err) != nil {
		h.t.Fatal(err)
	}
	return svc, err == nil
}

func servicePorts(svc *corev1.Service) []int32 {
	var ports []int32
	for _, p := range svc.Spec.Ports {
		ports = append(ports, p.Port)
	}
	return ports
}

// sharedNamespaces are the namespaces of the two Services that share the virtual address.
var sharedNamespaces = []string{"traefik", "kube-system"}

// addressNamespaces are the namespaces of every Service of the virtual and the console address.
var addressNamespaces = []string{"traefik", "kube-system", "appliance-system"}

func (h *harness) wantCiliumObjects(want bool) {
	h.t.Helper()
	if _, ok := h.object("cilium.io/v2", "CiliumLoadBalancerIPPool", "", AddressName); ok != want {
		h.t.Errorf("IP pool present = %v, want %v", ok, want)
	}
	if _, ok := h.object("cilium.io/v2alpha1", "CiliumL2AnnouncementPolicy", "", AddressName); ok != want {
		h.t.Errorf("announcement policy present = %v, want %v", ok, want)
	}
	for _, ns := range addressNamespaces {
		if _, ok := h.service(ns); ok != want {
			h.t.Errorf("Service %s/%s present = %v, want %v", ns, AddressName, ok, want)
		}
	}
}

func TestSetVirtualAddress(t *testing.T) {
	node := newFakeNode(t, nodeIP, nodeIP)
	h := newHarness(t, newAppliance(v1alpha1.SetupComplete), node, announcement("ilm", time.Now()), consoleAnnouncement("ilm", time.Now()))
	h.rendersAPIServer(node, "ilm")
	node.onApply = func() {
		// The endpoint moves only once both addresses are announced and answer.
		if _, ok := h.object("cilium.io/v2", "CiliumLoadBalancerIPPool", "", AddressName); !ok {
			t.Error("the endpoint changed before the IP pool was created")
		}
		h.mu.Lock()
		defer h.mu.Unlock()
		if !slices.Contains(h.dials, virtual+":6443") || !slices.Contains(h.dials, console+":8443") {
			t.Errorf("the endpoint changed before the addresses answered: dialled %v", h.dials)
		}
	}

	ch := h.change(v1alpha1.ClusterAddress{Virtual: virtual, Console: console})

	if ch.Step != v1alpha1.AddressStepDone || ch.Failure != "" || ch.StartedBy != "admin" {
		t.Errorf("change %+v, want done by admin", ch)
	}
	a := h.appliance()
	if a.Spec.Cluster.Address.Virtual != virtual || a.Status.Cluster.AddressInUse() != virtual {
		t.Errorf("address %+v, in use %q, want %s", a.Spec.Cluster.Address, a.Status.Cluster.AddressInUse(), virtual)
	}
	if a.Status.Cluster.AddressHolder != "ilm.example.com" || a.Status.Cluster.ConsoleAddressHolder != "ilm.example.com" {
		t.Errorf("address holders %q and %q, want the host name of the node holding the leases", a.Status.Cluster.AddressHolder, a.Status.Cluster.ConsoleAddressHolder)
	}
	pool, _ := h.object("cilium.io/v2", "CiliumLoadBalancerIPPool", "", AddressName)
	blocks, _, _ := unstructured.NestedSlice(pool.Object, "spec", "blocks")
	if len(blocks) != 2 || blocks[0].(map[string]any)["start"] != virtual || blocks[0].(map[string]any)["stop"] != virtual ||
		blocks[1].(map[string]any)["start"] != console || blocks[1].(map[string]any)["stop"] != console {
		t.Errorf("pool blocks %v, want the virtual and the console address", blocks)
	}
	policy, _ := h.object("cilium.io/v2alpha1", "CiliumL2AnnouncementPolicy", "", AddressName)
	if ifaces, _, _ := unstructured.NestedStringSlice(policy.Object, "spec", "interfaces"); !slices.Equal(ifaces, []string{"^enp0s17$"}) {
		t.Errorf("policy interfaces %v, want the voting node's segment link", ifaces)
	}
	if exprs, _, _ := unstructured.NestedSlice(policy.Object, "spec", "nodeSelector", "matchExpressions"); len(exprs) != 1 ||
		exprs[0].(map[string]any)["key"] != "node-role.kubernetes.io/control-plane" {
		t.Errorf("policy node selector %v, want the control-plane nodes", exprs)
	}
	wantPorts := map[string][]int32{"traefik": {80, 443}, "kube-system": {6443}}
	for _, ns := range sharedNamespaces {
		svc, _ := h.service(ns)
		if svc.Spec.Type != corev1.ServiceTypeLoadBalancer || !slices.Equal(servicePorts(svc), wantPorts[ns]) ||
			svc.Spec.ExternalTrafficPolicy != corev1.ServiceExternalTrafficPolicyCluster ||
			svc.Annotations["lbipam.cilium.io/ips"] != virtual || svc.Annotations["lbipam.cilium.io/sharing-key"] != AddressName ||
			svc.Annotations["lbipam.cilium.io/sharing-cross-namespace"] != "*" {
			t.Errorf("Service %s: %+v %v, want a LoadBalancer on %v sharing the address", ns, svc.Spec, svc.Annotations, wantPorts[ns])
		}
	}
	consoleSvc, _ := h.service("appliance-system")
	if consoleSvc.Spec.Type != corev1.ServiceTypeLoadBalancer || !slices.Equal(servicePorts(consoleSvc), []int32{8443}) ||
		consoleSvc.Spec.ExternalTrafficPolicy != corev1.ServiceExternalTrafficPolicyLocal || consoleSvc.Spec.HealthCheckNodePort != 0 ||
		consoleSvc.Annotations["lbipam.cilium.io/ips"] != console {
		t.Errorf("console Service: %+v %v, want a local LoadBalancer on %s", consoleSvc.Spec, consoleSvc.Annotations, console)
	}
	if apiServer, _ := h.service("kube-system"); apiServer.Spec.Selector["component"] != "kube-apiserver" {
		t.Errorf("API server Service selector %v, want the static API server pods", apiServer.Spec.Selector)
	}
	if got := node.endpoint(); got != "https://"+virtual+":6443" {
		t.Errorf("endpoint %s, want the virtual address", got)
	}
	if got := node.sans(); !slices.Equal(got, []string{nodeIP, virtual}) {
		t.Errorf("certificate SANs %v, want the node address kept and the virtual address added, not the console's", got)
	}
	if node.applies != 1 || node.find(network.StaticHostKind) != nil {
		t.Errorf("%d applies, static host %v, want one apply and no static host entry", node.applies, node.find(network.StaticHostKind))
	}
	if issuer := node.find(k8s.KubeServiceAccountConfig).(*k8s.KubeServiceAccountConfigV1Alpha1); issuer.IssuerURL() != "https://"+nodeIP+":6443" {
		t.Errorf("service-account issuer %s changed", issuer.IssuerURL())
	}
	for _, d := range node.docs {
		if d.Kind() == network.Layer2VIPKind {
			t.Error("the change added a Talos Layer2VIPConfig")
		}
	}
	if h.adm.held {
		t.Error("the change kept the admission after its end")
	}
}

func TestSetExternalName(t *testing.T) {
	node := newFakeNode(t, nodeIP)
	h := newHarness(t, newAppliance(v1alpha1.SetupComplete), node)
	h.rendersAPIServer(node, "ilm")

	ch := h.change(v1alpha1.ClusterAddress{External: external, ExternalAddress: "10.0.1.50"})

	if ch.Step != v1alpha1.AddressStepDone {
		t.Fatalf("change %+v, want done", ch)
	}
	h.wantCiliumObjects(false)
	if len(h.dials) != 0 {
		t.Errorf("dialled %v, want no wait for an announced address", h.dials)
	}
	if got := node.endpoint(); got != "https://"+external+":6443" {
		t.Errorf("endpoint %s, want the external name", got)
	}
	if got := node.sans(); !slices.Equal(got, []string{external}) {
		t.Errorf("certificate SANs %v, want the external name", got)
	}
	host, _ := node.find(network.StaticHostKind).(*network.StaticHostConfigV1Alpha1)
	if host == nil || host.IP() != "10.0.1.50" || !slices.Equal(host.Aliases(), []string{external}) {
		t.Errorf("static host %+v, want the name at the address the administrator gave", host)
	}
	if got := h.appliance().Status.Cluster.AddressInUse(); got != external {
		t.Errorf("address in use %q, want %s", got, external)
	}

	h.change(v1alpha1.ClusterAddress{External: external})
	if node.find(network.StaticHostKind) != nil {
		t.Error("the static host entry stayed without an address for the name")
	}

	// A later change that fails keeps the name in use, the last address a change applied.
	h.jobs.deps.ReachTimeout = 20 * time.Millisecond
	h.jobs.deps.Dial = func(context.Context, string) error { return errors.New("connection refused") }
	if ch := h.change(v1alpha1.ClusterAddress{Virtual: virtual, Console: console}); ch.Failure == "" {
		t.Fatalf("change %+v, want it failed", ch)
	}
	if got := h.appliance().Status.Cluster.AddressInUse(); got != external {
		t.Errorf("address in use %q after a failed change, want %s", got, external)
	}
}

func TestSwitchAddressKind(t *testing.T) {
	node := newFakeNode(t, nodeIP, nodeIP)
	h := newHarness(t, newAppliance(v1alpha1.SetupComplete), node, announcement("ilm", time.Now()), consoleAnnouncement("ilm", time.Now()))
	h.change(v1alpha1.ClusterAddress{Virtual: virtual, Console: console})

	h.change(v1alpha1.ClusterAddress{External: external, ExternalAddress: "10.0.1.50"})
	h.wantCiliumObjects(false)
	if got := node.sans(); !slices.Equal(got, []string{nodeIP, external}) {
		t.Errorf("certificate SANs %v, want the virtual address replaced by the name", got)
	}
	if st := h.appliance().Status.Cluster; st.AddressHolder != "" || st.ConsoleAddressHolder != "" {
		t.Errorf("address holders %q and %q, want none without a virtual address", st.AddressHolder, st.ConsoleAddressHolder)
	}

	h.change(v1alpha1.ClusterAddress{Virtual: virtual, Console: console})
	h.wantCiliumObjects(true)
	if node.find(network.StaticHostKind) != nil {
		t.Error("the static host entry of the name stayed after the switch")
	}
	if got := node.sans(); !slices.Equal(got, []string{nodeIP, virtual}) {
		t.Errorf("certificate SANs %v, want the name replaced by the virtual address", got)
	}
	if got := node.endpoint(); got != "https://"+virtual+":6443" {
		t.Errorf("endpoint %s, want the virtual address", got)
	}
}

func TestAddressRefusedBeforeBootstrap(t *testing.T) {
	update := newAppliance(v1alpha1.SetupComplete)
	update.Status.Update = &v1alpha1.UpdateStatus{Kind: "platform", Step: "images"}
	running := newAppliance(v1alpha1.SetupComplete)
	running.Status.Cluster = &v1alpha1.ClusterStatus{AddressChange: &v1alpha1.AddressChange{Step: v1alpha1.AddressStepEndpoint}}
	joining := newAppliance(v1alpha1.SetupComplete)
	joining.Status.Cluster = &v1alpha1.ClusterStatus{Join: &v1alpha1.NodeJoin{Nodes: []v1alpha1.JoiningNode{{HostName: "ilm2.example.com", Step: v1alpha1.JoinStepEtcd}}}}
	down := newAppliance(v1alpha1.SetupComplete)
	down.Status.Cluster = &v1alpha1.ClusterStatus{Nodes: []v1alpha1.NodeStatus{{HostName: "ilm.example.com", EtcdHealthy: true}}}
	etcd := newAppliance(v1alpha1.SetupComplete)
	etcd.Status.Cluster = &v1alpha1.ClusterStatus{Nodes: []v1alpha1.NodeStatus{{HostName: "ilm.example.com", Ready: true}}}
	for _, tc := range []struct {
		name      string
		a         *v1alpha1.Appliance
		admission error
		address   string
		console   string
		reason    string
		// onConsole marks a refusal of the console address.
		onConsole bool
	}{
		{name: "wizard part 2", a: newAppliance(v1alpha1.SetupPart2), address: virtual, reason: ReasonNotBootstrapped},
		{name: "restore", a: newAppliance(v1alpha1.SetupRestore), address: virtual, reason: ReasonNotBootstrapped},
		{name: "backup running", a: newAppliance(v1alpha1.SetupComplete), admission: backup.ErrBusy, address: virtual, reason: ReasonBusy},
		{name: "update unfinished", a: update, address: virtual, reason: ReasonBusy},
		{name: "change unfinished", a: running, address: virtual, reason: ReasonAddressChanging},
		{name: "nodes joining", a: joining, address: virtual, reason: ReasonJoining},
		{name: "voting node down", a: down, address: virtual, console: console, reason: ReasonClusterUnhealthy},
		{name: "etcd unhealthy", a: etcd, address: virtual, console: console, reason: ReasonClusterUnhealthy},
		{name: "node address", a: newAppliance(v1alpha1.SetupComplete), address: nodeIP, console: console, reason: ReasonAddressTaken},
		{name: "other segment", a: newAppliance(v1alpha1.SetupComplete), address: "192.0.2.10", console: console, reason: ReasonNotInSegment},
		{name: "virtual without console", a: newAppliance(v1alpha1.SetupComplete), address: virtual, reason: ReasonNoConsoleAddress, onConsole: true},
		{name: "console at a node address", a: newAppliance(v1alpha1.SetupComplete), address: virtual, console: nodeIP, reason: ReasonAddressTaken, onConsole: true},
		{name: "console at the virtual address", a: newAppliance(v1alpha1.SetupComplete), address: virtual, console: virtual, reason: ReasonAddressTaken, onConsole: true},
		{name: "console in another segment", a: newAppliance(v1alpha1.SetupComplete), address: virtual, console: "192.0.2.10", reason: ReasonNotInSegment, onConsole: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, tc.a, newFakeNode(t, nodeIP))
			h.adm.err = tc.admission
			err := h.jobs.Start(context.Background(), v1alpha1.ClusterAddress{Virtual: tc.address, Console: tc.console}, "admin")
			if got := Reason(err); got != tc.reason {
				t.Fatalf("Start = %v (%s), want %s", err, got, tc.reason)
			}
			var e *Error
			if errors.As(err, &e); e.Console != tc.onConsole {
				t.Errorf("refusal %+v concerns the console address: %v, want %v", e, e.Console, tc.onConsole)
			}
			a := h.appliance()
			if a.Spec.Cluster.Address.Virtual != "" || h.adm.held || h.jobs.busy() {
				t.Errorf("refused change left address %+v, admission held %v, running %v", a.Spec.Cluster.Address, h.adm.held, h.jobs.busy())
			}
		})
	}
}

// TestAddressChangeHealthGate refuses a change while a voting node is down or its etcd member unhealthy, as the status
// last observed them; a worker that is down, copies behind and two voting nodes do not block it.
func TestAddressChangeHealthGate(t *testing.T) {
	entries := []v1alpha1.ClusterNode{
		{HostName: "ilm.example.com", Role: v1alpha1.NodeRoleVoting}, {HostName: "ilm2.example.com", Role: v1alpha1.NodeRoleVoting},
		{HostName: "w.example.com", Role: v1alpha1.NodeRoleWorker},
	}
	healthy := func() []v1alpha1.NodeStatus {
		return []v1alpha1.NodeStatus{
			{HostName: "ilm.example.com", Ready: true, EtcdHealthy: true}, {HostName: "ilm2.example.com", Ready: true, EtcdHealthy: true},
			{HostName: "w.example.com", Ready: true},
		}
	}
	for _, tc := range []struct {
		name string
		edit func([]v1alpha1.NodeStatus) []v1alpha1.NodeStatus
		node string
	}{
		{"healthy", func(n []v1alpha1.NodeStatus) []v1alpha1.NodeStatus { return n }, ""},
		{"voting node down", func(n []v1alpha1.NodeStatus) []v1alpha1.NodeStatus { n[1].Ready = false; return n }, "ilm2.example.com"},
		{"etcd unhealthy", func(n []v1alpha1.NodeStatus) []v1alpha1.NodeStatus { n[0].EtcdHealthy = false; return n }, "ilm.example.com"},
		{"worker down", func(n []v1alpha1.NodeStatus) []v1alpha1.NodeStatus { n[2].Ready = false; return n }, ""},
		{"copies behind", func(n []v1alpha1.NodeStatus) []v1alpha1.NodeStatus { n[1].CopyBehind = true; return n }, ""},
		{"not observed yet", func([]v1alpha1.NodeStatus) []v1alpha1.NodeStatus { return nil }, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := newAppliance(v1alpha1.SetupComplete)
			a.Spec.Cluster.Nodes = entries
			a.Status.Cluster = &v1alpha1.ClusterStatus{Nodes: tc.edit(healthy())}
			err := votingHealthy(a)
			var e *Error
			switch {
			case tc.node == "" && err != nil:
				t.Errorf("refused: %v", err)
			case tc.node != "" && (!errors.As(err, &e) || e.Reason != ReasonClusterUnhealthy || e.Node != tc.node):
				t.Errorf("got %v, want %s for %s", err, ReasonClusterUnhealthy, tc.node)
			}
		})
	}
}

func TestAddressHolderFromLease(t *testing.T) {
	a := newAppliance(v1alpha1.SetupComplete)
	a.Spec.Cluster.Address.Virtual = virtual
	ctx := context.Background()
	h := newHarness(t, a, newFakeNode(t, nodeIP), announcement("ilm", time.Now()), consoleAnnouncement("other", time.Now()))

	if err := h.jobs.observeHolder(ctx); err != nil {
		t.Fatal(err)
	}
	if st := h.appliance().Status.Cluster; st.AddressHolder != "ilm.example.com" || st.ConsoleAddressHolder != "" {
		t.Errorf("address holders %q and %q, want the host name of the lease holder and none without a console address", st.AddressHolder, st.ConsoleAddressHolder)
	}

	b := h.appliance()
	b.Spec.Cluster.Address.Console = console
	if err := h.c.Update(ctx, b); err != nil {
		t.Fatal(err)
	}
	if err := h.jobs.observeHolder(ctx); err != nil {
		t.Fatal(err)
	}
	if got := h.appliance().Status.Cluster.ConsoleAddressHolder; got != "other" {
		t.Errorf("console address holder %q, want the console lease's holder, not a node of the cluster, by its name", got)
	}

	h.renew(time.Now().Add(-time.Minute))
	if err := h.jobs.observeHolder(ctx); err != nil {
		t.Fatal(err)
	}
	if got := h.appliance().Status.Cluster.AddressHolder; got != "" {
		t.Errorf("address holder %q, want none while the lease is expired", got)
	}

	h.renew(time.Now())
	b = h.appliance()
	b.Spec.Cluster.Address = v1alpha1.ClusterAddress{External: external}
	if err := h.c.Update(ctx, b); err != nil {
		t.Fatal(err)
	}
	if err := h.jobs.observeHolder(ctx); err != nil {
		t.Fatal(err)
	}
	if st := h.appliance().Status.Cluster; st.AddressHolder != "" || st.ConsoleAddressHolder != "" {
		t.Errorf("address holders %q and %q, want none for an external name", st.AddressHolder, st.ConsoleAddressHolder)
	}
}

// renew sets when the announcement Lease was last renewed.
func (h *harness) renew(at time.Time) {
	h.t.Helper()
	lease := &coordinationv1.Lease{}
	if err := h.c.Get(context.Background(), client.ObjectKey{Namespace: "kube-system", Name: "cilium-l2announce-kube-system-" + AddressName}, lease); err != nil {
		h.t.Fatal(err)
	}
	renew := metav1.NewMicroTime(at)
	lease.Spec.RenewTime = &renew
	if err := h.c.Update(context.Background(), lease); err != nil {
		h.t.Fatal(err)
	}
}

func TestAddressChangeResumesAtItsStep(t *testing.T) {
	a := newAppliance(v1alpha1.SetupComplete)
	a.Spec.Cluster.Address.Virtual, a.Spec.Cluster.Address.Console = virtual, console
	a.Status.Cluster = &v1alpha1.ClusterStatus{AddressChange: &v1alpha1.AddressChange{
		Address: v1alpha1.ClusterAddress{Virtual: virtual, Console: console}, Step: v1alpha1.AddressStepEndpoint,
	}}
	node := newFakeNode(t, virtual, nodeIP, virtual)
	h := newHarness(t, a, node, apiServerPod("ilm", "before", true), announcement("ilm", time.Now()), consoleAnnouncement("ilm", time.Now()))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h.reportReady(ctx)

	done := make(chan error)
	go func() { done <- h.jobs.KeepResuming(ctx) }()
	deadline := time.Now().Add(10 * time.Second)
	for h.appliance().Status.Cluster.AddressChange.Running() && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if ch := h.appliance().Status.Cluster.AddressChange; ch.Step != v1alpha1.AddressStepDone {
		t.Fatalf("change %+v, want done", ch)
	}
	if node.applies != 0 {
		t.Errorf("%d applies, want none: the node runs the endpoint already", node.applies)
	}
	if _, ok := h.object("cilium.io/v2", "CiliumLoadBalancerIPPool", "", AddressName); ok {
		t.Error("a change resumed at the endpoint step ran the steps before it")
	}
	// The holder is reported on the loop's next pass, which may follow the end of the change.
	for h.appliance().Status.Cluster.AddressHolder == "" && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if got := h.appliance().Status.Cluster.AddressHolder; got != "ilm.example.com" {
		t.Errorf("address holder %q, want the lease holder reported while the manager leads", got)
	}
	cancel()
	if err := <-done; err != nil {
		t.Errorf("KeepResuming = %v at the end of the leadership", err)
	}
}

func TestEndpointChangesVotingNodesOneAtATime(t *testing.T) {
	a := newAppliance(v1alpha1.SetupComplete)
	a.Spec.Cluster.Nodes = append(a.Spec.Cluster.Nodes, v1alpha1.ClusterNode{HostName: "ilm2.example.com", Address: "10.0.1.12/24", Role: v1alpha1.NodeRoleVoting})
	second := kubeNode()
	second.Name, second.Status.Addresses[0].Address = "ilm2", "10.0.1.12"
	pod := func(node string) *corev1.Pod {
		return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
			Namespace: "kube-system", Name: "kube-apiserver-" + node, Annotations: map[string]string{"kubernetes.io/config.hash": "before"},
		}}
	}
	first, other := newFakeNode(t, nodeIP, nodeIP), newFakeNode(t, nodeIP, nodeIP)
	other.prefix = netip.MustParsePrefix("10.0.1.12/24")
	h := newHarness(t, a, first, second, pod("ilm"), pod("ilm2"), announcement("ilm", time.Now()), consoleAnnouncement("ilm", time.Now()))
	h.jobs.deps.Nodes = func(context.Context) (talos.Cluster, error) {
		return &fakeCluster{nodes: map[string]*fakeNode{"ilm": first, "ilm2": other}}, nil
	}
	var restarted sync.WaitGroup
	restarted.Add(1)
	first.onApply = func() {
		// Talos renders the API server again; it gets ready a moment later.
		go func() {
			defer restarted.Done()
			p := pod("ilm")
			p.Annotations["kubernetes.io/config.hash"] = "after"
			if err := h.c.Update(context.Background(), p); err != nil {
				t.Error(err)
				return
			}
			time.Sleep(20 * time.Millisecond)
			p.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
			if err := h.c.Status().Update(context.Background(), p); err != nil {
				t.Error(err)
			}
		}()
	}
	other.onApply = func() {
		got := &corev1.Pod{}
		if err := h.c.Get(context.Background(), client.ObjectKey{Namespace: "kube-system", Name: "kube-apiserver-ilm"}, got); err != nil {
			t.Error(err)
		}
		if got.Annotations["kubernetes.io/config.hash"] != "after" || len(got.Status.Conditions) == 0 {
			t.Error("the second voting node changed before the first one's API server served again")
		}
		p := pod("ilm2")
		p.Annotations["kubernetes.io/config.hash"] = "after"
		if err := h.c.Update(context.Background(), p); err != nil {
			t.Error(err)
			return
		}
		p.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
		if err := h.c.Status().Update(context.Background(), p); err != nil {
			t.Error(err)
		}
	}

	ch := h.change(v1alpha1.ClusterAddress{Virtual: virtual, Console: console})
	restarted.Wait()

	if ch.Step != v1alpha1.AddressStepDone || first.applies != 1 || other.applies != 1 {
		t.Errorf("change %+v, applies %d and %d, want done with one apply per node", ch, first.applies, other.applies)
	}
	if other.endpoint() != "https://"+virtual+":6443" {
		t.Errorf("second node endpoint %s, want the virtual address", other.endpoint())
	}
}

// TestEndpointWaitsForTheLastAPIServer: the change is done only once the API server of the last voting node changed,
// here the only one, serves again; the next operation would otherwise start while it restarts.
func TestEndpointWaitsForTheLastAPIServer(t *testing.T) {
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Namespace: "kube-system", Name: "kube-apiserver-ilm", Annotations: map[string]string{"kubernetes.io/config.hash": "before"},
	}}
	node := newFakeNode(t, nodeIP, nodeIP)
	h := newHarness(t, newAppliance(v1alpha1.SetupComplete), node, pod, announcement("ilm", time.Now()), consoleAnnouncement("ilm", time.Now()))
	node.onApply = func() {
		// Talos renders the API server again a moment after the apply, and it gets ready later still.
		go func() {
			time.Sleep(50 * time.Millisecond)
			p := pod.DeepCopy()
			p.Annotations["kubernetes.io/config.hash"] = "after"
			if err := h.c.Update(context.Background(), p); err != nil {
				t.Error(err)
				return
			}
			time.Sleep(20 * time.Millisecond)
			p.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
			if err := h.c.Status().Update(context.Background(), p); err != nil {
				t.Error(err)
			}
		}()
	}

	ch := h.change(v1alpha1.ClusterAddress{Virtual: virtual, Console: console})

	got := &corev1.Pod{}
	if err := h.c.Get(context.Background(), client.ObjectKey{Namespace: "kube-system", Name: "kube-apiserver-ilm"}, got); err != nil {
		t.Fatal(err)
	}
	if ch.Step != v1alpha1.AddressStepDone || got.Annotations["kubernetes.io/config.hash"] != "after" || !podReady(got) {
		t.Errorf("change %+v done before the API server served its new configuration", ch)
	}
}

// TestEndpointWaitsForAnUnlistedAPIServer: a voting node whose API server has no mirror pod listed yet is waited for
// until one serves, so that two API servers never restart at once.
func TestEndpointWaitsForAnUnlistedAPIServer(t *testing.T) {
	a := newAppliance(v1alpha1.SetupComplete)
	a.Spec.Cluster.Nodes = append(a.Spec.Cluster.Nodes, v1alpha1.ClusterNode{HostName: "ilm2.example.com", Address: "10.0.1.12/24", Role: v1alpha1.NodeRoleVoting})
	second := kubeNode()
	second.Name, second.Status.Addresses[0].Address = "ilm2", "10.0.1.12"
	first, other := newFakeNode(t, nodeIP, nodeIP), newFakeNode(t, nodeIP, nodeIP)
	other.prefix = netip.MustParsePrefix("10.0.1.12/24")
	h := newHarness(t, a, first, second, announcement("ilm", time.Now()), consoleAnnouncement("ilm", time.Now()))
	h.jobs.deps.Nodes = func(context.Context) (talos.Cluster, error) {
		return &fakeCluster{nodes: map[string]*fakeNode{"ilm": first, "ilm2": other}}, nil
	}
	h.rendersAPIServer(first, "ilm")
	h.rendersAPIServer(other, "ilm2")
	other.onApply = func() {
		got := &corev1.Pod{}
		if err := h.c.Get(context.Background(), client.ObjectKey{Namespace: "kube-system", Name: "kube-apiserver-ilm"}, got); err != nil || !podReady(got) {
			t.Errorf("the second voting node changed before the first one's API server served (%v)", err)
		}
	}

	ch := h.change(v1alpha1.ClusterAddress{Virtual: virtual, Console: console})

	if ch.Step != v1alpha1.AddressStepDone || first.applies != 1 || other.applies != 1 {
		t.Errorf("change %+v, applies %d and %d, want done with one apply per node", ch, first.applies, other.applies)
	}
}

// apiServerPod is the mirror pod of node's API server with hash, ready when ready.
func apiServerPod(node, hash string, ready bool) *corev1.Pod {
	p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Namespace: "kube-system", Name: "kube-apiserver-" + node, Annotations: map[string]string{"kubernetes.io/config.hash": hash},
	}}
	if ready {
		p.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
	}
	return p
}

// TestResumedEndpointWaitsForAnAppliedAPIServer: a resumed change waits for the API server of a voting node that
// runs the endpoint already, as it may still restart, before it changes the next voting node.
func TestResumedEndpointWaitsForAnAppliedAPIServer(t *testing.T) {
	a := newAppliance(v1alpha1.SetupComplete)
	a.Spec.Cluster.Nodes = append(a.Spec.Cluster.Nodes, v1alpha1.ClusterNode{HostName: "ilm2.example.com", Address: "10.0.1.12/24", Role: v1alpha1.NodeRoleVoting})
	a.Spec.Cluster.Address.Virtual, a.Spec.Cluster.Address.Console = virtual, console
	a.Status.Cluster = &v1alpha1.ClusterStatus{AddressChange: &v1alpha1.AddressChange{
		Address: v1alpha1.ClusterAddress{Virtual: virtual, Console: console}, Step: v1alpha1.AddressStepEndpoint,
	}}
	second := kubeNode()
	second.Name, second.Status.Addresses[0].Address = "ilm2", "10.0.1.12"
	first, other := newFakeNode(t, virtual, nodeIP, virtual), newFakeNode(t, nodeIP, nodeIP)
	other.prefix = netip.MustParsePrefix("10.0.1.12/24")
	restarting := apiServerPod("ilm", "after", false)
	h := newHarness(t, a, first, second, restarting, apiServerPod("ilm2", "before", true),
		announcement("ilm", time.Now()), consoleAnnouncement("ilm", time.Now()))
	h.jobs.deps.Nodes = func(context.Context) (talos.Cluster, error) {
		return &fakeCluster{nodes: map[string]*fakeNode{"ilm": first, "ilm2": other}}, nil
	}
	h.rendersAPIServer(other, "ilm2")
	other.onApply = func() {
		got := &corev1.Pod{}
		if err := h.c.Get(context.Background(), client.ObjectKey{Namespace: "kube-system", Name: "kube-apiserver-ilm"}, got); err != nil || !podReady(got) {
			t.Errorf("the second voting node changed before the first one's API server served (%v)", err)
		}
	}
	go func() {
		time.Sleep(100 * time.Millisecond)
		ready := restarting.DeepCopy()
		ready.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
		if err := h.c.Status().Update(context.Background(), ready); err != nil {
			t.Error(err)
		}
	}()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h.reportReady(ctx)

	if err := h.jobs.Resume(ctx); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for (h.appliance().Status.Cluster.AddressChange.Running() || h.jobs.busy()) && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if ch := h.appliance().Status.Cluster.AddressChange; ch.Step != v1alpha1.AddressStepDone || first.applies != 0 || other.applies != 1 {
		t.Errorf("change %+v, applies %d and %d, want done with the second node changed only", ch, first.applies, other.applies)
	}
}

// TestHostsOnlyChangeWaitsForNoRestart: a change of the external name's address alone changes the hosts entry, which
// does not restart the API server, so the change does not wait for a restart.
func TestHostsOnlyChangeWaitsForNoRestart(t *testing.T) {
	node := newFakeNode(t, nodeIP)
	h := newHarness(t, newAppliance(v1alpha1.SetupComplete), node)
	h.rendersAPIServer(node, "ilm")
	h.change(v1alpha1.ClusterAddress{External: external, ExternalAddress: "10.0.1.50"})
	node.onApplied = nil
	h.jobs.deps.ReadyTimeout = 300 * time.Millisecond

	ch := h.change(v1alpha1.ClusterAddress{External: external, ExternalAddress: "10.0.1.60"})

	if ch.Step != v1alpha1.AddressStepDone {
		t.Fatalf("change %+v, want done", ch)
	}
	host, _ := node.find(network.StaticHostKind).(*network.StaticHostConfigV1Alpha1)
	if host == nil || host.IP() != "10.0.1.60" {
		t.Errorf("static host %+v, want the name at the new address", host)
	}
}

// TestSharedServicesShareOnePolicy: Cilium gives one address only to Services of the same external traffic policy;
// a Service that differed would never be announced.
func TestSharedServicesShareOnePolicy(t *testing.T) {
	policies := map[corev1.ServiceExternalTrafficPolicy][]string{}
	for _, s := range sharedServices {
		u, err := s.object(virtual)
		if err != nil {
			t.Fatal(err)
		}
		policy, _, _ := unstructured.NestedString(u.Object, "spec", "externalTrafficPolicy")
		policies[corev1.ServiceExternalTrafficPolicy(policy)] = append(policies[corev1.ServiceExternalTrafficPolicy(policy)], s.namespace)
	}
	if len(sharedServices) != 2 || len(policies) != 1 || len(policies[corev1.ServiceExternalTrafficPolicyCluster]) != len(sharedServices) {
		t.Errorf("policies %v, want ILM's edge and the API servers on Cluster", policies)
	}
}

// TestConsoleServiceIsLocal: the console's Service keeps traffic on the announcing node's own manager on an address of
// its own, so that a lost node's manager is never its backend.
func TestConsoleServiceIsLocal(t *testing.T) {
	u, err := consoleService.object(console)
	if err != nil {
		t.Fatal(err)
	}
	svc := &corev1.Service{}
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(u.Object, svc); err != nil {
		t.Fatal(err)
	}
	_, shared := svc.Annotations["lbipam.cilium.io/sharing-key"]
	_, crossNamespace := svc.Annotations["lbipam.cilium.io/sharing-cross-namespace"]
	if svc.Namespace != "appliance-system" || svc.Spec.ExternalTrafficPolicy != corev1.ServiceExternalTrafficPolicyLocal ||
		svc.Spec.HealthCheckNodePort != 0 || svc.Annotations["lbipam.cilium.io/ips"] != console || shared || crossNamespace ||
		svc.Spec.Selector["app.kubernetes.io/name"] != "appliance-manager" || !slices.Equal(servicePorts(svc), []int32{8443}) {
		t.Errorf("console Service %+v %v, want the managers on Local at %s without a sharing key", svc.Spec, svc.Annotations, console)
	}
}

// TestAddressChangeWaitsForTheConsoleAddress: the change stops at reachable while the console address does not
// answer, even when the virtual address does.
func TestAddressChangeWaitsForTheConsoleAddress(t *testing.T) {
	node := newFakeNode(t, nodeIP, nodeIP)
	h := newHarness(t, newAppliance(v1alpha1.SetupComplete), node, announcement("ilm", time.Now()), consoleAnnouncement("ilm", time.Now()))
	h.jobs.deps.ReachTimeout = 20 * time.Millisecond
	h.jobs.deps.Dial = func(_ context.Context, address string) error {
		if address == console+":8443" {
			return errors.New("connection refused")
		}
		return nil
	}

	ch := h.change(v1alpha1.ClusterAddress{Virtual: virtual, Console: console})

	if ch.Step != v1alpha1.AddressStepReachable || ch.Failure != ReasonUnreachable || node.applies != 0 {
		t.Errorf("change %+v, %d applies, want failed at reachable with the endpoint kept", ch, node.applies)
	}
}

// TestVirtualAddressNeedsAConsoleAddress: a recorded change or a spec with a virtual address and no console address,
// as a manual edit leaves it, fails visibly instead of announcing the virtual address alone.
func TestVirtualAddressNeedsAConsoleAddress(t *testing.T) {
	a := newAppliance(v1alpha1.SetupComplete)
	a.Spec.Cluster.Address.Virtual = virtual
	a.Status.Cluster = &v1alpha1.ClusterStatus{AddressChange: &v1alpha1.AddressChange{
		Address: v1alpha1.ClusterAddress{Virtual: virtual}, Step: v1alpha1.AddressStepAnnounce,
	}}
	h := newHarness(t, a, newFakeNode(t, nodeIP, nodeIP), announcement("ilm", time.Now()))

	if err := h.jobs.Reannounce(context.Background()); Reason(err) != ReasonNoConsoleAddress {
		t.Errorf("Reannounce = %v, want %s", err, ReasonNoConsoleAddress)
	}
	if err := h.jobs.Resume(context.Background()); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for (h.appliance().Status.Cluster.AddressChange.Running() || h.jobs.busy()) && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if ch := h.appliance().Status.Cluster.AddressChange; ch.Step != v1alpha1.AddressStepAnnounce || ch.Failure != ReasonNoConsoleAddress {
		t.Errorf("change %+v, want failed at announce with %s", ch, ReasonNoConsoleAddress)
	}
	h.wantCiliumObjects(false)
}

// TestAnnounceReplacesTheSharedConsoleService: a console Service left on the virtual address with the sharing key
// would keep Cilium from allocating the virtual address; the change replaces it.
func TestAnnounceReplacesTheSharedConsoleService(t *testing.T) {
	legacy := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Namespace: "appliance-system", Name: AddressName, Annotations: map[string]string{
			"lbipam.cilium.io/ips": virtual, "lbipam.cilium.io/sharing-key": AddressName, "lbipam.cilium.io/sharing-cross-namespace": "*",
		}},
		Spec: corev1.ServiceSpec{Type: corev1.ServiceTypeLoadBalancer, ExternalTrafficPolicy: corev1.ServiceExternalTrafficPolicyLocal},
	}
	node := newFakeNode(t, nodeIP, nodeIP)
	h := newHarness(t, newAppliance(v1alpha1.SetupComplete), node, legacy, announcement("ilm", time.Now()), consoleAnnouncement("ilm", time.Now()))
	h.rendersAPIServer(node, "ilm")

	if ch := h.change(v1alpha1.ClusterAddress{Virtual: virtual, Console: console}); ch.Step != v1alpha1.AddressStepDone {
		t.Fatalf("change %+v, want done", ch)
	}
	svc, _ := h.service("appliance-system")
	_, shared := svc.Annotations["lbipam.cilium.io/sharing-key"]
	if svc.Annotations["lbipam.cilium.io/ips"] != console || shared {
		t.Errorf("console Service annotations %v, want the console address without the sharing key", svc.Annotations)
	}
}

// TestChangeConsoleAddressOnly: a change of the console address alone runs the change again and moves the pool and
// the console's Service to the new address.
func TestChangeConsoleAddressOnly(t *testing.T) {
	const moved = "10.0.1.102"
	node := newFakeNode(t, nodeIP, nodeIP)
	h := newHarness(t, newAppliance(v1alpha1.SetupComplete), node, announcement("ilm", time.Now()), consoleAnnouncement("ilm", time.Now()))
	h.rendersAPIServer(node, "ilm")
	h.change(v1alpha1.ClusterAddress{Virtual: virtual, Console: console})
	h.mu.Lock()
	h.dials = nil
	h.mu.Unlock()

	ch := h.change(v1alpha1.ClusterAddress{Virtual: virtual, Console: moved})

	if ch.Step != v1alpha1.AddressStepDone || ch.Address.Console != moved || !slices.Contains(h.dials, moved+":8443") {
		t.Errorf("change %+v, dialled %v, want a second change done at %s", ch, h.dials, moved)
	}
	pool, _ := h.object("cilium.io/v2", "CiliumLoadBalancerIPPool", "", AddressName)
	blocks, _, _ := unstructured.NestedSlice(pool.Object, "spec", "blocks")
	var starts []any
	for _, b := range blocks {
		starts = append(starts, b.(map[string]any)["start"])
	}
	if !slices.Equal(starts, []any{virtual, moved}) {
		t.Errorf("pool blocks %v, want the virtual and the new console address", blocks)
	}
	if svc, _ := h.service("appliance-system"); svc.Annotations["lbipam.cilium.io/ips"] != moved {
		t.Errorf("console Service on %s, want %s", svc.Annotations["lbipam.cilium.io/ips"], moved)
	}
	if got := node.sans(); slices.Contains(got, console) || slices.Contains(got, moved) {
		t.Errorf("certificate SANs %v, want no console address", got)
	}
}

func TestDial(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	if err := dial(context.Background(), addr); err != nil {
		t.Errorf("dial %s = %v, want it answered", addr, err)
	}
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	if err := dial(context.Background(), addr); err == nil {
		t.Errorf("dial %s answered after the listener closed", addr)
	}
}

func TestReason(t *testing.T) {
	cause := errors.New("connection refused")
	err := fmt.Errorf("step: %w", &Error{Reason: ReasonUnreachable, err: cause})
	if Reason(err) != ReasonUnreachable || !errors.Is(err, cause) || err.Error() != "step: addressUnreachable: connection refused" {
		t.Errorf("Reason(%v) = %s", err, Reason(err))
	}
	if Reason(nil) != "" || Reason(cause) != ReasonFailed || (&Error{Reason: ReasonBusy}).Error() != ReasonBusy {
		t.Error("Reason of nil, of a plain error or Error of a bare reason is wrong")
	}
}

func TestAddressChangeFailsWhenTheAddressDoesNotAnswer(t *testing.T) {
	node := newFakeNode(t, nodeIP, nodeIP)
	h := newHarness(t, newAppliance(v1alpha1.SetupComplete), node)
	h.jobs.deps.ReachTimeout = 20 * time.Millisecond
	h.jobs.deps.Dial = func(context.Context, string) error { return errors.New("connection refused") }

	ch := h.change(v1alpha1.ClusterAddress{Virtual: virtual, Console: console})

	if ch.Step != v1alpha1.AddressStepReachable || ch.Failure != ReasonUnreachable {
		t.Errorf("change %+v, want failed at reachable with %s", ch, ReasonUnreachable)
	}
	if node.applies != 0 || node.endpoint() != "https://"+nodeIP+":6443" {
		t.Errorf("%d applies, endpoint %s, want the endpoint kept", node.applies, node.endpoint())
	}
	if got := h.appliance().Spec.Cluster.Address; got != (v1alpha1.ClusterAddress{}) {
		t.Errorf("spec address %+v, want the previous one restored", got)
	}
	if h.adm.held {
		t.Error("the failed change kept the admission")
	}
}

// TestAnnouncedLinkIsLiteral: a link name goes into the policy's interface pattern as it is, so that eth0.100 does
// not match eth0x100.
func TestAnnouncedLinkIsLiteral(t *testing.T) {
	node := newFakeNode(t, nodeIP)
	node.link = "eth0.100"
	h := newHarness(t, newAppliance(v1alpha1.SetupComplete), node)
	if err := h.jobs.announce(context.Background(), h.appliance(), v1alpha1.ClusterAddress{Virtual: virtual, Console: console}); err != nil {
		t.Fatal(err)
	}
	policy, _ := h.object("cilium.io/v2alpha1", "CiliumL2AnnouncementPolicy", "", AddressName)
	links, _, _ := unstructured.NestedSlice(policy.Object, "spec", "interfaces")
	if !slices.Equal(links, []any{`^eth0\.100$`}) {
		t.Errorf("interfaces %v, want the link name quoted", links)
	}
}

// TestAddressRefusesALiveNodeAddress: a worker on DHCP has no static address in the spec; the address its node
// reports is taken all the same.
func TestAddressRefusesALiveNodeAddress(t *testing.T) {
	const workerIP = "10.0.1.20"
	for _, tc := range []struct {
		name      string
		address   v1alpha1.ClusterAddress
		onConsole bool
	}{
		{name: "virtual", address: v1alpha1.ClusterAddress{Virtual: workerIP, Console: console}},
		{name: "console", address: v1alpha1.ClusterAddress{Virtual: virtual, Console: workerIP}, onConsole: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := newAppliance(v1alpha1.SetupComplete)
			a.Spec.Cluster.Nodes = append(a.Spec.Cluster.Nodes, v1alpha1.ClusterNode{HostName: "worker.example.com", Role: v1alpha1.NodeRoleWorker})
			worker := &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{Name: "worker"},
				Status:     corev1.NodeStatus{Addresses: []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: workerIP}}},
			}
			h := newHarness(t, a, newFakeNode(t, nodeIP), worker)
			err := h.jobs.Start(context.Background(), tc.address, "admin")
			var e *Error
			if Reason(err) != ReasonAddressTaken || !errors.As(err, &e) || e.Console != tc.onConsole {
				t.Fatalf("Start = %v, want %s on the console address: %v", err, ReasonAddressTaken, tc.onConsole)
			}
		})
	}
}

// TestResumedChangeSetsTheSpec: a restart between recording a change and setting the cluster address leaves the old
// address in the spec; the resumed change sets the new one.
func TestResumedChangeSetsTheSpec(t *testing.T) {
	want := v1alpha1.ClusterAddress{Virtual: virtual, Console: console}
	a := newAppliance(v1alpha1.SetupComplete)
	a.Status.Cluster = &v1alpha1.ClusterStatus{AddressChange: &v1alpha1.AddressChange{Address: want, Step: v1alpha1.AddressStepAnnounce}}
	node := newFakeNode(t, nodeIP, nodeIP)
	h := newHarness(t, a, node, announcement("ilm", time.Now()), consoleAnnouncement("ilm", time.Now()))
	h.rendersAPIServer(node, "ilm")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h.reportReady(ctx)

	if err := h.jobs.Resume(ctx); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for (h.appliance().Status.Cluster.AddressChange.Running() || h.jobs.busy()) && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	got := h.appliance()
	if ch := got.Status.Cluster.AddressChange; ch.Step != v1alpha1.AddressStepDone || ch.Failure != "" {
		t.Errorf("change %+v, want done", ch)
	}
	if got.Spec.Cluster.Address != want {
		t.Errorf("spec address %+v, want %+v", got.Spec.Cluster.Address, want)
	}
}

// TestFailedAnnounceRestoresTheSpec: a change that fails before the endpoint step leaves the spec on the previous
// address, which the change records so that a resumed one restores it too.
func TestFailedAnnounceRestoresTheSpec(t *testing.T) {
	previous := v1alpha1.ClusterAddress{External: external, ExternalAddress: "10.0.1.50"}
	t.Run("started", func(t *testing.T) {
		a := newAppliance(v1alpha1.SetupComplete)
		a.Spec.Cluster.Address = previous
		node := newFakeNode(t, nodeIP, nodeIP)
		h := newHarness(t, a, node)
		// The Talos API goes down once the change is admitted, so the announcement fails.
		h.jobs.deps.Nodes = func(context.Context) (talos.Cluster, error) {
			if h.appliance().Status.Cluster != nil {
				return nil, errors.New("the Talos API is down")
			}
			return &fakeCluster{nodes: map[string]*fakeNode{"ilm": node}}, nil
		}

		ch := h.change(v1alpha1.ClusterAddress{Virtual: virtual, Console: console})

		if ch.Step != v1alpha1.AddressStepAnnounce || ch.Failure == "" || ch.Previous != previous {
			t.Errorf("change %+v, want failed at announce with the previous address recorded", ch)
		}
		if got := h.appliance().Spec.Cluster.Address; got != previous {
			t.Errorf("spec address %+v, want the previous %+v", got, previous)
		}
	})
	t.Run("resumed", func(t *testing.T) {
		a := newAppliance(v1alpha1.SetupComplete)
		a.Spec.Cluster.Address.Virtual = virtual
		a.Status.Cluster = &v1alpha1.ClusterStatus{AddressChange: &v1alpha1.AddressChange{
			Address: v1alpha1.ClusterAddress{Virtual: virtual}, Previous: previous, Step: v1alpha1.AddressStepAnnounce,
		}}
		h := newHarness(t, a, newFakeNode(t, nodeIP, nodeIP))

		if err := h.jobs.Resume(context.Background()); err != nil {
			t.Fatal(err)
		}
		deadline := time.Now().Add(10 * time.Second)
		for (h.appliance().Status.Cluster.AddressChange.Running() || h.jobs.busy()) && time.Now().Before(deadline) {
			time.Sleep(5 * time.Millisecond)
		}
		got := h.appliance()
		if ch := got.Status.Cluster.AddressChange; ch.Failure != ReasonNoConsoleAddress {
			t.Errorf("change %+v, want failed with %s", ch, ReasonNoConsoleAddress)
		}
		if got.Spec.Cluster.Address != previous {
			t.Errorf("spec address %+v, want the previous %+v", got.Spec.Cluster.Address, previous)
		}
	})
}
