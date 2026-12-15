package manager

import (
	"context"
	"errors"
	"maps"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	configdoc "github.com/siderolabs/talos/pkg/machinery/config/config"
	"github.com/siderolabs/talos/pkg/machinery/config/configpatcher"
	"github.com/siderolabs/talos/pkg/machinery/config/container"
	"github.com/siderolabs/talos/pkg/machinery/config/types/cri"
	"github.com/siderolabs/talos/pkg/machinery/config/types/k8s"
	"github.com/siderolabs/talos/pkg/machinery/config/types/network"
	"github.com/siderolabs/talos/pkg/machinery/config/types/runtime"
	talosconfig "github.com/siderolabs/talos/pkg/machinery/config/types/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/event"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"github.com/OmniTrustILM/appliance-ng/api/v1alpha1"
	hsmpkg "github.com/OmniTrustILM/appliance-ng/internal/hsm"
	"github.com/OmniTrustILM/appliance-ng/internal/nodeconfig"
	"github.com/OmniTrustILM/appliance-ng/internal/platform"
	"github.com/OmniTrustILM/appliance-ng/internal/talos"
)

const (
	testBootID = "boot-1"
	testLink   = "enp0s1"
)

// fakeNodeConfig is a node whose running machine configuration holds the documents docs.
type fakeNodeConfig struct {
	talos.Node
	mu         sync.Mutex
	docs       []configdoc.Document
	replaced   [][]string // IDs of the replaced documents, per call
	removed    [][]string
	replaceErr error
	readErr    error
	patches    []string
	// onPatch runs after each patch, as Talos restarts what the patch changes.
	onPatch func()

	talosVersion, kubernetesVersion string
	versionsErr                     error
}

func (f *fakeNodeConfig) Versions(context.Context) (string, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.talosVersion, f.kubernetesVersion, f.versionsErr
}

func (f *fakeNodeConfig) Documents(_ context.Context, kinds ...string) ([]configdoc.Document, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.readErr != nil {
		return nil, f.readErr
	}
	var out []configdoc.Document
	for _, doc := range f.docs {
		if slices.Contains(kinds, doc.Kind()) {
			out = append(out, doc.Clone())
		}
	}
	return out, nil
}

func (f *fakeNodeConfig) ReplaceDocuments(_ context.Context, docs []configdoc.Document, remove []string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.replaced, f.removed = append(f.replaced, documentIDs(docs)), append(f.removed, remove)
	if f.replaceErr != nil {
		return f.replaceErr
	}
	f.docs = slices.DeleteFunc(f.docs, func(d configdoc.Document) bool {
		id := talos.DocumentID(d)
		return slices.Contains(remove, id) || slices.ContainsFunc(docs, func(n configdoc.Document) bool { return talos.DocumentID(n) == id })
	})
	f.docs = append(f.docs, docs...)
	return nil
}

// PatchConfig applies patch to the running documents, as Talos merges it.
func (f *fakeNodeConfig) PatchConfig(_ context.Context, patch []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.patches = append(f.patches, string(patch))
	p, err := configpatcher.LoadPatch(patch)
	if err != nil {
		return err
	}
	cfg, err := container.New(f.docs...)
	if err != nil {
		return err
	}
	out, err := configpatcher.Apply(configpatcher.WithConfig(cfg), []configpatcher.Patch{p})
	if err != nil {
		return err
	}
	patched, err := out.Config()
	if err != nil {
		return err
	}
	f.docs = patched.Documents()
	if f.onPatch != nil {
		f.onPatch()
	}
	return nil
}

func (f *fakeNodeConfig) calls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.replaced)
}

func (f *fakeNodeConfig) lastCall() (replaced, removed []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.replaced[len(f.replaced)-1], f.removed[len(f.removed)-1]
}

func (f *fakeNodeConfig) document(t *testing.T, id string) configdoc.Document {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, doc := range f.docs {
		if talos.DocumentID(doc) == id {
			return doc
		}
	}
	t.Fatalf("no running document %s", id)
	return nil
}

// firstBootDocuments are the node documents first boot generates for spec, with its static address on testLink.
func firstBootDocuments(t *testing.T, spec v1alpha1.ApplianceSpec) []configdoc.Document {
	t.Helper()
	return nodeDocuments(t, spec, *spec.FirstNode(), nil)
}

// nodeDocuments are the node documents of the node of entry of spec, with its static address on testLink, in a
// cluster whose voting nodes are at voting.
func nodeDocuments(t *testing.T, spec v1alpha1.ApplianceSpec, entry v1alpha1.ClusterNode, voting []netip.Addr) []configdoc.Document {
	t.Helper()
	address := netip.MustParsePrefix(entry.Address)
	link := nodeconfig.LinkConfig(testLink, address, netip.MustParseAddr(entry.Gateway))
	docs, err := nodeconfig.Render(&v1alpha1.Appliance{Spec: spec}, nodeconfig.Node{Entry: &entry, IP: address.Addr().String(), Link: link, Voting: voting}, nodeconfig.Secrets{})
	if err != nil {
		t.Fatal(err)
	}
	return docs
}

// createNode creates the Kubernetes node with the boot ID bootID and the internal address of importedSpec.
func createNode(t *testing.T, bootID string) *corev1.Node {
	t.Helper()
	return createKubeNode(t, "talos-node", "192.0.2.10", bootID)
}

// createKubeNode creates the Kubernetes node name with the internal address ip and the boot ID bootID.
func createKubeNode(t *testing.T, name, ip, bootID string) *corev1.Node {
	t.Helper()
	ctx := context.Background()
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name}}
	if err := testClient.Create(ctx, node); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = testClient.Delete(ctx, node) })
	node.Status.NodeInfo.BootID = bootID
	node.Status.Addresses = []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: ip}}
	if err := testClient.Status().Update(ctx, node); err != nil {
		t.Fatal(err)
	}
	return node
}

func setBootID(t *testing.T, node *corev1.Node, bootID string) {
	t.Helper()
	node.Status.NodeInfo.BootID = bootID
	if err := testClient.Status().Update(context.Background(), node); err != nil {
		t.Fatal(err)
	}
}

// editSpec changes the spec of the Appliance.
func editSpec(t *testing.T, edit func(*v1alpha1.ApplianceSpec)) {
	t.Helper()
	a := getAppliance(t)
	edit(&a.Spec)
	if err := testClient.Update(context.Background(), a); err != nil {
		t.Fatal(err)
	}
}

// fakeTalosCluster reaches each node by its name in nodes, and any other name at fallback.
type fakeTalosCluster struct {
	talos.Cluster
	mu       sync.Mutex
	nodes    map[string]talos.Node
	fallback talos.Node
	named    []string // the names of the nodes reached, per call
	members  []talos.EtcdMember
}

func (c *fakeTalosCluster) EtcdMembers(context.Context) ([]talos.EtcdMember, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.members), nil
}

func (c *fakeTalosCluster) Node(name string) talos.Node {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.named = append(c.named, name)
	if n, ok := c.nodes[name]; ok {
		return n
	}
	return c.fallback
}

// newNodeReconciler returns a node reconciler that reaches every node at node.
func newNodeReconciler(node talos.Node) *NodeReconciler {
	return newClusterReconciler(&fakeTalosCluster{fallback: node})
}

// newClusterReconciler returns a node reconciler that reaches the nodes through cluster; the manager's own node is
// the one named talos-node.
func newClusterReconciler(cluster *fakeTalosCluster) *NodeReconciler {
	return &NodeReconciler{
		Client: testClient, Pods: testClient, Recorder: events.NewFakeRecorder(10),
		Talos: func(context.Context) (talos.Node, error) { return cluster.Node("talos-node"), nil },
		Nodes: func(context.Context) (talos.Cluster, error) { return cluster, nil },
	}
}

func reconcileNode(t *testing.T, r *NodeReconciler) (ctrl.Result, error) {
	t.Helper()
	return r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKey{Name: v1alpha1.ApplianceName}})
}

func mustReconcileNode(t *testing.T, r *NodeReconciler) {
	t.Helper()
	if _, err := reconcileNode(t, r); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
}

// wantNodeConfigured checks the NodeConfigured condition of the current generation and the required reboot.
func wantNodeConfigured(t *testing.T, status metav1.ConditionStatus, reason string, rebootRequired bool) {
	t.Helper()
	a := getAppliance(t)
	c := condition(t, a, v1alpha1.ConditionNodeConfigured)
	if c.Status != status || c.Reason != reason || c.ObservedGeneration != a.Generation {
		t.Errorf("NodeConfigured %s/%s for generation %d, want %s/%s for %d", c.Status, c.Reason, c.ObservedGeneration, status, reason, a.Generation)
	}
	if a.Status.RebootRequired != rebootRequired {
		t.Errorf("rebootRequired %v, want %v", a.Status.RebootRequired, rebootRequired)
	}
}

func TestNodeReconcilerPatchesOnlyChanged(t *testing.T) {
	createAppliance(t, importedSpec())
	createNode(t, testBootID)
	node := &fakeNodeConfig{docs: firstBootDocuments(t, importedSpec())}
	r := newNodeReconciler(node)

	mustReconcileNode(t, r)
	if node.calls() != 0 {
		t.Fatalf("the node runs the settings of the Appliance, yet %v was replaced", node.replaced)
	}
	wantNodeConfigured(t, metav1.ConditionTrue, reasonApplied, false)

	editSpec(t, func(s *v1alpha1.ApplianceSpec) {
		s.DNS.Servers = []string{"198.51.100.53"}
		s.NTP.Servers = []string{"ntp2.example.com"}
	})
	mustReconcileNode(t, r)
	replaced, removed := node.lastCall()
	if !slices.Equal(replaced, []string{network.ResolverKind, network.TimeSyncKind}) || len(removed) != 0 {
		t.Fatalf("replaced %v and removed %v, want only the name and time servers", replaced, removed)
	}
	wantNodeConfigured(t, metav1.ConditionTrue, reasonApplied, false)

	editSpec(t, func(s *v1alpha1.ApplianceSpec) { s.FirstNode().Gateway = "192.0.2.254" })
	mustReconcileNode(t, r)
	if replaced, _ := node.lastCall(); !slices.Equal(replaced, []string{network.LinkKind + "/" + testLink}) {
		t.Fatalf("replaced %v, want only the link", replaced)
	}
	link := node.document(t, network.LinkKind+"/"+testLink).(*network.LinkConfigV1Alpha1)
	if link.LinkAddresses[0].AddressAddress.String() != "192.0.2.10/24" || link.LinkRoutes[0].RouteGateway.String() != "192.0.2.254" {
		t.Errorf("link addresses %v routes %v, want the address kept and the new gateway", link.LinkAddresses, link.LinkRoutes)
	}
	wantNodeConfigured(t, metav1.ConditionTrue, reasonApplied, false)

	mustReconcileNode(t, r)
	if node.calls() != 2 {
		t.Errorf("%d changes, want none once the node runs the settings", node.calls())
	}
}

// setRunning replaces or, with doc nil, removes the running document id, as a change past the manager would.
func (f *fakeNodeConfig) setRunning(id string, doc configdoc.Document) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.docs = slices.DeleteFunc(f.docs, func(d configdoc.Document) bool { return talos.DocumentID(d) == id })
	if doc != nil {
		f.docs = append(f.docs, doc)
	}
}

// nextEvent returns the next event of r, or "" when there is none.
func nextEvent(r *NodeReconciler) string {
	select {
	case e := <-r.Recorder.(*events.FakeRecorder).Events:
		return e
	default:
		return ""
	}
}

func TestNodeReconcilerRecordsDriftCorrections(t *testing.T) {
	createAppliance(t, importedSpec())
	createNode(t, testBootID)
	node := &fakeNodeConfig{docs: firstBootDocuments(t, importedSpec())}
	r := newNodeReconciler(node)
	mustReconcileNode(t, r)

	// A changed spec is applied, not corrected.
	editSpec(t, func(s *v1alpha1.ApplianceSpec) { s.DNS.Servers = []string{"198.51.100.53"} })
	mustReconcileNode(t, r)
	if e := nextEvent(r); e != "" {
		t.Errorf("event %q for a change of the spec", e)
	}

	// Documents changed or removed on the node past the manager are put back.
	node.setRunning(network.ResolverKind, nodeconfig.ResolverConfig([]netip.Addr{netip.MustParseAddr("203.0.113.53")}))
	node.setRunning(network.TimeSyncKind, nil)
	mustReconcileNode(t, r)
	if replaced, _ := node.lastCall(); !slices.Equal(replaced, []string{network.ResolverKind, network.TimeSyncKind}) {
		t.Fatalf("replaced %v, want the name and time servers back", replaced)
	}
	if e := nextEvent(r); e != "Normal DriftCorrected restored the ResolverConfig, TimeSyncConfig of node talos-node" {
		t.Errorf("event %q, want DriftCorrected naming the document kinds", e)
	}
	mustReconcileNode(t, r)
	if e := nextEvent(r); e != "" {
		t.Errorf("event %q once the node runs the settings", e)
	}
}

func TestProxyChangeRequiresReboot(t *testing.T) {
	createAppliance(t, importedSpec())
	k8sNode := createNode(t, testBootID)
	node := &fakeNodeConfig{docs: firstBootDocuments(t, importedSpec())}
	r := newNodeReconciler(node)

	editSpec(t, func(s *v1alpha1.ApplianceSpec) { s.Proxy.HTTP = "http://proxy2.example.com:3128" })
	mustReconcileNode(t, r)
	if replaced, _ := node.lastCall(); !slices.Equal(replaced, []string{runtime.EnvironmentConfigKind}) {
		t.Fatalf("replaced %v, want the environment", replaced)
	}
	wantNodeConfigured(t, metav1.ConditionTrue, reasonApplied, true)
	if got := getAppliance(t).Annotations[RebootBootIDAnnotation]; got != testBootID {
		t.Errorf("recorded boot ID %q, want %q", got, testBootID)
	}

	// Still the same boot: the reboot stays required.
	mustReconcileNode(t, r)
	wantNodeConfigured(t, metav1.ConditionTrue, reasonApplied, true)

	setBootID(t, k8sNode, "boot-2")
	mustReconcileNode(t, r)
	wantNodeConfigured(t, metav1.ConditionTrue, reasonApplied, false)
	if _, ok := getAppliance(t).Annotations[RebootBootIDAnnotation]; ok {
		t.Error("the boot ID annotation is kept after the reboot")
	}

	// Removing the proxy changes the environment, which needs a reboot too.
	editSpec(t, func(s *v1alpha1.ApplianceSpec) { s.Proxy = nil })
	mustReconcileNode(t, r)
	if replaced, _ := node.lastCall(); !slices.Equal(replaced, []string{runtime.EnvironmentConfigKind}) {
		t.Fatalf("replaced %v, want the environment", replaced)
	}
	wantNodeConfigured(t, metav1.ConditionTrue, reasonApplied, true)
}

func TestNodeReconcilerWaits(t *testing.T) {
	createAppliance(t, importedSpec())
	r := &NodeReconciler{
		Client: testClient, Pods: testClient, Recorder: events.NewFakeRecorder(10),
		Talos: func(context.Context) (talos.Node, error) { return nil, ErrNoTalosAccess },
		Nodes: func(context.Context) (talos.Cluster, error) { return nil, ErrNoTalosAccess },
	}

	res, err := reconcileNode(t, r)
	if err != nil || res.RequeueAfter != talosAccessRequeue {
		t.Fatalf("reconcile without a node = %+v, %v; want a requeue", res, err)
	}
	wantNodeConfigured(t, metav1.ConditionFalse, reasonWaitingForNode, false)

	createNode(t, testBootID)
	res, err = reconcileNode(t, r)
	if err != nil || res.RequeueAfter != talosAccessRequeue {
		t.Fatalf("reconcile without Talos access = %+v, %v; want a requeue", res, err)
	}
	wantNodeConfigured(t, metav1.ConditionFalse, reasonWaitingForTalosAccess, false)
}

// wantNodeRetry reconciles r once and wants a node that failed tried again after nodeRetry, with no error, as the
// failure is the node's alone.
func wantNodeRetry(t *testing.T, r *NodeReconciler) {
	t.Helper()
	if res, err := reconcileNode(t, r); err != nil || res.RequeueAfter != nodeRetry {
		t.Fatalf("reconcile = %+v, %v; want the failed node tried again after %v", res, err, nodeRetry)
	}
}

func TestNodeReconcilerReportsFailuresWithFixedMessages(t *testing.T) {
	createAppliance(t, importedSpec())
	createNode(t, testBootID)
	cause := errors.New("rpc error: secret detail")
	node := &fakeNodeConfig{docs: firstBootDocuments(t, importedSpec()), replaceErr: cause}
	r := newNodeReconciler(node)
	editSpec(t, func(s *v1alpha1.ApplianceSpec) { s.DNS.Servers = []string{"192.0.2.54"} })

	wantNodeRetry(t, r)
	wantNodeConfigured(t, metav1.ConditionFalse, reasonFailed, false)
	if c := condition(t, getAppliance(t), v1alpha1.ConditionNodeConfigured); strings.Contains(c.Message, "secret") {
		t.Errorf("message %q quotes the error", c.Message)
	}

	node.replaceErr, node.readErr = nil, cause
	wantNodeRetry(t, r)
	wantNodeConfigured(t, metav1.ConditionFalse, reasonFailed, false)
}

// TestRebootNotRecordedWithoutBootID records no reboot for a node that reports no boot ID yet, which no boot of it
// could ever clear.
func TestRebootNotRecordedWithoutBootID(t *testing.T) {
	createAppliance(t, importedSpec())
	createNode(t, "")
	node := &fakeNodeConfig{docs: firstBootDocuments(t, importedSpec())}
	r := newNodeReconciler(node)
	editSpec(t, func(s *v1alpha1.ApplianceSpec) { s.Proxy.HTTP = "http://proxy2.example.com:3128" })

	mustReconcileNode(t, r)
	if got, ok := getAppliance(t).Annotations[RebootBootIDAnnotation]; ok {
		t.Errorf("recorded boot IDs %q, want none", got)
	}
	if node.calls() != 1 {
		t.Errorf("%d changes, want the proxy applied", node.calls())
	}
}

func TestFailedProxyChangeStillRequiresReboot(t *testing.T) {
	createAppliance(t, importedSpec())
	createNode(t, testBootID)
	cause := errors.New("connection reset")
	node := &fakeNodeConfig{docs: firstBootDocuments(t, importedSpec()), replaceErr: cause}
	r := newNodeReconciler(node)
	editSpec(t, func(s *v1alpha1.ApplianceSpec) { s.Proxy.HTTP = "http://proxy2.example.com:3128" })

	// The apply may have reached the node before it failed, so the reboot is recorded first and stays.
	wantNodeRetry(t, r)
	wantNodeConfigured(t, metav1.ConditionFalse, reasonFailed, true)
	if got := getAppliance(t).Annotations[RebootBootIDAnnotation]; got != testBootID {
		t.Errorf("recorded boot ID %q, want %q", got, testBootID)
	}
}

func TestNodeReconcilerRefusesSettingsThatDoNotFit(t *testing.T) {
	createAppliance(t, importedSpec())
	createNode(t, testBootID)
	// The node runs with DHCP, so the gateway of the spec cannot be set.
	docs := slices.DeleteFunc(firstBootDocuments(t, importedSpec()), func(d configdoc.Document) bool { return d.Kind() == network.LinkKind })
	node := &fakeNodeConfig{docs: docs}
	res, err := reconcileNode(t, newNodeReconciler(node))
	if err != nil || res.RequeueAfter != resync {
		t.Fatalf("reconcile = %+v, %v; want no retry before the Appliance changes", res, err)
	}
	wantNodeConfigured(t, metav1.ConditionFalse, reasonInvalid, false)
	if node.calls() != 0 {
		t.Error("settings that do not fit were applied")
	}
}

func TestNodeReconcilerIgnoresAMissingAppliance(t *testing.T) {
	if _, err := reconcileNode(t, newNodeReconciler(&fakeNodeConfig{})); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
}

// TestNodeReconcilerRendersItsOwnEntry: a manager on the second voting node applies the host name and gateway of that
// node's entry, not those of the first node.
func TestNodeReconcilerRendersItsOwnEntry(t *testing.T) {
	spec := importedSpec()
	own := spec.Cluster.Nodes[0]
	own.Gateway = "192.0.2.254"
	spec.Cluster.Nodes = []v1alpha1.ClusterNode{
		{HostName: "other.example.com", Address: "192.0.2.20/24", Gateway: "192.0.2.1", Role: v1alpha1.NodeRoleVoting},
		own,
	}
	createAppliance(t, spec)
	createNode(t, testBootID)
	node := &fakeNodeConfig{docs: firstBootDocuments(t, importedSpec())}

	mustReconcileNode(t, newNodeReconciler(node))
	if replaced, _ := node.lastCall(); !slices.Equal(replaced, []string{network.LinkKind + "/" + testLink}) {
		t.Fatalf("replaced %v, want only the link", replaced)
	}
	link := node.document(t, network.LinkKind+"/"+testLink).(*network.LinkConfigV1Alpha1)
	if link.LinkRoutes[0].RouteGateway.String() != "192.0.2.254" {
		t.Errorf("link routes %v, want the gateway of the node's own entry", link.LinkRoutes)
	}
	for _, doc := range node.docs {
		if h, ok := doc.(*network.HostnameConfigV1Alpha1); ok && h.ConfigHostname != own.HostName {
			t.Errorf("host name %q, want %q", h.ConfigHostname, own.HostName)
		}
	}
	wantNodeConfigured(t, metav1.ConditionTrue, reasonApplied, false)
}

// TestNodeReconcilerSkipsANodeWithoutEntry: a node that no entry of the cluster nodes matches gets no node documents,
// and the status says why.
func TestNodeReconcilerSkipsANodeWithoutEntry(t *testing.T) {
	spec := importedSpec()
	spec.Cluster.Nodes = []v1alpha1.ClusterNode{
		{HostName: "other.example.com", Address: "192.0.2.20/24", Gateway: "192.0.2.1", Role: v1alpha1.NodeRoleVoting},
	}
	createAppliance(t, spec)
	createNode(t, testBootID)
	node := &fakeNodeConfig{docs: firstBootDocuments(t, importedSpec())}

	res, err := reconcileNode(t, newNodeReconciler(node))
	if err != nil || res.RequeueAfter != resync {
		t.Fatalf("reconcile = %+v, %v; want no retry before the Appliance changes", res, err)
	}
	if node.calls() != 0 {
		t.Errorf("a node without an entry got %v", node.replaced)
	}
	wantNodeConfigured(t, metav1.ConditionFalse, reasonNodeNotInSpec, false)
}

func TestNodeIPPrefersTheStaticAddress(t *testing.T) {
	node := &corev1.Node{Status: corev1.NodeStatus{Addresses: []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: "198.51.100.7"}}}}
	entry := importedSpec().Cluster.Nodes[0]
	if got := nodeIP(&entry, node); got != "192.0.2.10" {
		t.Errorf("nodeIP = %q, want the static address", got)
	}
	entry.Address = ""
	if got := nodeIP(&entry, node); got != "198.51.100.7" {
		t.Errorf("nodeIP = %q, want the internal address with DHCP", got)
	}
	if got := nodeIP(nil, node); got != "198.51.100.7" {
		t.Errorf("nodeIP = %q, want the internal address without an entry", got)
	}
	if got := nodeIP(&entry, &corev1.Node{}); got != "" {
		t.Errorf("nodeIP = %q, want none", got)
	}
}

// unencodable is a document that fails to encode.
type unencodable struct{}

func (unencodable) Clone() configdoc.Document { return unencodable{} }
func (unencodable) Kind() string              { return "Unencodable" }
func (unencodable) APIVersion() string        { return "v1alpha1" }
func (unencodable) MarshalYAML() (any, error) { return nil, errors.New("no yaml") }

func TestChangesFailsOnAnUnencodableDocument(t *testing.T) {
	good := []configdoc.Document{nodeconfig.HostnameConfig("ilm.example.com")}
	for name, pair := range map[string][2][]configdoc.Document{
		"running":  {{unencodable{}}, good},
		"rendered": {good, {unencodable{}}},
	} {
		if _, _, err := changes(pair[0], pair[1]); err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
}

func TestNodeChangedPredicate(t *testing.T) {
	node := func(bootID, ip string) *corev1.Node {
		return &corev1.Node{Status: corev1.NodeStatus{
			NodeInfo:  corev1.NodeSystemInfo{BootID: bootID},
			Addresses: []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: ip}},
		}}
	}
	for name, tc := range map[string]struct {
		old, new client.Object
		want     bool
	}{
		"unchanged":       {node("a", "192.0.2.10"), node("a", "192.0.2.10"), false},
		"boot ID changed": {node("a", "192.0.2.10"), node("b", "192.0.2.10"), true},
		"address changed": {node("a", "192.0.2.10"), node("a", "192.0.2.11"), true},
		"not a node":      {&corev1.Secret{}, node("a", "192.0.2.10"), true},
	} {
		if got := (nodeChanged{}).Update(event.UpdateEvent{ObjectOld: tc.old, ObjectNew: tc.new}); got != tc.want {
			t.Errorf("%s: Update = %v, want %v", name, got, tc.want)
		}
	}
}

// startNodeManager runs a manager with the node reconciler on node until the test ends.
func startNodeManager(t *testing.T, node talos.Node) {
	t.Helper()
	skipNameValidation := true
	mgr, err := ctrl.NewManager(testConfig, ctrl.Options{
		Scheme:     testClient.Scheme(),
		Metrics:    metricsserver.Options{BindAddress: "0"},
		Cache:      CacheOptions(),
		Controller: config.Controller{SkipNameValidation: &skipNameValidation},
	})
	if err != nil {
		t.Fatal(err)
	}
	r := newNodeReconciler(node)
	r.Client, r.Recorder = mgr.GetClient(), mgr.GetEventRecorder(fieldManager)
	if err := r.SetupWithManager(mgr); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error)
	go func() { done <- mgr.Start(ctx) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("manager: %v", err)
		}
	})
}

// waitForCalls waits until the node had n changes.
func waitForCalls(t *testing.T, node *fakeNodeConfig, n int) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for node.calls() < n {
		if time.Now().After(deadline) {
			t.Fatalf("the manager made %d changes to the node, want %d", node.calls(), n)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func TestNodeSetupWithManagerConfiguresTheNode(t *testing.T) {
	createNode(t, testBootID)
	node := &fakeNodeConfig{docs: firstBootDocuments(t, importedSpec())}
	startNodeManager(t, node)

	spec := importedSpec()
	spec.DNS.Servers = []string{"198.51.100.53"}
	createAppliance(t, spec)
	waitForCalls(t, node, 1)
	if replaced, _ := node.lastCall(); !slices.Equal(replaced, []string{network.ResolverKind}) {
		t.Errorf("replaced %v, want the name servers", replaced)
	}
}

func TestNodeSetupWithManagerFollowsTheSecrets(t *testing.T) {
	createNode(t, testBootID)
	writeSystemSecret(t, testRegistryRef, map[string][]byte{RegistryUsernameKey: []byte("robot"), RegistryPasswordKey: []byte("first")})
	node := &fakeNodeConfig{docs: firstBootDocuments(t, importedSpec())}
	startNodeManager(t, node)

	spec := importedSpec()
	spec.Registries = []v1alpha1.RegistrySpec{{Host: testRegistry, CredentialsRef: testRegistryRef}}
	createAppliance(t, spec)
	waitForCalls(t, node, 1)

	// A new password changes the Secret only, not the spec.
	writeSystemSecret(t, testRegistryRef, map[string][]byte{RegistryUsernameKey: []byte("robot"), RegistryPasswordKey: []byte("second")})
	waitForCalls(t, node, 2)
	if got := node.document(t, cri.RegistryAuthConfig+"/"+testRegistry).(*cri.RegistryAuthConfigV1Alpha1).RegistryPassword; got != "second" {
		t.Errorf("registry password %q, want the new one", got)
	}
}

// clusterSpec is importedSpec with a second node, node2.example.com at 192.0.2.20 with the role role, and a third,
// node3.example.com, that has not joined yet.
func clusterSpec(role v1alpha1.NodeRole) v1alpha1.ApplianceSpec {
	spec := importedSpec()
	spec.Cluster.Nodes = append(spec.Cluster.Nodes,
		v1alpha1.ClusterNode{HostName: "node2.example.com", Address: "192.0.2.20/24", Gateway: "192.0.2.1", Role: role},
		v1alpha1.ClusterNode{HostName: "node3.example.com", Address: "192.0.2.30/24", Gateway: "192.0.2.1", Role: role},
	)
	return spec
}

// startCluster creates the Appliance with spec and the Kubernetes nodes of its first two entries, talos-node and
// node2, and returns the Talos nodes of those entries, running the node documents of their entries, and the
// reconciler that reaches them.
func startCluster(t *testing.T, spec v1alpha1.ApplianceSpec) (first, second *fakeNodeConfig, cluster *fakeTalosCluster, r *NodeReconciler) {
	t.Helper()
	createAppliance(t, spec)
	createNode(t, testBootID)
	createKubeNode(t, "node2", "192.0.2.20", "boot-2")
	var voting []netip.Addr
	for _, n := range spec.Cluster.Nodes[:2] {
		if n.Voting() {
			voting = append(voting, netip.MustParsePrefix(n.Address).Addr())
		}
	}
	first = &fakeNodeConfig{docs: nodeDocuments(t, spec, spec.Cluster.Nodes[0], voting)}
	second = &fakeNodeConfig{docs: nodeDocuments(t, spec, spec.Cluster.Nodes[1], voting)}
	cluster = &fakeTalosCluster{nodes: map[string]talos.Node{"talos-node": first, "node2": second}}
	return first, second, cluster, newClusterReconciler(cluster)
}

// configPending returns the node's configPending and whether the status lists the node.
func configPending(t *testing.T, host string) (bool, bool) {
	t.Helper()
	st := getAppliance(t).Status.Cluster
	if st == nil {
		return false, false
	}
	for _, n := range st.Nodes {
		if n.HostName == host {
			return n.ConfigPending, true
		}
	}
	return false, false
}

func wantPending(t *testing.T, want map[string]bool) {
	t.Helper()
	for host, pending := range want {
		if got, ok := configPending(t, host); !ok || got != pending {
			t.Errorf("%s: configPending %v (listed %v), want %v", host, got, ok, pending)
		}
	}
}

// TestReconcileAppliesToEveryNode: a change of a cluster-wide setting reaches every node through its own Talos node;
// a node that has not joined yet is skipped, neither reached nor pending.
func TestReconcileAppliesToEveryNode(t *testing.T) {
	first, second, cluster, r := startCluster(t, clusterSpec(v1alpha1.NodeRoleVoting))
	mustReconcileNode(t, r)
	if first.calls() != 0 || second.calls() != 0 {
		t.Fatalf("the nodes run the settings of the Appliance, yet %v and %v were replaced", first.replaced, second.replaced)
	}

	editSpec(t, func(s *v1alpha1.ApplianceSpec) { s.DNS.Servers = []string{"198.51.100.53"} })
	mustReconcileNode(t, r)
	for name, node := range map[string]*fakeNodeConfig{"talos-node": first, "node2": second} {
		if node.calls() != 1 {
			t.Fatalf("%s: %d changes, want the name servers", name, node.calls())
		}
		if replaced, removed := node.lastCall(); !slices.Equal(replaced, []string{network.ResolverKind}) || len(removed) != 0 {
			t.Errorf("%s: replaced %v and removed %v, want the name servers", name, replaced, removed)
		}
	}
	wantNodeConfigured(t, metav1.ConditionTrue, reasonApplied, false)
	wantPending(t, map[string]bool{"pki.example.com": false, "node2.example.com": false})
	if _, listed := configPending(t, "node3.example.com"); listed || slices.Contains(cluster.named, "node3") {
		t.Errorf("the node that has not joined is listed %v, reached as %v", listed, cluster.named)
	}
}

// TestReconcileCatchesUpReturningNode: a node that is down while the settings change is shown pending and gets
// the change once it is back, without another change of the Appliance; the other nodes get it right away.
func TestReconcileCatchesUpReturningNode(t *testing.T) {
	first, second, _, r := startCluster(t, clusterSpec(v1alpha1.NodeRoleWorker))
	down := errors.New("node2 is down")
	second.mu.Lock()
	second.readErr = down
	second.mu.Unlock()

	editSpec(t, func(s *v1alpha1.ApplianceSpec) { s.NTP.Servers = []string{"ntp2.example.com"} })
	wantNodeRetry(t, r)
	if replaced, _ := first.lastCall(); !slices.Equal(replaced, []string{network.TimeSyncKind}) {
		t.Errorf("talos-node: replaced %v, want the time servers while node2 is down", replaced)
	}
	wantNodeConfigured(t, metav1.ConditionFalse, reasonFailed, false)
	wantPending(t, map[string]bool{"pki.example.com": false, "node2.example.com": true})

	second.mu.Lock()
	second.readErr = nil
	second.mu.Unlock()
	mustReconcileNode(t, r)
	if second.calls() != 1 {
		t.Fatalf("node2: %d changes once back, want the time servers", second.calls())
	}
	if replaced, _ := second.lastCall(); !slices.Equal(replaced, []string{network.TimeSyncKind}) {
		t.Errorf("node2: replaced %v, want the time servers", replaced)
	}
	if first.calls() != 1 {
		t.Errorf("talos-node: %d changes, want the one before", first.calls())
	}
	wantNodeConfigured(t, metav1.ConditionTrue, reasonApplied, false)
	wantPending(t, map[string]bool{"pki.example.com": false, "node2.example.com": false})
}

// TestNodeDocumentsPerEntry: each node gets the host name and gateway of its own entry and keeps its own address,
// never another node's identity.
func TestNodeDocumentsPerEntry(t *testing.T) {
	spec := clusterSpec(v1alpha1.NodeRoleVoting)
	spec.Cluster.Nodes[1].Gateway = "192.0.2.254"
	first, second, _, r := startCluster(t, spec)
	// node2 joined with the host name Talos chose and its first gateway.
	second.setRunning(network.HostnameKind, nodeconfig.HostnameConfig("talos-abc-def"))
	second.setRunning(network.LinkKind+"/"+testLink, nodeconfig.LinkConfig(testLink, netip.MustParsePrefix("192.0.2.20/24"), netip.MustParseAddr("192.0.2.1")))

	mustReconcileNode(t, r)
	if first.calls() != 0 {
		t.Errorf("talos-node got %v, want nothing", first.replaced)
	}
	for _, tc := range []struct {
		node                       *fakeNodeConfig
		host, address, gateway, ip string
	}{
		{first, "pki.example.com", "192.0.2.10/24", "192.0.2.1", "192.0.2.10"},
		{second, "node2.example.com", "192.0.2.20/24", "192.0.2.254", "192.0.2.20"},
	} {
		if got := tc.node.document(t, network.HostnameKind).(*network.HostnameConfigV1Alpha1).ConfigHostname; got != tc.host {
			t.Errorf("host name %q, want %q", got, tc.host)
		}
		link := tc.node.document(t, network.LinkKind+"/"+testLink).(*network.LinkConfigV1Alpha1)
		if link.LinkAddresses[0].AddressAddress.String() != tc.address || link.LinkRoutes[0].RouteGateway.String() != tc.gateway {
			t.Errorf("%s: link addresses %v routes %v, want %s through %s", tc.host, link.LinkAddresses, link.LinkRoutes, tc.address, tc.gateway)
		}
		env := tc.node.document(t, runtime.EnvironmentConfigKind).(*runtime.EnvironmentV1Alpha1)
		if noProxy := env.EnvironmentVariables["NO_PROXY"]; !strings.Contains(noProxy, ","+tc.ip+",") {
			t.Errorf("%s: NO_PROXY %q lacks the node's own address %s", tc.host, noProxy, tc.ip)
		}
	}
	wantNodeConfigured(t, metav1.ConditionTrue, reasonApplied, false)
}

func labelNode(t *testing.T, name string, labels map[string]string) {
	t.Helper()
	node := &corev1.Node{}
	if err := testClient.Get(context.Background(), client.ObjectKey{Name: name}, node); err != nil {
		t.Fatal(err)
	}
	node.Labels = labels
	if err := testClient.Update(context.Background(), node); err != nil {
		t.Fatal(err)
	}
}

func nodeLabels(t *testing.T, name string) map[string]string {
	t.Helper()
	node := &corev1.Node{}
	if err := testClient.Get(context.Background(), client.ObjectKey{Name: name}, node); err != nil {
		t.Fatal(err)
	}
	return node.Labels
}

// TestTagLabelsFollowSpec: each node carries the label of each of its tags and loses those of tags it no longer
// has; its other labels stay.
func TestTagLabelsFollowSpec(t *testing.T) {
	spec := clusterSpec(v1alpha1.NodeRoleVoting)
	spec.Cluster.Nodes[0].Tags = []string{"hsm", "usb"}
	_, _, _, r := startCluster(t, spec)
	labelNode(t, "talos-node", map[string]string{TagLabelPrefix + "old": "true", "kubernetes.io/hostname": "talos-node"})
	labelNode(t, "node2", map[string]string{TagLabelPrefix + "hsm": "true"})

	mustReconcileNode(t, r)
	if got, want := nodeLabels(t, "talos-node"), map[string]string{
		TagLabelPrefix + "hsm": "true", TagLabelPrefix + "usb": "true", "kubernetes.io/hostname": "talos-node",
	}; !maps.Equal(got, want) {
		t.Errorf("talos-node labels %v, want %v", got, want)
	}
	if got := nodeLabels(t, "node2"); len(got) != 0 {
		t.Errorf("node2 labels %v, want none", got)
	}

	editSpec(t, func(s *v1alpha1.ApplianceSpec) {
		s.Cluster.Nodes[0].Tags = []string{"usb"}
		s.Cluster.Nodes[1].Tags = []string{"hsm"}
	})
	mustReconcileNode(t, r)
	if got, want := nodeLabels(t, "talos-node"), map[string]string{TagLabelPrefix + "usb": "true", "kubernetes.io/hostname": "talos-node"}; !maps.Equal(got, want) {
		t.Errorf("talos-node labels %v, want %v", got, want)
	}
	if got, want := nodeLabels(t, "node2"), map[string]string{TagLabelPrefix + "hsm": "true"}; !maps.Equal(got, want) {
		t.Errorf("node2 labels %v, want %v", got, want)
	}
}

// TestTagLabelsLeaveNodesWithoutEntry: a Kubernetes node that is no node of the cluster, such as one whose entry was
// removed, loses its tag labels; its other labels stay.
func TestTagLabelsLeaveNodesWithoutEntry(t *testing.T) {
	spec := clusterSpec(v1alpha1.NodeRoleVoting)
	spec.Cluster.Nodes[0].Tags = []string{"hsm"}
	_, _, _, r := startCluster(t, spec)
	createKubeNode(t, "departed", "192.0.2.99", "boot-9")
	labelNode(t, "departed", map[string]string{TagLabelPrefix + "hsm": "true", "kubernetes.io/hostname": "departed"})

	mustReconcileNode(t, r)
	if got, want := nodeLabels(t, "departed"), map[string]string{"kubernetes.io/hostname": "departed"}; !maps.Equal(got, want) {
		t.Errorf("departed labels %v, want %v", got, want)
	}
	if got, want := nodeLabels(t, "talos-node"), map[string]string{TagLabelPrefix + "hsm": "true"}; !maps.Equal(got, want) {
		t.Errorf("talos-node labels %v, want %v", got, want)
	}
}

// createPlacedPod creates the pod name in namespace on the Kubernetes node node, placed with selector.
func createPlacedPod(t *testing.T, namespace, name, node string, selector map[string]string) {
	t.Helper()
	ctx := context.Background()
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
		Spec: corev1.PodSpec{
			NodeName: node, NodeSelector: selector,
			Containers: []corev1.Container{{Name: "connector", Image: "registry.example.com/connector:1"}},
		},
	}
	if err := testClient.Create(ctx, pod); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = testClient.Delete(ctx, pod, client.GracePeriodSeconds(0)) })
}

// podEvicted reports whether the pod name in namespace is gone or being deleted.
func podEvicted(t *testing.T, namespace, name string) bool {
	t.Helper()
	pod := &corev1.Pod{}
	err := testClient.Get(context.Background(), client.ObjectKey{Namespace: namespace, Name: name}, pod)
	if apierrors.IsNotFound(err) {
		return true
	}
	if err != nil {
		t.Fatal(err)
	}
	return pod.DeletionTimestamp != nil
}

// TestTagChangeMovesConnectors: a pod placed by a tag on a node that no longer has the tag is evicted, so that its
// Deployment starts it on a node with the tag; pods on nodes with their tag and pods placed by no tag stay.
func TestTagChangeMovesConnectors(t *testing.T) {
	spec := clusterSpec(v1alpha1.NodeRoleVoting)
	spec.Cluster.Nodes[1].Tags = []string{"hsm"}
	_, _, _, r := startCluster(t, spec)
	hsm := map[string]string{TagLabelPrefix + "hsm": "true"}
	createPlacedPod(t, platform.Namespace, "stays", "node2", hsm)
	createPlacedPod(t, platform.Namespace, "untagged", "talos-node", nil)
	mustReconcileNode(t, r)
	if podEvicted(t, platform.Namespace, "stays") || podEvicted(t, platform.Namespace, "untagged") {
		t.Fatal("pods evicted although their nodes have their tags")
	}

	// The SoftHSM connector of a network profile with the tag runs in the HSM namespace.
	if err := testClient.Create(context.Background(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: hsmpkg.Namespace}}); client.IgnoreAlreadyExists(err) != nil {
		t.Fatal(err)
	}
	createPlacedPod(t, hsmpkg.Namespace, "softhsm", "node2", hsm)

	editSpec(t, func(s *v1alpha1.ApplianceSpec) {
		s.Cluster.Nodes[0].Tags = []string{"hsm"}
		s.Cluster.Nodes[1].Tags = nil
	})
	createPlacedPod(t, platform.Namespace, "placed", "talos-node", hsm)
	mustReconcileNode(t, r)
	if !podEvicted(t, platform.Namespace, "stays") || !podEvicted(t, hsmpkg.Namespace, "softhsm") {
		t.Error("a pod on the node that lost the tag was not evicted")
	}
	if podEvicted(t, platform.Namespace, "placed") || podEvicted(t, platform.Namespace, "untagged") {
		t.Error("pods on a node with their tag or without a tag were evicted")
	}
}

// kubernetesDocuments are the kubelet and controller manager documents Talos generates; a worker has no controller
// manager.
func kubernetesDocuments(voting bool) []configdoc.Document {
	kubelet := k8s.NewKubeletConfigV1Alpha1()
	kubelet.KubeletImage = "ghcr.io/siderolabs/kubelet:v1.35.0"
	if !voting {
		return []configdoc.Document{kubelet}
	}
	manager := k8s.NewKubeControllerManagerConfigV1Alpha1()
	manager.PodImage = "registry.k8s.io/kube-controller-manager:v1.35.0"
	return []configdoc.Document{kubelet, manager}
}

// controlPlanePods creates the API server and controller manager mirror pods of the Kubernetes node, ready or not,
// the controller manager's with the config hash hash.
func controlPlanePods(t *testing.T, node, hash string, ready bool) {
	t.Helper()
	for _, name := range []string{"kube-apiserver-" + node, "kube-controller-manager-" + node} {
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Namespace: "kube-system", Name: name, Annotations: map[string]string{configHashAnnotation: hash}},
			Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "c", Image: "i"}}},
		}
		if err := testClient.Create(context.Background(), pod); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = testClient.Delete(context.Background(), pod, client.GracePeriodSeconds(0)) })
		setPodReady(t, pod, ready)
	}
}

func setPodReady(t *testing.T, pod *corev1.Pod, ready bool) {
	t.Helper()
	status := corev1.ConditionFalse
	if ready {
		status = corev1.ConditionTrue
	}
	pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: status}}
	if err := testClient.Status().Update(context.Background(), pod); err != nil {
		t.Fatal(err)
	}
}

// restartsManager makes a patch of tn restart the controller manager of the Kubernetes node: its mirror pod gets the
// config hash hash.
func restartsManager(t *testing.T, tn *fakeNodeConfig, node, hash string) {
	tn.onPatch = func() {
		pod := &corev1.Pod{}
		if err := testClient.Get(context.Background(), client.ObjectKey{Namespace: "kube-system", Name: "kube-controller-manager-" + node}, pod); err != nil {
			t.Error(err)
			return
		}
		pod.Annotations[configHashAnnotation] = hash
		if err := testClient.Update(context.Background(), pod); err != nil {
			t.Error(err)
		}
	}
}

// managerHash returns the config hash of the controller manager mirror pod of the Kubernetes node.
func managerHash(t *testing.T, node string) string {
	t.Helper()
	pod := &corev1.Pod{}
	if err := testClient.Get(context.Background(), client.ObjectKey{Namespace: "kube-system", Name: "kube-controller-manager-" + node}, pod); err != nil {
		t.Fatal(err)
	}
	return pod.Annotations[configHashAnnotation]
}

// TestControllerManagerRestartsOneVotingNodeAtATime: the timings reach the controller manager of one voting node at a
// time, each once every voting node's control plane is ready and after the one before runs again; while another
// voting node's control plane is not ready, none is patched.
func TestControllerManagerRestartsOneVotingNodeAtATime(t *testing.T) {
	first, second, cluster, r := startCluster(t, clusterSpec(v1alpha1.NodeRoleVoting))
	first.docs = append(first.docs, kubernetesDocuments(true)...)
	second.docs = append(second.docs, kubernetesDocuments(true)...)
	cluster.members = []talos.EtcdMember{{ID: 1, HostName: "pki", Healthy: true}, {ID: 2, HostName: "node2", Healthy: true}}
	controlPlanePods(t, "talos-node", "old", true)
	controlPlanePods(t, "node2", "old", false)

	if _, err := reconcileNode(t, r); err != nil {
		t.Fatal(err)
	}
	if len(first.patches) != 0 || len(second.patches) != 0 {
		t.Fatalf("patched %q and %q while node2's control plane is not ready", first.patches, second.patches)
	}
	wantPending(t, map[string]bool{"pki.example.com": true, "node2.example.com": true})

	pod := &corev1.Pod{}
	if err := testClient.Get(context.Background(), client.ObjectKey{Namespace: "kube-system", Name: "kube-controller-manager-node2"}, pod); err != nil {
		t.Fatal(err)
	}
	setPodReady(t, pod, true)
	for _, name := range []string{"kube-apiserver-node2"} {
		p := &corev1.Pod{}
		if err := testClient.Get(context.Background(), client.ObjectKey{Namespace: "kube-system", Name: name}, p); err != nil {
			t.Fatal(err)
		}
		setPodReady(t, p, true)
	}
	restartsManager(t, first, "talos-node", "new")
	restartsManager(t, second, "node2", "new")
	var firstWhenSecond string
	patchSecond := second.onPatch
	second.onPatch = func() { firstWhenSecond = managerHash(t, "talos-node"); patchSecond() }

	mustReconcileNode(t, r)
	if len(first.patches) != 1 || len(second.patches) != 1 {
		t.Fatalf("patched %q and %q, want each voting node once", first.patches, second.patches)
	}
	if firstWhenSecond != "new" {
		t.Errorf("node2 was patched while talos-node's controller manager ran hash %q, want it restarted first", firstWhenSecond)
	}
	wantPending(t, map[string]bool{"pki.example.com": false, "node2.example.com": false})
}

// TestReconcileConfiguresWorkers: a worker gets the kubelet's node-loss detection timing and pulls through the voting
// nodes' zot; the voting node gets the controller manager's timing too and pulls through its own zot.
func TestReconcileConfiguresWorkers(t *testing.T) {
	voting, worker, cluster, r := startCluster(t, clusterSpec(v1alpha1.NodeRoleWorker))
	voting.docs = append(voting.docs, kubernetesDocuments(true)...)
	worker.docs = append(worker.docs, kubernetesDocuments(false)...)
	cluster.members = []talos.EtcdMember{{ID: 1, HostName: "pki", Healthy: true}}
	controlPlanePods(t, "talos-node", "old", true)
	restartsManager(t, voting, "talos-node", "new")
	issueRootCA(t)
	zot := mirrorReconciler(voting, &fakeCluster{})
	r.Cluster, r.Upstreams, r.Steps = zot.Cluster, zot.Upstreams, zot.Steps

	mustReconcileNode(t, r)
	for _, tc := range []struct {
		name    string
		node    *fakeNodeConfig
		mirror  string
		patches int
	}{
		{"voting", voting, nodeconfig.MirrorHost, 1},
		{"worker", worker, "192.0.2.10:5443", 1},
	} {
		tc.node.document(t, cri.RegistryTLSConfig+"/"+tc.mirror)
		if len(tc.node.patches) != tc.patches {
			t.Fatalf("%s: patches %q, want one", tc.name, tc.node.patches)
		}
	}
	if !strings.Contains(voting.patches[0], "node-monitor-grace-period") || strings.Contains(worker.patches[0], "node-monitor-grace-period") {
		t.Errorf("patches %q and %q, want the controller manager's grace period on the voting node only", voting.patches, worker.patches)
	}
	wantNodeConfigured(t, metav1.ConditionTrue, reasonApplied, false)

	// The timings hold, so they are not patched again.
	mustReconcileNode(t, r)
	if len(voting.patches) != 1 || len(worker.patches) != 1 {
		t.Errorf("patched again: %q and %q", voting.patches, worker.patches)
	}
}

// TestWorkerMirrorsFollowTheVotingNodes: a node without a role is the first node, a voting node, whose zot a worker
// pulls through; a worker without any voting node gets no mirrors on its loopback, where it has no zot, and stays
// pending.
func TestWorkerMirrorsFollowTheVotingNodes(t *testing.T) {
	for _, tc := range []struct {
		name      string
		firstRole v1alpha1.NodeRole
		mirror    bool
	}{
		{"first node without a role", "", true},
		{"no voting node", v1alpha1.NodeRoleWorker, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spec := clusterSpec(v1alpha1.NodeRoleWorker)
			spec.Cluster.Nodes[0].Role = tc.firstRole
			_, worker, _, r := startCluster(t, spec)
			issueRootCA(t)
			zot := mirrorReconciler(worker, &fakeCluster{})
			r.Cluster, r.Upstreams, r.Steps = zot.Cluster, zot.Upstreams, zot.Steps

			if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKey{Name: v1alpha1.ApplianceName}}); err != nil {
				t.Fatal(err)
			}
			hosts := map[string]bool{}
			for _, doc := range worker.docs {
				if tls, ok := doc.(*cri.RegistryTLSConfigV1Alpha1); ok {
					hosts[tls.MetaName] = true
				}
			}
			if hosts[nodeconfig.MirrorHost] {
				t.Errorf("the worker pulls through its own loopback: %v", hosts)
			}
			if hosts["192.0.2.10:5443"] != tc.mirror {
				t.Errorf("the worker's mirrors %v, want the first node's zot %v", hosts, tc.mirror)
			}
			wantPending(t, map[string]bool{"node2.example.com": !tc.mirror})
		})
	}
}

// TestReconcileRecordsRebootPerNode: a proxy change requires a reboot of every node, which each node's reboot
// clears for that node only.
func TestReconcileRecordsRebootPerNode(t *testing.T) {
	_, _, _, r := startCluster(t, clusterSpec(v1alpha1.NodeRoleVoting))
	editSpec(t, func(s *v1alpha1.ApplianceSpec) { s.Proxy.HTTP = "http://proxy2.example.com:3128" })
	mustReconcileNode(t, r)
	wantNodeConfigured(t, metav1.ConditionTrue, reasonApplied, true)
	if got := getAppliance(t).Annotations[RebootBootIDAnnotation]; got != testBootID+",boot-2" {
		t.Errorf("recorded boot IDs %q, want both nodes'", got)
	}

	node2 := &corev1.Node{}
	if err := testClient.Get(context.Background(), client.ObjectKey{Name: "node2"}, node2); err != nil {
		t.Fatal(err)
	}
	setBootID(t, node2, "boot-3")
	mustReconcileNode(t, r)
	wantNodeConfigured(t, metav1.ConditionTrue, reasonApplied, true)
	if got := getAppliance(t).Annotations[RebootBootIDAnnotation]; got != testBootID {
		t.Errorf("recorded boot IDs %q after node2 rebooted, want talos-node's", got)
	}
}

// TestVotingSetChangeRebootsOnlyForANewAddress: with a proxy, a voting node that leaves only drops its address from
// the other nodes' NO_PROXY, which their services may keep until they reboot anyway; one that comes adds its address,
// which only a reboot passes to the services, so the nodes whose NO_PROXY gained it need one.
func TestVotingSetChangeRebootsOnlyForANewAddress(t *testing.T) {
	first, _, _, r := startCluster(t, clusterSpec(v1alpha1.NodeRoleVoting))
	spec := getAppliance(t).Spec
	editSpec(t, func(s *v1alpha1.ApplianceSpec) { s.Cluster.Nodes = s.Cluster.Nodes[:1] })
	mustReconcileNode(t, r)
	if replaced, _ := first.lastCall(); !slices.Equal(replaced, []string{runtime.EnvironmentConfigKind}) {
		t.Fatalf("replaced %v, want the environment without the voting node that left", replaced)
	}
	wantNodeConfigured(t, metav1.ConditionTrue, reasonApplied, false)

	editSpec(t, func(s *v1alpha1.ApplianceSpec) { s.Cluster.Nodes = spec.Cluster.Nodes })
	mustReconcileNode(t, r)
	wantNodeConfigured(t, metav1.ConditionTrue, reasonApplied, true)
	if got := getAppliance(t).Annotations[RebootBootIDAnnotation]; got != testBootID {
		t.Errorf("recorded boot IDs %q, want only talos-node's, whose NO_PROXY gained node2", got)
	}
}

func TestEnvironmentNeedsReboot(t *testing.T) {
	env := func(vars map[string]string) *runtime.EnvironmentV1Alpha1 {
		doc := runtime.NewEnvironmentV1Alpha1()
		doc.EnvironmentVariables = vars
		return doc
	}
	proxy := func(noProxy string) *runtime.EnvironmentV1Alpha1 {
		return env(map[string]string{"HTTP_PROXY": "http://proxy:3128", "NO_PROXY": noProxy})
	}
	for _, tc := range []struct {
		name     string
		was, now *runtime.EnvironmentV1Alpha1
		want     bool
	}{
		{"address dropped", proxy("localhost,10.0.0.2,10.0.0.3"), proxy("localhost,10.0.0.3"), false},
		{"reordered", proxy("localhost,10.0.0.2,10.0.0.3"), proxy("localhost,10.0.0.3,10.0.0.2"), false},
		{"address added", proxy("localhost,10.0.0.2"), proxy("localhost,10.0.0.2,10.0.0.3"), true},
		{"administrator's name dropped", proxy("localhost,10.0.0.2,intranet.example.com"), proxy("localhost,10.0.0.2"), true},
		{"administrator's network dropped", proxy("localhost,10.0.0.2,192.168.0.0/16"), proxy("localhost,10.0.0.2"), true},
		{"proxy changed", proxy("localhost"), env(map[string]string{"HTTP_PROXY": "http://other:3128", "NO_PROXY": "localhost"}), true},
		{"proxy removed", proxy("localhost"), env(map[string]string{}), true},
		{"proxy set", env(map[string]string{}), proxy("localhost"), true},
		{"not running", nil, proxy("localhost"), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := environmentNeedsReboot(tc.was, tc.now); got != tc.want {
				t.Errorf("environmentNeedsReboot = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestClusterAccess(t *testing.T) {
	refused := errors.New("dial tcp: refused")
	if _, err := ClusterAccess(func(context.Context) (talos.Node, error) { return nil, refused }, nil)(context.Background()); !errors.Is(err, refused) {
		t.Errorf("without the local node: %v, want %v", err, refused)
	}
	// Only a node with a Talos API connection carries the cluster.
	if _, err := ClusterAccess(func(context.Context) (talos.Node, error) { return &fakeNodeConfig{}, nil }, nil)(context.Background()); err == nil {
		t.Error("a cluster through a node without a connection")
	}
}

// logDestinations returns the endpoints of the service log destinations of node's v1alpha1 document.
func logDestinations(t *testing.T, node *fakeNodeConfig) []string {
	t.Helper()
	c := node.document(t, talosconfig.Version).(*talosconfig.Config)
	var endpoints []string
	if c.MachineConfig.MachineLogging != nil {
		for _, d := range c.MachineConfig.MachineLogging.LoggingDestinations {
			endpoints = append(endpoints, d.LoggingEndpoint.String())
		}
	}
	return endpoints
}

// TestLogForwardingFollowsTheDestinations: while a log destination exists, every node, voting or worker, forwards its
// service and kernel logs to the log collector on its own loopback; with the last destination gone it forwards
// nothing. Neither change needs a reboot, and an unchanged forwarding is not patched again.
func TestLogForwardingFollowsTheDestinations(t *testing.T) {
	first, second, _, r := startCluster(t, clusterSpec(v1alpha1.NodeRoleWorker))
	nodes := map[string]*fakeNodeConfig{"voting": first, "worker": second}
	for _, node := range nodes {
		node.docs = append(node.docs, &talosconfig.Config{ConfigVersion: talosconfig.Version, MachineConfig: &talosconfig.MachineConfig{}})
	}
	mustReconcileNode(t, r)
	for name, node := range nodes {
		if len(node.patches) != 0 {
			t.Fatalf("%s: patches %q without a log destination", name, node.patches)
		}
	}

	editSpec(t, func(s *v1alpha1.ApplianceSpec) {
		s.Logging = &v1alpha1.LoggingSpec{Destinations: []v1alpha1.LogDestination{{Name: "siem", Protocol: v1alpha1.LogProtocolSyslog, Endpoint: "siem.example.com:6514"}}}
	})
	mustReconcileNode(t, r)
	kmsgID := runtime.KmsgLogKind + "/" + nodeconfig.KmsgLogName
	for name, node := range nodes {
		if got := logDestinations(t, node); !slices.Equal(got, []string{"tcp://127.0.0.1:5170/"}) {
			t.Errorf("%s: service log destinations %v, want the collector on the node's loopback", name, got)
		}
		if url := node.document(t, kmsgID).(*runtime.KmsgLogV1Alpha1).KmsgLogURL.String(); url != "tcp://127.0.0.1:5170/" {
			t.Errorf("%s: kernel log to %q, want the collector on the node's loopback", name, url)
		}
	}
	wantNodeConfigured(t, metav1.ConditionTrue, reasonApplied, false)

	mustReconcileNode(t, r)
	for name, node := range nodes {
		if len(node.patches) != 1 || node.calls() != 1 {
			t.Errorf("%s: patches %q and %d replacements, want the forwarding applied once", name, node.patches, node.calls())
		}
	}

	editSpec(t, func(s *v1alpha1.ApplianceSpec) { s.Logging = nil })
	mustReconcileNode(t, r)
	for name, node := range nodes {
		if got := logDestinations(t, node); len(got) != 0 {
			t.Errorf("%s: service log destinations %v after the last destination is gone", name, got)
		}
		if _, removed := node.lastCall(); !slices.Equal(removed, []string{kmsgID}) {
			t.Errorf("%s: removed %v, want the kernel log forwarding", name, removed)
		}
	}
	wantNodeConfigured(t, metav1.ConditionTrue, reasonApplied, false)
}
