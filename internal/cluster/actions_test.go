package cluster

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/OmniTrustILM/appliance-ng/api/v1alpha1"
	"github.com/OmniTrustILM/appliance-ng/internal/cbom"
	"github.com/OmniTrustILM/appliance-ng/internal/certs"
	"github.com/OmniTrustILM/appliance-ng/internal/hsm"
	"github.com/OmniTrustILM/appliance-ng/internal/peer"
	"github.com/OmniTrustILM/appliance-ng/internal/platform"
	"github.com/OmniTrustILM/appliance-ng/internal/recovery"
	"github.com/OmniTrustILM/appliance-ng/internal/talos"
)

// actionCluster is the Talos API of the cluster: its etcd members and its nodes, whose changes the world records.
type actionCluster struct {
	talos.Cluster
	w       *actionWorld
	mu      sync.Mutex
	members []talos.EtcdMember
}

func (c *actionCluster) EtcdMembers(context.Context) ([]talos.EtcdMember, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.members), nil
}

func (c *actionCluster) RemoveEtcdMember(_ context.Context, id uint64) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, m := range c.members {
		if m.ID == id {
			c.w.call("etcd " + m.HostName)
		}
	}
	c.members = slices.DeleteFunc(c.members, func(m talos.EtcdMember) bool { return m.ID == id })
	return nil
}

func (c *actionCluster) Reset(_ context.Context, node string) error {
	c.w.call("reset " + node)
	return c.w.resetErr
}

func (c *actionCluster) Node(name string) talos.Node { return &actionNode{w: c.w, name: name} }

// setHealthy sets the health of the member host.
func (c *actionCluster) setHealthy(host string, healthy bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for i := range c.members {
		if c.members[i].HostName == host {
			c.members[i].Healthy = healthy
		}
	}
}

// actionNode is a node whose reboot boots it again with another boot ID.
type actionNode struct {
	talos.Node
	w    *actionWorld
	name string
}

func (n *actionNode) Reboot(ctx context.Context) error {
	n.w.call("reboot " + n.name)
	n.w.boot(ctx, n.name, "boot-2")
	return nil
}

func (n *actionNode) Shutdown(context.Context) error {
	n.w.call("shutdown " + n.name)
	if n.name == n.w.shutdownFails {
		return errors.New("unreachable")
	}
	return nil
}

// actionWorld is a cluster of the voting nodes ilm, ilm2 and ilm3 and the worker ilm4, led from ilm. The database
// primary runs on ilm2.
type actionWorld struct {
	t     *testing.T
	c     client.Client
	adm   *fakeAdmission
	talos *actionCluster
	audit *recordedAudit
	jobs  *Actions
	mu    sync.Mutex
	calls []string
	// pdbBlocks is how many evictions of a pod labelled pdb the disruption budget refuses.
	pdbBlocks int
	resetErr  error
	// shutdownFails is the Kubernetes node whose shutdown fails.
	shutdownFails string
	// shrinkVoting are the voting nodes of the spec when the platform was shrunk.
	shrinkVoting []string
	// self is the Kubernetes node of the manager that runs the jobs; handsOver is whether it gives up the lead,
	// couldHandOver whether it could, its copies aside, and handOverAnyway makes it give up the lead with copies behind.
	self            string
	handsOver       func(context.Context) bool
	couldHandOver   func(context.Context) bool
	handOverAnyway  func()
	handOverTimeout time.Duration
}

func (w *actionWorld) call(c string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.calls = append(w.calls, c)
}

func (w *actionWorld) snapshot() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.Clone(w.calls)
}

func (w *actionWorld) RemoveCopies(_ context.Context, node string) error {
	w.call("copies " + node)
	return nil
}

func (w *actionWorld) Shrink(ctx context.Context, node string, staying []string) error {
	w.call("shrink " + node + " for " + strings.Join(staying, ","))
	a, err := appliance(ctx, w.c)
	if err != nil {
		return err
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, n := range a.Spec.Cluster.Nodes {
		if n.Voting() {
			w.shrinkVoting = append(w.shrinkVoting, n.HostName)
		}
	}
	return nil
}

// boot makes the Kubernetes node name ready with bootID.
func (w *actionWorld) boot(ctx context.Context, name, bootID string) {
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		kn := &corev1.Node{}
		if err := w.c.Get(ctx, client.ObjectKey{Name: name}, kn); err != nil {
			return err
		}
		kn.Status.NodeInfo.BootID = bootID
		return w.c.Status().Update(ctx, kn)
	})
	if err != nil {
		w.t.Errorf("boot %s: %v", name, err)
	}
}

func bootedNode(name, address string, voting bool) *corev1.Node {
	n := readyKubeNode(name, address, voting)
	n.Status.NodeInfo.BootID = "boot-1"
	return n
}

func actionAppliance() *v1alpha1.Appliance {
	a := joinedAppliance()
	a.Spec.Cluster.Nodes = []v1alpha1.ClusterNode{
		{HostName: "ilm.example.com", Address: nodeIP + "/24", Role: v1alpha1.NodeRoleVoting},
		{HostName: "ilm2.example.com", Address: "10.0.1.12/24", Role: v1alpha1.NodeRoleVoting},
		{HostName: "ilm3.example.com", Address: "10.0.1.13/24", Gateway: "10.0.1.1", Role: v1alpha1.NodeRoleVoting, Tags: []string{"edge"}},
		{HostName: "ilm4.example.com", Address: "10.0.1.14/24", Role: v1alpha1.NodeRoleWorker},
	}
	return a
}

func dbPod(name, node, role string) *corev1.Pod {
	p := readyPod(platform.Namespace, name, node, map[string]string{
		"cnpg.io/cluster": platform.DatabaseCluster, "cnpg.io/podRole": "instance", "cnpg.io/instanceRole": role,
	})
	return p
}

func dbCluster(primary string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "postgresql.cnpg.io/v1", "kind": "Cluster",
		"metadata": map[string]any{"namespace": platform.Namespace, "name": platform.DatabaseCluster},
		"spec":     map[string]any{"instances": int64(3)},
		"status":   map[string]any{"currentPrimary": primary, "targetPrimary": primary, "readyInstances": int64(3)},
	}}
}

func peerCertObject(node string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "cert-manager.io/v1", "kind": "Certificate",
		"metadata": map[string]any{"namespace": certs.Namespace, "name": peer.SecretName(node)},
	}}
}

// nodePods are the pods a node runs: a database instance, a pod behind a disruption budget, the manager, its API
// server and a finished pod. Only the first two are evicted.
func nodePods(node, instance, role string) []client.Object {
	core := readyPod(platform.Namespace, "core-"+node, node, map[string]string{"pdb": "core"})
	manager := readyPod("appliance-system", "appliance-manager-"+node, node, nil)
	manager.OwnerReferences = []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "DaemonSet", Name: "appliance-manager", UID: "ds"}}
	apiServer := readyPod("kube-system", "kube-apiserver-"+node, node, nil)
	apiServer.Annotations = map[string]string{"kubernetes.io/config.mirror": "hash"}
	done := readyPod(platform.Namespace, "job-"+node, node, nil)
	done.Status.Phase = corev1.PodSucceeded
	return []client.Object{dbPod(instance, node, role), core, manager, apiServer, done}
}

func newActionWorld(t *testing.T, a *v1alpha1.Appliance, objs ...client.Object) *actionWorld {
	t.Helper()
	w := &actionWorld{t: t, adm: &fakeAdmission{}, audit: &recordedAudit{}, self: "ilm"}
	db := dbCluster("ilm-db-2")
	base := []client.Object{
		a, bootedNode("ilm", nodeIP, true), bootedNode("ilm2", "10.0.1.12", true), bootedNode("ilm3", "10.0.1.13", true),
		bootedNode("ilm4", "10.0.1.14", false), db, peerCertObject("ilm3"),
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: certs.Namespace, Name: peer.SecretName("ilm3")}},
	}
	base = append(base, nodePods("ilm", "ilm-db-1", "replica")...)
	base = append(base, nodePods("ilm2", "ilm-db-2", "primary")...)
	base = append(base, nodePods("ilm3", "ilm-db-3", "replica")...)
	w.c = fake.NewClientBuilder().WithScheme(newScheme(t)).
		WithStatusSubresource(&v1alpha1.Appliance{}, &corev1.Node{}, db).
		WithObjects(append(base, objs...)...).
		WithInterceptorFuncs(interceptor.Funcs{SubResourceCreate: w.evict, SubResourcePatch: w.switchover, Delete: w.delete}).Build()
	w.talos = &actionCluster{w: w}
	for i, host := range []string{"ilm", "ilm2", "ilm3"} {
		w.talos.members = append(w.talos.members, talos.EtcdMember{ID: uint64(i + 1), HostName: host, Healthy: true})
	}
	w.jobs = w.newJobs()
	return w
}

// delete records the deletion of a Kubernetes node or another object by name.
func (w *actionWorld) delete(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
	if _, ok := obj.(*corev1.Node); ok {
		w.call("delete node/" + obj.GetName())
	} else {
		w.call("delete " + obj.GetName())
	}
	return c.Delete(ctx, obj, opts...)
}

// evict records an eviction and refuses it while the disruption budget of a pod labelled pdb does.
func (w *actionWorld) evict(ctx context.Context, c client.Client, sub string, obj, subObj client.Object, opts ...client.SubResourceCreateOption) error {
	if sub == "eviction" {
		w.call("evict " + obj.GetName())
		w.mu.Lock()
		blocked := obj.GetLabels()["pdb"] != "" && w.pdbBlocks > 0
		if blocked {
			w.pdbBlocks--
		}
		w.mu.Unlock()
		if blocked {
			return apierrors.NewTooManyRequests("Cannot evict pod as it would violate the pod's disruption budget.", 1)
		}
	}
	return c.SubResource(sub).Create(ctx, obj, subObj, opts...)
}

// switchover does what CloudNativePG does with a new target primary: it promotes it.
func (w *actionWorld) switchover(ctx context.Context, c client.Client, sub string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
	if err := c.SubResource(sub).Patch(ctx, obj, patch, opts...); err != nil {
		return err
	}
	u, ok := obj.(*unstructured.Unstructured)
	if !ok || u.GetKind() != "Cluster" {
		return nil
	}
	target, _, _ := unstructured.NestedString(u.Object, "status", "targetPrimary")
	w.call("switchover " + target)
	promoted := client.RawPatch(types.MergePatchType, []byte(`{"status":{"currentPrimary":"`+target+`"}}`))
	return c.SubResource("status").Patch(ctx, u, promoted)
}

func (w *actionWorld) newJobs() *Actions {
	return NewActions(ActionDeps{
		Client:    w.c,
		Admission: w.adm,
		Nodes:     func(context.Context) (talos.Cluster, error) { return w.talos, nil },
		Copies:    w,
		Announce: func(context.Context) error {
			w.call("announce")
			return nil
		},
		ClosePeer:       func(addr netip.Addr) { w.call("close " + addr.String()) },
		Audit:           w.audit,
		Self:            w.self,
		HandsOver:       w.handsOver,
		CouldHandOver:   w.couldHandOver,
		HandOverAnyway:  w.handOverAnyway,
		HandOverTimeout: w.handOverTimeout,
		Log:             slog.New(slog.NewTextHandler(io.Discard, nil)),
		Poll:            time.Millisecond,
		DrainTimeout:    2 * time.Second,
		ReadyTimeout:    2 * time.Second,
	})
}

func (w *actionWorld) appliance() *v1alpha1.Appliance {
	w.t.Helper()
	return readAppliance(w.t, w.c)
}

// start starts action on node and waits until it ended.
func (w *actionWorld) start(action, node string) *v1alpha1.NodeAction {
	w.t.Helper()
	if err := w.jobs.Start(context.Background(), action, node, "admin"); err != nil {
		w.t.Fatalf("%s %s: %v", action, node, err)
	}
	return w.wait()
}

// wait waits until the action ended and returns it.
func (w *actionWorld) wait() *v1alpha1.NodeAction {
	w.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if act := w.appliance().Status.Cluster.Action; act != nil && !act.Running() && !w.jobs.busy() {
			return act
		}
		time.Sleep(2 * time.Millisecond)
	}
	w.t.Fatal("the action did not end")
	return nil
}

func (w *actionWorld) kubeNode(name string) *corev1.Node {
	w.t.Helper()
	kn := &corev1.Node{}
	if err := w.c.Get(context.Background(), client.ObjectKey{Name: name}, kn); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		w.t.Fatal(err)
	}
	return kn
}

func (w *actionWorld) podExists(namespace, name string) bool {
	err := w.c.Get(context.Background(), client.ObjectKey{Namespace: namespace, Name: name}, &corev1.Pod{})
	return err == nil
}

func wantDone(t *testing.T, act *v1alpha1.NodeAction) {
	t.Helper()
	if act.Step != v1alpha1.ActionStepDone || act.Failure != "" {
		t.Fatalf("action %+v, want it done", act)
	}
}

// before reports whether the first call with prefix first comes before the first one with prefix second.
func before(calls []string, first, second string) bool {
	i := slices.IndexFunc(calls, func(c string) bool { return strings.HasPrefix(c, first) })
	j := slices.IndexFunc(calls, func(c string) bool { return strings.HasPrefix(c, second) })
	return i >= 0 && (j < 0 || i < j)
}

// TestNodeActionsKeepMajority: draining, rebooting, shutting down or removing a voting node while another voting node
// is down or drained is refused with a reason, and changes nothing; a worker and a node that is down are not held up.
func TestNodeActionsKeepMajority(t *testing.T) {
	ctx := context.Background()
	w := newActionWorld(t, actionAppliance())
	w.talos.setHealthy("ilm3", false)
	for _, action := range []string{v1alpha1.NodeActionDrain, v1alpha1.NodeActionReboot, v1alpha1.NodeActionShutdown, v1alpha1.NodeActionRemove} {
		wantReason(t, w.jobs.Start(ctx, action, "ilm2.example.com", "admin"), ReasonMajority)
	}
	if calls := w.snapshot(); len(calls) != 0 || w.adm.held || w.jobs.busy() {
		t.Fatalf("refused actions did %v, held the admission %v", calls, w.adm.held)
	}
	if st := w.appliance().Status.Cluster; st.Action != nil {
		t.Fatalf("refused actions recorded %+v", st.Action)
	}
	wantDone(t, w.start(v1alpha1.NodeActionDrain, "ilm4.example.com"))
	wantDone(t, w.start(v1alpha1.NodeActionUndrain, "ilm4.example.com"))

	w.talos.setHealthy("ilm3", true)
	a := w.appliance()
	a.Spec.Cluster.Nodes[2].Maintenance = true
	if err := w.c.Update(ctx, a); err != nil {
		t.Fatal(err)
	}
	wantReason(t, w.jobs.Start(ctx, v1alpha1.NodeActionReboot, "ilm2.example.com", "admin"), ReasonMajority)
	wantDone(t, w.start(v1alpha1.NodeActionDrain, "ilm3.example.com"))
}

// TestDrainSwitchesPrimaryFirst: draining the node of the database primary makes a replica on another node the primary
// before the node is cordoned and its pods evicted; the manager, static and finished pods stay.
func TestDrainSwitchesPrimaryFirst(t *testing.T) {
	w := newActionWorld(t, actionAppliance())
	act := w.start(v1alpha1.NodeActionDrain, "ilm2.example.com")
	wantDone(t, act)
	calls := w.snapshot()
	if !before(calls, "switchover ilm-db-", "evict") || slices.Contains(calls, "switchover ilm-db-2") {
		t.Errorf("calls %v, want a switchover to a replica on another node before any eviction", calls)
	}
	kn := w.kubeNode("ilm2")
	if !kn.Spec.Unschedulable {
		t.Error("the drained node is schedulable")
	}
	if !w.appliance().Spec.NodeNamed("ilm2.example.com").Maintenance {
		t.Error("the drained node is not in maintenance")
	}
	for _, gone := range []string{"ilm-db-2", "core-ilm2"} {
		if w.podExists(platform.Namespace, gone) {
			t.Errorf("pod %s is left on the drained node", gone)
		}
	}
	if !w.podExists("appliance-system", "appliance-manager-ilm2") || !w.podExists("kube-system", "kube-apiserver-ilm2") ||
		!w.podExists(platform.Namespace, "job-ilm2") {
		t.Error("a DaemonSet, static or finished pod was evicted")
	}
	if e := w.audit.snapshot(); len(e) != 1 || e[0].Action != AuditNodeAction || e[0].Result != "success" ||
		e[0].Details["action"] != v1alpha1.NodeActionDrain || e[0].Details["node"] != "ilm2.example.com" {
		t.Errorf("audit %+v, want the drain recorded", e)
	}

	wantDone(t, w.start(v1alpha1.NodeActionUndrain, "ilm2.example.com"))
	if w.kubeNode("ilm2").Spec.Unschedulable || w.appliance().Spec.NodeNamed("ilm2.example.com").Maintenance {
		t.Error("the undrained node is still out of service")
	}
}

// TestDrainAndUndrainANode drains a node as the drain action does and returns it to service, without an action.
func TestDrainAndUndrainANode(t *testing.T) {
	w := newActionWorld(t, actionAppliance())
	node := *w.appliance().Spec.NodeNamed("ilm2.example.com")
	if err := w.jobs.Drain(t.Context(), node, false); err != nil {
		t.Fatal(err)
	}
	if !w.kubeNode("ilm2").Spec.Unschedulable || !w.appliance().Spec.NodeNamed(node.HostName).Maintenance ||
		w.podExists(platform.Namespace, "core-ilm2") || !before(w.snapshot(), "switchover ilm-db-", "evict") {
		t.Errorf("calls %v, want the node drained with the primary moved first", w.snapshot())
	}
	if err := w.jobs.Undrain(t.Context(), node); err != nil {
		t.Fatal(err)
	}
	if w.kubeNode("ilm2").Spec.Unschedulable || w.appliance().Spec.NodeNamed(node.HostName).Maintenance {
		t.Error("the undrained node is still out of service")
	}
	if a := w.appliance(); a.Status.Cluster != nil && a.Status.Cluster.Action != nil || len(w.audit.snapshot()) != 0 {
		t.Error("draining a node recorded a node action")
	}
}

// TestDrainFailsWithItsReason: a drain whose evictions a disruption budget keeps refusing fails with its reason.
func TestDrainFailsWithItsReason(t *testing.T) {
	w := newActionWorld(t, actionAppliance())
	w.pdbBlocks = 1 << 30
	err := w.jobs.Drain(t.Context(), *w.appliance().Spec.NodeNamed("ilm2.example.com"), false)
	if Reason(err) != ReasonDrainTimedOut {
		t.Errorf("drain %v, want %s", err, ReasonDrainTimedOut)
	}
}

// TestDrainLeavesTheSingleInstance: a drain for the reboot of a cluster with a single database instance evicts what it
// can and leaves the instance, and a pod whose disruption budget keeps refusing its eviction, to stop with the node.
func TestDrainLeavesTheSingleInstance(t *testing.T) {
	w := newActionWorld(t, actionAppliance())
	ctx := t.Context()
	for _, name := range []string{"ilm-db-1", "ilm-db-3"} {
		if err := w.c.Delete(ctx, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: platform.Namespace, Name: name}}); err != nil {
			t.Fatal(err)
		}
	}
	w.pdbBlocks = 1 << 30
	if err := w.jobs.Drain(ctx, *w.appliance().Spec.NodeNamed("ilm2.example.com"), true); err != nil {
		t.Fatalf("drain %v, want the instance and the guarded pod left", err)
	}
	calls := w.snapshot()
	if slices.Contains(calls, "evict ilm-db-2") || !slices.Contains(calls, "evict core-ilm2") {
		t.Errorf("calls %v, want the guarded pod tried and the instance left alone", calls)
	}
	if !w.kubeNode("ilm2").Spec.Unschedulable || !w.podExists(platform.Namespace, "ilm-db-2") ||
		!w.podExists(platform.Namespace, "core-ilm2") {
		t.Error("the node is not cordoned, or the instance or the guarded pod is gone")
	}
}

// TestDrainRespectsPDB: an eviction a disruption budget refuses is tried again until it is allowed; one that is never
// allowed within the limit fails the drain and leaves the node cordoned.
func TestDrainRespectsPDB(t *testing.T) {
	w := newActionWorld(t, actionAppliance())
	w.pdbBlocks = 3
	wantDone(t, w.start(v1alpha1.NodeActionDrain, "ilm3.example.com"))
	evictions := 0
	for _, c := range w.snapshot() {
		if c == "evict core-ilm3" {
			evictions++
		}
	}
	if evictions != 4 {
		t.Errorf("%d evictions of the guarded pod, want 3 refused and 1 allowed", evictions)
	}

	w = newActionWorld(t, actionAppliance())
	w.pdbBlocks = 1 << 30
	act := w.start(v1alpha1.NodeActionDrain, "ilm3.example.com")
	if act.Failure != ReasonDrainTimedOut || act.Step != v1alpha1.ActionStepEvict {
		t.Errorf("action %+v, want it failed at evict with %s", act, ReasonDrainTimedOut)
	}
	if !w.kubeNode("ilm3").Spec.Unschedulable || !w.podExists(platform.Namespace, "core-ilm3") {
		t.Error("the node is not cordoned or the guarded pod is gone")
	}
	if e := w.audit.snapshot(); len(e) != 1 || e[0].Result != "failure" || e[0].Details["reason"] != ReasonDrainTimedOut {
		t.Errorf("audit %+v, want the failure recorded", e)
	}
}

// TestRemoveDeletesPeerCertificate: removing a voting node drains it, shrinks the platform while the node is still a
// voting node of the spec, moves its copies, removes its etcd member, resets it, deletes its peer certificate and
// Kubernetes node, closes its peer connections and removes it from the spec.
func TestRemoveDeletesPeerCertificate(t *testing.T) {
	w := newActionWorld(t, actionAppliance())
	act := w.start(v1alpha1.NodeActionRemove, "ilm3.example.com")
	wantDone(t, act)
	calls := w.snapshot()
	order := []string{"evict", "shrink ilm3.example.com for ilm.example.com,ilm2.example.com", "copies ilm3.example.com", "etcd ilm3", "reset ilm3",
		"delete node/ilm3", "delete " + peer.SecretName("ilm3"), "close 10.0.1.13", "announce"}
	for i := 1; i < len(order); i++ {
		if !before(calls, order[i-1], order[i]) {
			t.Errorf("calls %v, want %q before %q", calls, order[i-1], order[i])
		}
	}
	if !slices.Contains(w.shrinkVoting, "ilm3.example.com") {
		t.Errorf("shrunk with voting nodes %v, want the removed node still among them", w.shrinkVoting)
	}
	ctx := context.Background()
	if err := w.c.Get(ctx, client.ObjectKey{Namespace: certs.Namespace, Name: peer.SecretName("ilm3")}, peerCertObject("ilm3")); !apierrors.IsNotFound(err) {
		t.Errorf("peer certificate: %v, want it deleted", err)
	}
	if err := w.c.Get(ctx, client.ObjectKey{Namespace: certs.Namespace, Name: peer.SecretName("ilm3")}, &corev1.Secret{}); !apierrors.IsNotFound(err) {
		t.Errorf("peer Secret: %v, want it deleted", err)
	}
	if w.kubeNode("ilm3") != nil || w.appliance().Spec.NodeNamed("ilm3.example.com") != nil {
		t.Error("the removed node is left in Kubernetes or the spec")
	}
	if ms, _ := w.talos.EtcdMembers(ctx); MemberOf(ms, "ilm3") != nil {
		t.Error("the removed node is left in etcd")
	}

	wantDone(t, w.start(v1alpha1.NodeActionRemove, "ilm4.example.com"))
	if calls := w.snapshot(); slices.Contains(calls, "copies ilm4.example.com") || !slices.Contains(calls, "reset ilm4") {
		t.Errorf("calls %v, want the worker reset without platform copies", calls)
	}
}

// TestRemoveFirstNodeKeepsItsBackupName: the first node's host name, which the backups are named after, is recorded
// among the backup host names before the node leaves the spec, also when no backup recorded it yet; removing another
// node records nothing.
func TestRemoveFirstNodeKeepsItsBackupName(t *testing.T) {
	w := newActionWorld(t, actionAppliance())
	wantDone(t, w.start(v1alpha1.NodeActionRemove, "ilm3.example.com"))
	if b := w.appliance().Status.Backup; b != nil && len(b.HostNames) > 0 {
		t.Errorf("backup host names %v after removing another node, want none", b.HostNames)
	}
	w.self = "ilm2"
	w.jobs = w.newJobs()
	wantDone(t, w.start(v1alpha1.NodeActionRemove, "ilm.example.com"))
	if b := w.appliance().Status.Backup; b == nil || !slices.Equal(b.HostNames, []string{"ilm.example.com"}) {
		t.Errorf("backup status %+v, want the removed first node's host name kept", b)
	}
}

// TestRemoveFailsWhenTheNodeCannotBeReset: a node that refuses its reset is not deleted from Kubernetes, where its
// kubelet would register it again; the failure names the step.
func TestRemoveFailsWhenTheNodeCannotBeReset(t *testing.T) {
	w := newActionWorld(t, actionAppliance())
	w.resetErr = errors.New("unreachable")
	act := w.start(v1alpha1.NodeActionRemove, "ilm4.example.com")
	if act.Failure != ReasonResetFailed || act.Step != v1alpha1.ActionStepReset {
		t.Errorf("action %+v, want it failed at reset", act)
	}
	if w.kubeNode("ilm4") == nil {
		t.Error("the node that was not reset is deleted from Kubernetes")
	}
}

// TestRetriedRemovalResumes: retrying the removal of a voting node that failed past its platform shrink goes on from
// the failed step, so that the platform keeps the sizing without the node and the node is not drained again.
func TestRetriedRemovalResumes(t *testing.T) {
	w := newActionWorld(t, actionAppliance())
	w.resetErr = errors.New("unreachable")
	if act := w.start(v1alpha1.NodeActionRemove, "ilm3.example.com"); act.Failure != ReasonResetFailed {
		t.Fatalf("action %+v, want it failed at reset", act)
	}
	shrunk := SizingOf(w.appliance())
	w.resetErr = nil
	before := len(w.snapshot())
	if err := w.jobs.Start(context.Background(), v1alpha1.NodeActionRemove, "ilm3", "admin"); err != nil {
		t.Fatal(err)
	}
	if act := w.appliance().Status.Cluster.Action; act.Step != v1alpha1.ActionStepReset && act.Step != v1alpha1.ActionStepNode &&
		act.Step != v1alpha1.ActionStepEntry && act.Step != v1alpha1.ActionStepDone {
		t.Errorf("the retry recorded step %s, want it to resume at reset", act.Step)
	}
	if got := SizingOf(w.appliance()); got != shrunk && w.appliance().Spec.NodeNamed("ilm3.example.com") != nil {
		t.Errorf("sizing %+v while the retry runs, want %+v", got, shrunk)
	}
	wantDone(t, w.wait())
	retry := w.snapshot()[before:]
	if !slices.Contains(retry, "reset ilm3") || slices.ContainsFunc(retry, func(c string) bool {
		return strings.HasPrefix(c, "shrink") || strings.HasPrefix(c, "evict") || strings.HasPrefix(c, "switchover") || strings.HasPrefix(c, "copies")
	}) {
		t.Errorf("retry calls %v, want the reset without a drain or another shrink", retry)
	}
}

// TestRemoveDownToOne: the second voting node is removed without a platform shrink; the last node, the leader's own,
// cannot be removed.
func TestRemoveDownToOne(t *testing.T) {
	a := actionAppliance()
	a.Spec.Cluster.Nodes = a.Spec.Cluster.Nodes[:2]
	w := newActionWorld(t, a)
	w.talos.members = w.talos.members[:2]
	wantDone(t, w.start(v1alpha1.NodeActionRemove, "ilm2.example.com"))
	if calls := w.snapshot(); slices.ContainsFunc(calls, func(c string) bool { return strings.HasPrefix(c, "shrink") }) ||
		!slices.Contains(calls, "etcd ilm2") {
		t.Errorf("calls %v, want the member removed and no shrink", calls)
	}
	if nodes := w.appliance().Spec.Cluster.Nodes; len(nodes) != 1 || nodes[0].HostName != "ilm.example.com" {
		t.Errorf("nodes %+v, want the first node alone", nodes)
	}
	wantReason(t, w.jobs.Start(context.Background(), v1alpha1.NodeActionRemove, "ilm.example.com", "admin"), ReasonMajority)
}

// TestReplaceDeadVotingNode: a voting node that is down is removed from etcd, Kubernetes and the spec without
// reaching it, its copies are deleted, and the action keeps its address and tags for its replacement. A node that
// runs is not replaced; a stray etcd member without an entry is.
func TestReplaceDeadVotingNode(t *testing.T) {
	ctx := context.Background()
	w := newActionWorld(t, actionAppliance())
	wantReason(t, w.jobs.Start(ctx, v1alpha1.NodeActionReplace, "ilm3.example.com", "admin"), ReasonNodeUp)

	w.talos.setHealthy("ilm3", false)
	kn := w.kubeNode("ilm3")
	kn.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionUnknown}}
	if err := w.c.Status().Update(ctx, kn); err != nil {
		t.Fatal(err)
	}
	act := w.start(v1alpha1.NodeActionReplace, "ilm3.example.com")
	wantDone(t, act)
	if act.Address != "10.0.1.13/24" || act.Gateway != "10.0.1.1" || !slices.Equal(act.Tags, []string{"edge"}) || act.Role != v1alpha1.NodeRoleVoting {
		t.Errorf("action %+v, want the node's address, gateway, tags and role", act)
	}
	calls := w.snapshot()
	for _, c := range calls {
		if strings.HasSuffix(c, " ilm3") && !strings.HasPrefix(c, "etcd") {
			t.Errorf("the dead node was reached: %s", c)
		}
	}
	// The rebuilt copies wait for the replacement; the platform keeps its size.
	if !slices.Contains(calls, "etcd ilm3") || !slices.Contains(calls, "copies ilm3.example.com") ||
		slices.ContainsFunc(calls, func(c string) bool { return strings.HasPrefix(c, "shrink") }) {
		t.Errorf("calls %v, want the member removed and the copies deleted without a shrink", calls)
	}
	if w.kubeNode("ilm3") != nil || w.appliance().Spec.NodeNamed("ilm3.example.com") != nil {
		t.Error("the node was not removed")
	}

	// A promoted member whose join stalled has no entry; removing it unblocks additions, once its Kubernetes node is down.
	w.talos.members = append(w.talos.members, talos.EtcdMember{ID: 7, HostName: "ilm5", Healthy: true})
	stray := bootedNode("ilm5", "10.0.1.15", true)
	w.create(stray)
	wantReason(t, w.jobs.Start(ctx, v1alpha1.NodeActionRemove, "ilm5", "admin"), ReasonNodeUp)
	stray.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionUnknown}}
	if err := w.c.Status().Update(ctx, stray); err != nil {
		t.Fatal(err)
	}
	// Its etcd member, still healthy, counts as down for the majority and goes too.
	act = w.start(v1alpha1.NodeActionRemove, "ilm5")
	wantDone(t, act)
	if !act.Stray || w.kubeNode("ilm5") != nil || !slices.Contains(w.snapshot(), "etcd ilm5") || slices.Contains(w.snapshot(), "reset ilm5") {
		t.Errorf("stray %+v, calls %v: want its member and node removed without reaching it", act, w.snapshot())
	}
	wantReason(t, w.jobs.Start(ctx, v1alpha1.NodeActionRemove, "ilm9", "admin"), ReasonUnknownNode)
}

// TestKitOutOfDateAfterReplace: a removed or replaced node leaves the nodes the recovery kit covers, so the node that
// takes its place, under the same name and with a passphrase of its own, makes the kit out of date. Its recorded
// signing key goes as well: the node that takes its place is installed with a key of its own.
func TestKitOutOfDateAfterReplace(t *testing.T) {
	ctx := context.Background()
	a := actionAppliance()
	covered := []string{"ilm.example.com", "ilm2.example.com", "ilm3.example.com", "ilm4.example.com"}
	a.Status.RecoveryKit = &v1alpha1.RecoveryKitStatus{Recipient: "age1abc", Issuance: "one", Confirmed: true,
		Nodes: slices.Clone(covered), ConfirmedNodes: slices.Clone(covered)}
	a.Status.Cluster = &v1alpha1.ClusterStatus{}
	for _, n := range covered {
		a.Status.Cluster.Nodes = append(a.Status.Cluster.Nodes, v1alpha1.NodeStatus{HostName: n, SigningKeyFingerprint: "AA:BB"})
	}
	w := newActionWorld(t, a)
	wantDone(t, w.start(v1alpha1.NodeActionRemove, "ilm4.example.com"))
	w.talos.setHealthy("ilm3", false)
	kn := w.kubeNode("ilm3")
	kn.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionUnknown}}
	if err := w.c.Status().Update(ctx, kn); err != nil {
		t.Fatal(err)
	}
	wantDone(t, w.start(v1alpha1.NodeActionReplace, "ilm3.example.com"))

	st := w.appliance().Status.RecoveryKit
	if want := covered[:2]; !slices.Equal(st.Nodes, want) || !slices.Equal(st.ConfirmedNodes, want) {
		t.Errorf("kit status %+v, want it to cover %v", st, want)
	}
	if recovery.OutOfDate(st, covered[:2]) || !recovery.OutOfDate(st, covered[:3]) {
		t.Error("the kit is not out of date once the replacement joined, or out of date before")
	}
	nodes := w.appliance().Status.Cluster.Nodes
	if len(nodes) != len(covered) {
		t.Fatalf("node status %+v, want the %d nodes", nodes, len(covered))
	}
	for _, n := range nodes {
		if want := map[bool]string{true: "AA:BB", false: ""}[slices.Contains(covered[:2], n.HostName)]; n.SigningKeyFingerprint != want {
			t.Errorf("signing key of %s %q, want %q", n.HostName, n.SigningKeyFingerprint, want)
		}
	}
}

// TestActionsWaitForTheReplacement: once a voting node was replaced, no other node action and no cluster shutdown
// starts until its replacement joined, as the platform keeps its three-node sizing only until then. The removal of a
// stray member, such as the replacement's stalled join, goes on (TestReplaceDeadVotingNode).
func TestActionsWaitForTheReplacement(t *testing.T) {
	ctx := context.Background()
	w := newActionWorld(t, actionAppliance())
	w.talos.setHealthy("ilm3", false)
	kn := w.kubeNode("ilm3")
	kn.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionUnknown}}
	if err := w.c.Status().Update(ctx, kn); err != nil {
		t.Fatal(err)
	}
	wantDone(t, w.start(v1alpha1.NodeActionReplace, "ilm3.example.com"))

	for _, tc := range []struct{ action, node string }{
		{v1alpha1.NodeActionReboot, "ilm4.example.com"},
		{v1alpha1.NodeActionDrain, "ilm4.example.com"},
		{v1alpha1.NodeActionRemove, "ilm4.example.com"},
		{v1alpha1.NodeActionRemove, "ilm2.example.com"},
		{v1alpha1.NodeActionShutdownCluster, ""},
	} {
		err := w.jobs.Start(ctx, tc.action, tc.node, "admin")
		wantReason(t, err, ReasonReplacing)
		var refused *Error
		if errors.As(err, &refused) && refused.Node != "ilm3.example.com" {
			t.Errorf("%s %s refused for node %q, want the replaced node", tc.action, tc.node, refused.Node)
		}
	}
	if !replaced(w.appliance()) {
		t.Fatal("a refused action replaced the replace in the status")
	}

	// The removal of a stray member, the replacement's stalled join, keeps the pending replacement.
	w.talos.members = append(w.talos.members, talos.EtcdMember{ID: 7, HostName: "ilm5", Healthy: false})
	wantDone(t, w.start(v1alpha1.NodeActionRemove, "ilm5"))
	if !replaced(w.appliance()) || sizingVoting(w.appliance()) != 3 {
		t.Fatalf("a stray removal dropped the pending replacement: sizing for %d voting nodes", sizingVoting(w.appliance()))
	}
	wantReason(t, w.jobs.Start(ctx, v1alpha1.NodeActionReboot, "ilm4.example.com", "admin"), ReasonReplacing)

	// The replacement joins under another host name, in the replaced node's voting slot.
	joins := NewJoins(JoinDeps{Client: w.c, Admission: &fakeAdmission{}, Log: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err := joins.addEntry(ctx, &v1alpha1.JoiningNode{HostName: "ilm6.example.com", Address: "10.0.1.16/24", Role: v1alpha1.NodeRoleVoting}); err != nil {
		t.Fatal(err)
	}
	if replaced(w.appliance()) || sizingVoting(w.appliance()) != 3 {
		t.Fatalf("the replacement under another host name did not lift the gate: sizing for %d voting nodes", sizingVoting(w.appliance()))
	}
	w.create(bootedNode("ilm6", "10.0.1.16", true))
	w.talos.members = append(w.talos.members, talos.EtcdMember{ID: 9, HostName: "ilm6", Healthy: true})
	wantDone(t, w.start(v1alpha1.NodeActionReboot, "ilm4.example.com"))
	wantDone(t, w.start(v1alpha1.NodeActionRemove, "ilm4.example.com"))
}

// TestWorkerJoinKeepsThePendingReplacement: a worker that joins takes no voting slot, so the replaced voting node's
// replacement is still awaited.
func TestWorkerJoinKeepsThePendingReplacement(t *testing.T) {
	ctx := context.Background()
	a := actionAppliance()
	a.Spec.Cluster.Nodes = slices.DeleteFunc(a.Spec.Cluster.Nodes, func(n v1alpha1.ClusterNode) bool { return n.HostName == "ilm3.example.com" })
	a.Status.Cluster.Replacing = "ilm3.example.com"
	w := newActionWorld(t, a)
	joins := NewJoins(JoinDeps{Client: w.c, Admission: &fakeAdmission{}, Log: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err := joins.addEntry(ctx, &v1alpha1.JoiningNode{HostName: "ilm7.example.com", Address: "10.0.1.17/24", Role: v1alpha1.NodeRoleWorker}); err != nil {
		t.Fatal(err)
	}
	if !replaced(w.appliance()) {
		t.Error("a worker's join lifted the pending replacement")
	}
}

func (w *actionWorld) create(obj client.Object) {
	w.t.Helper()
	if err := w.c.Create(context.Background(), obj); err != nil {
		w.t.Fatal(err)
	}
}

// TestCBOMStoreHoldsItsNode: the node that holds the volume of the running on-appliance CBOM store is neither removed
// nor, once lost, replaced: the volume stays bound to it. Another node is.
func TestCBOMStoreHoldsItsNode(t *testing.T) {
	ctx := context.Background()
	w := newActionWorld(t, cbomAppliance(v1alpha1.CBOMStorageAppliance), storeClaim(corev1.ClaimBound))
	wantReason(t, w.jobs.Start(ctx, v1alpha1.NodeActionRemove, "ilm4.example.com", "admin"), ReasonCBOMStoreOnNode)
	kn := w.kubeNode("ilm4")
	kn.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionUnknown}}
	if err := w.c.Status().Update(ctx, kn); err != nil {
		t.Fatal(err)
	}
	wantReason(t, w.jobs.Start(ctx, v1alpha1.NodeActionReplace, "ilm4.example.com", "admin"), ReasonCBOMStoreOnNode)
	if err := w.c.Delete(ctx, kn); err != nil {
		t.Fatal(err)
	}
	wantReason(t, w.jobs.Start(ctx, v1alpha1.NodeActionReplace, "ilm4.example.com", "admin"), ReasonCBOMStoreOnNode)
	wantDone(t, w.start(v1alpha1.NodeActionRemove, "ilm3.example.com"))
}

// TestCBOMClaimNoStoreUses: a claim left on the node by a store that now keeps its CBOMs in external storage, or one
// that is not bound, does not hold the node.
func TestCBOMClaimNoStoreUses(t *testing.T) {
	for _, tc := range []struct {
		storage string
		phase   corev1.PersistentVolumeClaimPhase
	}{
		{v1alpha1.CBOMStorageS3, corev1.ClaimBound},
		{v1alpha1.CBOMStorageAppliance, corev1.ClaimPending},
	} {
		w := newActionWorld(t, cbomAppliance(tc.storage), storeClaim(tc.phase))
		wantDone(t, w.start(v1alpha1.NodeActionRemove, "ilm4.example.com"))
	}
}

// TestNShieldKeyDataHoldsItsNode: the node the key data claim of an nShield HSM profile is bound to is neither removed
// nor, once lost, replaced: the key blobs, which backups do not include, would go with it. Another node is, and so is
// the node once the profile is removed, or while its claim is not bound.
func TestNShieldKeyDataHoldsItsNode(t *testing.T) {
	ctx := context.Background()
	w := newActionWorld(t, nShieldAppliance(), keyDataClaim(corev1.ClaimBound))
	wantReason(t, w.jobs.Start(ctx, v1alpha1.NodeActionRemove, "ilm4.example.com", "admin"), ReasonHsmKeyDataOnNode)
	kn := w.kubeNode("ilm4")
	if err := w.c.Delete(ctx, kn); err != nil {
		t.Fatal(err)
	}
	wantReason(t, w.jobs.Start(ctx, v1alpha1.NodeActionReplace, "ilm4.example.com", "admin"), ReasonHsmKeyDataOnNode)
	wantDone(t, w.start(v1alpha1.NodeActionRemove, "ilm3.example.com"))

	for _, tc := range []struct {
		a     *v1alpha1.Appliance
		phase corev1.PersistentVolumeClaimPhase
	}{{actionAppliance(), corev1.ClaimBound}, {nShieldAppliance(), corev1.ClaimPending}} {
		w := newActionWorld(t, tc.a, keyDataClaim(tc.phase))
		wantDone(t, w.start(v1alpha1.NodeActionRemove, "ilm4.example.com"))
	}
}

// nShieldAppliance is the actions' Appliance with the nShield HSM profile shield.
func nShieldAppliance() *v1alpha1.Appliance {
	a := actionAppliance()
	a.Spec.Hsm = []v1alpha1.HsmProfile{{Name: "shield", Kind: v1alpha1.HsmKindNetwork, Vendor: v1alpha1.HsmVendorNShield}}
	return a
}

// keyDataClaim is the key data claim of the nShield profile shield on ilm4, in phase.
func keyDataClaim(phase corev1.PersistentVolumeClaimPhase) *corev1.PersistentVolumeClaim {
	return &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Namespace: hsm.Namespace, Name: hsm.KeyDataName("shield"), Annotations: map[string]string{SelectedNodeAnnotation: "ilm4"}},
		Status:     corev1.PersistentVolumeClaimStatus{Phase: phase},
	}
}

// cbomAppliance is the actions' Appliance with the CBOM repository on, its storage storage.
func cbomAppliance(storage string) *v1alpha1.Appliance {
	a := actionAppliance()
	if a.Spec.Platform == nil {
		a.Spec.Platform = &v1alpha1.PlatformSpec{}
	}
	a.Spec.Platform.CBOM = &v1alpha1.CBOMSpec{Enabled: true, Storage: storage}
	return a
}

// storeClaim is the CBOM store's claim on ilm4, in phase.
func storeClaim(phase corev1.PersistentVolumeClaimPhase) *corev1.PersistentVolumeClaim {
	return &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Namespace: cbom.Namespace, Name: cbom.StoreClaim, Annotations: map[string]string{SelectedNodeAnnotation: "ilm4"}},
		Status:     corev1.PersistentVolumeClaimStatus{Phase: phase},
	}
}

// TestShutdownClusterOrder: shutting the cluster down stops the workers, then the other voting nodes, then the
// leader's own node, and records the action done before the voting nodes go, so that it does not run again when the
// cluster starts.
func TestShutdownClusterOrder(t *testing.T) {
	w := newActionWorld(t, actionAppliance())
	act := w.start(v1alpha1.NodeActionShutdownCluster, "")
	wantDone(t, act)
	if act.RequestedAt == nil {
		t.Error("the shutdown of the voting nodes was not recorded before it was requested")
	}
	if calls, want := w.snapshot(), []string{"shutdown ilm4", "shutdown ilm2", "shutdown ilm3", "shutdown ilm"}; !slices.Equal(calls, want) {
		t.Errorf("calls %v, want %v", calls, want)
	}

	w = newActionWorld(t, actionAppliance())
	resumed := w.appliance()
	resumed.Status.Cluster.Action = &v1alpha1.NodeAction{
		Action: v1alpha1.NodeActionShutdownCluster, Step: v1alpha1.ActionStepVoting, RequestedAt: &metav1.Time{Time: time.Now()},
		StartedAt: metav1.Now(),
	}
	if err := w.c.Status().Update(context.Background(), resumed); err != nil {
		t.Fatal(err)
	}
	if err := w.jobs.Resume(context.Background()); err != nil {
		t.Fatal(err)
	}
	wantDone(t, w.wait())
	if calls := w.snapshot(); len(calls) != 0 {
		t.Errorf("a cluster that started again was shut down: %v", calls)
	}
}

// TestRebootDrainsAVotingNode: a voting node is drained, rebooted, waited for until it booted again and taken back into
// service; a worker is rebooted without a drain; a node shut down stays in maintenance.
func TestRebootDrainsAVotingNode(t *testing.T) {
	w := newActionWorld(t, actionAppliance())
	wantDone(t, w.start(v1alpha1.NodeActionReboot, "ilm3.example.com"))
	if calls := w.snapshot(); !before(calls, "evict", "reboot ilm3") {
		t.Errorf("calls %v, want the node drained before its reboot", calls)
	}
	if w.kubeNode("ilm3").Spec.Unschedulable || w.appliance().Spec.NodeNamed("ilm3.example.com").Maintenance {
		t.Error("the rebooted node was not taken back into service")
	}

	w = newActionWorld(t, actionAppliance())
	wantDone(t, w.start(v1alpha1.NodeActionReboot, "ilm4.example.com"))
	if calls := w.snapshot(); !slices.Equal(calls, []string{"reboot ilm4"}) {
		t.Errorf("calls %v, want the worker rebooted alone", calls)
	}

	wantDone(t, w.start(v1alpha1.NodeActionShutdown, "ilm3.example.com"))
	if !w.kubeNode("ilm3").Spec.Unschedulable || !w.appliance().Spec.NodeNamed("ilm3.example.com").Maintenance ||
		!slices.Contains(w.snapshot(), "shutdown ilm3") {
		t.Error("the node shut down is not in maintenance")
	}
}

// TestResetResumedAfterLeaderChange: a removal resumed at its reset requests the reset again only while the node still
// runs ready in the boot it was first requested in, as the request was cut off before it reached the node.
func TestResetResumedAfterLeaderChange(t *testing.T) {
	for _, tc := range []struct {
		name   string
		bootID string
		reset  bool
	}{
		{"request cut off", "boot-1", true},
		{"node reset since", "boot-0", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			a := actionAppliance()
			a.Status.Cluster.Action = &v1alpha1.NodeAction{
				Action: v1alpha1.NodeActionRemove, Node: "ilm4.example.com", Role: v1alpha1.NodeRoleWorker, Step: v1alpha1.ActionStepReset,
				BootID: tc.bootID, RequestedAt: &metav1.Time{Time: time.Now()}, StartedAt: metav1.Now(),
			}
			w := newActionWorld(t, a)
			next, cancel := context.WithCancel(ctx)
			defer cancel()
			go func() { _ = w.jobs.KeepResuming(next) }()
			wantDone(t, w.wait())
			if got := slices.Contains(w.snapshot(), "reset ilm4"); got != tc.reset {
				t.Errorf("calls %v, reset requested again %t, want %t", w.snapshot(), got, tc.reset)
			}
		})
	}
}

// TestActionResumesAfterLeaderChange: a reboot cut off by the end of the leadership is resumed by the next leader at
// its recorded step: the node is not rebooted again, it is taken back into service once it booted, and the admission
// is released at the end.
func TestActionResumesAfterLeaderChange(t *testing.T) {
	ctx := context.Background()
	w := newActionWorld(t, actionAppliance())
	kn := w.kubeNode("ilm3")
	kn.Spec.Unschedulable = true
	if err := w.c.Update(ctx, kn); err != nil {
		t.Fatal(err)
	}
	a := w.appliance()
	a.Status.Cluster.Action = &v1alpha1.NodeAction{
		Action: v1alpha1.NodeActionReboot, Node: "ilm3.example.com", Role: v1alpha1.NodeRoleVoting, Drains: true,
		Step: v1alpha1.ActionStepReboot, BootID: "boot-1", RequestedAt: &metav1.Time{Time: time.Now()}, StartedAt: metav1.Now(),
	}
	if err := w.c.Status().Update(ctx, a); err != nil {
		t.Fatal(err)
	}

	leading, stop := context.WithCancel(ctx)
	resumed := make(chan struct{})
	go func() { _ = w.jobs.KeepResuming(leading); close(resumed) }()
	deadline := time.Now().Add(5 * time.Second)
	for !w.jobs.busy() && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if !w.jobs.busy() {
		t.Fatal("the action was not resumed")
	}
	stop()
	<-resumed
	for w.jobs.busy() && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if act := w.appliance().Status.Cluster.Action; !act.Running() || act.Step != v1alpha1.ActionStepReboot {
		t.Fatalf("action %+v after the leadership ended, want it running at reboot", act)
	}

	w.jobs = w.newJobs()
	w.boot(ctx, "ilm3", "boot-2")
	next, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() { _ = w.jobs.KeepResuming(next) }()
	wantDone(t, w.wait())
	if calls := w.snapshot(); slices.Contains(calls, "reboot ilm3") {
		t.Errorf("calls %v, the node was rebooted again", calls)
	}
	if w.kubeNode("ilm3").Spec.Unschedulable || w.adm.held {
		t.Error("the node was not taken back into service or the admission is still held")
	}
}

// TestActionRefusals: an action is refused before setup is complete, while another long operation, an address change,
// an addition of nodes or another action runs, without the Talos API, and for the node of the only database
// instance to be removed or, once lost, replaced.
func TestActionRefusals(t *testing.T) {
	ctx := context.Background()
	w := newActionWorld(t, actionAppliance())
	w.adm.err = errors.New("backup running")
	wantReason(t, w.jobs.Start(ctx, v1alpha1.NodeActionDrain, "ilm2.example.com", "admin"), ReasonBusy)
	w.adm.err = nil

	for _, tc := range []struct {
		edit   func(*v1alpha1.Appliance)
		reason string
	}{
		{func(a *v1alpha1.Appliance) { a.Status.Setup = "" }, ReasonNotBootstrapped},
		{func(a *v1alpha1.Appliance) { a.Status.Cluster.AddressChange.Step = v1alpha1.AddressStepEndpoint }, ReasonAddressChanging},
		{func(a *v1alpha1.Appliance) {
			a.Status.Cluster.Join = &v1alpha1.NodeJoin{Nodes: []v1alpha1.JoiningNode{{HostName: "ilm5.example.com"}}}
		}, ReasonJoining},
		{func(a *v1alpha1.Appliance) {
			a.Status.Cluster.Action = &v1alpha1.NodeAction{Action: v1alpha1.NodeActionDrain, Step: v1alpha1.ActionStepEvict}
		}, ReasonActing},
	} {
		a := w.appliance()
		saved := a.Status.DeepCopy()
		tc.edit(a)
		if err := w.c.Status().Update(ctx, a); err != nil {
			t.Fatal(err)
		}
		wantReason(t, w.jobs.Start(ctx, v1alpha1.NodeActionDrain, "ilm2.example.com", "admin"), tc.reason)
		a = w.appliance()
		a.Status = *saved
		if err := w.c.Status().Update(ctx, a); err != nil {
			t.Fatal(err)
		}
	}
	// The node of the only database instance cannot be drained of it; the other node is removed instead.
	for _, instance := range []string{"ilm-db-1", "ilm-db-3"} {
		if err := w.c.Delete(ctx, dbPod(instance, "", "replica")); err != nil {
			t.Fatal(err)
		}
	}
	wantReason(t, w.jobs.Start(ctx, v1alpha1.NodeActionRemove, "ilm2.example.com", "admin"), ReasonDatabaseOnNode)
	// Nor can that node be replaced once it is lost: deleting its instance's claim would leave an empty database.
	w.talos.setHealthy("ilm2", false)
	kn := w.kubeNode("ilm2")
	kn.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionUnknown}}
	if err := w.c.Status().Update(ctx, kn); err != nil {
		t.Fatal(err)
	}
	wantReason(t, w.jobs.Start(ctx, v1alpha1.NodeActionReplace, "ilm2.example.com", "admin"), ReasonDatabaseOnNode)
	if err := w.c.Delete(ctx, w.kubeNode("ilm2")); err != nil {
		t.Fatal(err)
	}
	wantReason(t, w.jobs.Start(ctx, v1alpha1.NodeActionReplace, "ilm2.example.com", "admin"), ReasonDatabaseOnNode)
	// An instance recreated after its node went waits, unscheduled, for its claim on that node.
	pending := dbPod("ilm-db-2", "", "primary")
	if err := w.c.Delete(ctx, pending); err != nil {
		t.Fatal(err)
	}
	w.create(pending)
	w.create(&corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{
		Namespace: platform.Namespace, Name: "ilm-db-2", Annotations: map[string]string{SelectedNodeAnnotation: "ilm2"},
	}})
	wantReason(t, w.jobs.Start(ctx, v1alpha1.NodeActionReplace, "ilm2.example.com", "admin"), ReasonDatabaseOnNode)
	if err := w.c.Delete(ctx, pending); err != nil {
		t.Fatal(err)
	}
	w.create(dbPod("ilm-db-2", "ilm2", "primary"))
	w.create(bootedNode("ilm2", "10.0.1.12", true))
	w.talos.setHealthy("ilm2", true)
	if err := w.jobs.Start(ctx, v1alpha1.NodeActionRemove, "ilm3.example.com", "admin"); err != nil {
		t.Errorf("remove of a node without the database instance: %v", err)
	}
	w.wait()
	wantReason(t, w.jobs.Start(ctx, "explode", "ilm2.example.com", "admin"), ReasonUnknownAction)

	// An addition and an address change are refused while an action runs.
	a := w.appliance()
	a.Status.Cluster.Action = &v1alpha1.NodeAction{Action: v1alpha1.NodeActionDrain, Step: v1alpha1.ActionStepEvict}
	if err := admissible(a, 1); Reason(err) != ReasonActing {
		t.Errorf("addition while an action runs: %v, want %s", err, ReasonActing)
	}
}

// TestActionFailures: an action is not started while the Talos API cannot be reached; a switchover the database
// cluster cannot take fails the drain before the node is cordoned; a primary without a replica on another node goes
// with the drain.
func TestActionFailures(t *testing.T) {
	ctx := context.Background()
	w := newActionWorld(t, actionAppliance())
	unreachable := w.newJobs()
	unreachable.deps.Nodes = func(context.Context) (talos.Cluster, error) { return nil, errors.New("no talosconfig") }
	if err := unreachable.Start(ctx, v1alpha1.NodeActionDrain, "ilm2.example.com", "admin"); err == nil || w.adm.held || unreachable.busy() {
		t.Errorf("Start = %v without the Talos API, want an error and nothing held", err)
	}

	db := dbCluster("ilm-db-2")
	if err := w.c.Get(ctx, client.ObjectKeyFromObject(db), db); err != nil {
		t.Fatal(err)
	}
	notReady := client.RawPatch(types.MergePatchType, []byte(`{"status":{"readyInstances":2}}`))
	if err := w.c.Status().Patch(ctx, db, notReady); err != nil {
		t.Fatal(err)
	}
	w.calls = nil
	act := w.start(v1alpha1.NodeActionDrain, "ilm2.example.com")
	if act.Failure != ReasonSwitchoverFailed || act.Step != v1alpha1.ActionStepSwitchover || w.kubeNode("ilm2").Spec.Unschedulable {
		t.Errorf("action %+v, want it failed at the switchover with the node schedulable", act)
	}

	w = newActionWorld(t, actionAppliance())
	for _, replica := range []string{"ilm-db-1", "ilm-db-3"} {
		if err := w.c.Delete(ctx, dbPod(replica, "", "replica")); err != nil {
			t.Fatal(err)
		}
	}
	wantDone(t, w.start(v1alpha1.NodeActionDrain, "ilm2.example.com"))
	if calls := w.snapshot(); slices.ContainsFunc(calls, func(c string) bool { return strings.HasPrefix(c, "switchover") }) {
		t.Errorf("calls %v, want no switchover without a replica", calls)
	}
}

// inMaintenance reports whether the node host is in maintenance, as a manager that hands over reads it.
func (w *actionWorld) inMaintenance(host string) func(context.Context) bool {
	return func(ctx context.Context) bool {
		a, err := appliance(ctx, w.c)
		return err == nil && a.Spec.NodeNamed(host) != nil && a.Spec.NodeNamed(host).Maintenance
	}
}

// waitStep waits until the action is at step.
func (w *actionWorld) waitStep(step string) {
	w.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if act := w.appliance().Status.Cluster.Action; act != nil && act.Step == step {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	w.t.Fatalf("the action did not reach step %s", step)
}

// TestActionOnLeaderNodeHandsOver: removing, rebooting or shutting down the leader's own node drains it, which puts
// it in maintenance; the leader then stops before the step that takes its node down, and the manager that leads next
// resumes the action and completes it. A leader no other manager can relieve goes on itself.
func TestActionOnLeaderNodeHandsOver(t *testing.T) {
	for _, tc := range []struct {
		action string
		down   string
	}{
		{v1alpha1.NodeActionRemove, "reset ilm"},
		{v1alpha1.NodeActionReboot, "reboot ilm"},
		{v1alpha1.NodeActionShutdown, "shutdown ilm"},
	} {
		t.Run(tc.action, func(t *testing.T) {
			ctx := context.Background()
			w := newActionWorld(t, actionAppliance())
			w.handsOver = w.inMaintenance("ilm.example.com")
			w.jobs = w.newJobs()
			leading, stop := context.WithCancel(ctx)
			ended := make(chan struct{})
			go func() { _ = w.jobs.KeepResuming(leading); close(ended) }()
			if err := w.jobs.Start(ctx, tc.action, "ilm.example.com", "admin"); err != nil {
				t.Fatal(err)
			}
			step := v1alpha1.ActionStepCopies
			if tc.action != v1alpha1.NodeActionRemove {
				step = tc.action
			}
			w.waitStep(step)
			time.Sleep(20 * time.Millisecond)
			if calls := w.snapshot(); slices.ContainsFunc(calls, func(c string) bool { return strings.HasSuffix(c, " ilm") || strings.HasPrefix(c, "copies") }) {
				t.Fatalf("the leader took its own node down: %v", calls)
			}
			stop()
			<-ended
			for deadline := time.Now().Add(5 * time.Second); w.jobs.busy() && time.Now().Before(deadline); {
				time.Sleep(time.Millisecond)
			}

			w.self, w.handsOver = "ilm2", nil
			w.jobs = w.newJobs()
			next, cancel := context.WithCancel(ctx)
			defer cancel()
			go func() { _ = w.jobs.KeepResuming(next) }()
			wantDone(t, w.wait())
			if calls := w.snapshot(); !slices.Contains(calls, tc.down) {
				t.Errorf("calls %v, want %q by the next leader", calls, tc.down)
			}
		})
	}

	// Without another manager that can lead, the leader reboots its own node itself.
	w := newActionWorld(t, actionAppliance())
	w.handsOver = func(context.Context) bool { return false }
	w.jobs = w.newJobs()
	wantDone(t, w.start(v1alpha1.NodeActionReboot, "ilm.example.com"))
	if !slices.Contains(w.snapshot(), "reboot ilm") {
		t.Errorf("calls %v, want the leader's node rebooted", w.snapshot())
	}
}

// TestLeaderWaitsForCopiesBeforeHandingOver: removing the leader's own node while another manager could lead but a
// voting node lacks the leader's files waits for the copies to catch up, then hands over; past the wait, it hands over
// anyway. The leader never takes its own node down.
func TestLeaderWaitsForCopiesBeforeHandingOver(t *testing.T) {
	for _, caughtUp := range []bool{true, false} {
		ctx := context.Background()
		w := newActionWorld(t, actionAppliance())
		var behind, forced atomic.Bool
		behind.Store(true)
		maintenance := w.inMaintenance("ilm.example.com")
		w.couldHandOver = maintenance
		w.handsOver = func(ctx context.Context) bool { return maintenance(ctx) && (!behind.Load() || forced.Load()) }
		w.handOverAnyway = func() { forced.Store(true) }
		w.handOverTimeout = time.Hour
		if !caughtUp {
			w.handOverTimeout = 50 * time.Millisecond
		}
		w.jobs = w.newJobs()
		leading, stop := context.WithCancel(ctx)
		ended := make(chan struct{})
		go func() { _ = w.jobs.KeepResuming(leading); close(ended) }()
		if err := w.jobs.Start(ctx, v1alpha1.NodeActionRemove, "ilm.example.com", "admin"); err != nil {
			t.Fatal(err)
		}
		w.waitStep(v1alpha1.ActionStepCopies)
		if caughtUp {
			time.Sleep(20 * time.Millisecond)
			wantOwnNodeUp(t, w)
			behind.Store(false)
		}
		for deadline := time.Now().Add(5 * time.Second); !caughtUp && !forced.Load() && time.Now().Before(deadline); {
			time.Sleep(time.Millisecond)
		}
		time.Sleep(50 * time.Millisecond)
		wantOwnNodeUp(t, w)
		if forced.Load() == caughtUp {
			t.Errorf("caught up %v: handed over anyway %v", caughtUp, forced.Load())
		}
		stop()
		<-ended
	}
}

// wantOwnNodeUp fails t when the leader on ilm took its own node down or removed its copies.
func wantOwnNodeUp(t *testing.T, w *actionWorld) {
	t.Helper()
	if calls := w.snapshot(); slices.ContainsFunc(calls, func(c string) bool { return strings.HasSuffix(c, " ilm") || strings.HasPrefix(c, "copies") }) {
		t.Fatalf("the leader took its own node down: %v", calls)
	}
}

// TestHealthyStrayMemberIsRemoved: a healthy etcd member of no node of the cluster, such as one from a stalled join,
// counts as down for the majority and so blocks a reboot; it can be removed, which the majority allows, and the reboot
// then goes on.
func TestHealthyStrayMemberIsRemoved(t *testing.T) {
	ctx := context.Background()
	w := newActionWorld(t, actionAppliance())
	w.talos.members = append(w.talos.members, talos.EtcdMember{ID: 9, HostName: "ilm9", Healthy: true})
	wantReason(t, w.jobs.Start(ctx, v1alpha1.NodeActionReboot, "ilm2.example.com", "admin"), ReasonMajority)
	if act := w.start(v1alpha1.NodeActionRemove, "ilm9"); !act.Stray || !slices.Contains(w.snapshot(), "etcd ilm9") {
		t.Fatalf("action %+v, calls %v: want the stray member removed", act, w.snapshot())
	}
	wantDone(t, w.start(v1alpha1.NodeActionReboot, "ilm2.example.com"))
}

// TestStrayNameOfAClusterNode: a name that is no node of the cluster but whose first label matches the Kubernetes node
// or etcd member of one, such as a mistyped domain, is no stray: nothing is removed.
func TestStrayNameOfAClusterNode(t *testing.T) {
	ctx := context.Background()
	w := newActionWorld(t, actionAppliance())
	w.talos.setHealthy("ilm3", false)
	kn := w.kubeNode("ilm3")
	kn.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionUnknown}}
	if err := w.c.Status().Update(ctx, kn); err != nil {
		t.Fatal(err)
	}
	for _, action := range []string{v1alpha1.NodeActionRemove, v1alpha1.NodeActionReplace} {
		wantReason(t, w.jobs.Start(ctx, action, "ilm3.other", "admin"), ReasonUnknownNode)
	}
	if err := w.c.Delete(ctx, kn); err != nil {
		t.Fatal(err)
	}
	wantReason(t, w.jobs.Start(ctx, v1alpha1.NodeActionRemove, "ilm3.other", "admin"), ReasonUnknownNode)
	if calls := w.snapshot(); slices.ContainsFunc(calls, func(c string) bool { return strings.HasPrefix(c, "etcd") }) {
		t.Errorf("calls %v, want nothing removed", calls)
	}
}

// TestShutdownClusterReportsANodeThatStaysUp: a ready worker that refuses to shut down fails the cluster shutdown
// before the voting nodes go; one that is down already does not.
func TestShutdownClusterReportsANodeThatStaysUp(t *testing.T) {
	w := newActionWorld(t, actionAppliance())
	w.shutdownFails = "ilm4"
	act := w.start(v1alpha1.NodeActionShutdownCluster, "")
	if act.Failure != ReasonNodeUnreachable || act.Step != v1alpha1.ActionStepWorkers {
		t.Errorf("action %+v, want it failed at the workers", act)
	}
	if calls := w.snapshot(); slices.Contains(calls, "shutdown ilm") {
		t.Errorf("calls %v, want the voting nodes left up", calls)
	}

	w = newActionWorld(t, actionAppliance())
	w.shutdownFails = "ilm4"
	kn := w.kubeNode("ilm4")
	kn.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionUnknown}}
	if err := w.c.Status().Update(context.Background(), kn); err != nil {
		t.Fatal(err)
	}
	wantDone(t, w.start(v1alpha1.NodeActionShutdownCluster, ""))
}

// TestEvictionIsForThePodListed: an eviction names the pod listed by its UID, so that a pod recreated under the same
// name since is not evicted, and the refusal of such an eviction counts as done.
func TestEvictionIsForThePodListed(t *testing.T) {
	ctx := context.Background()
	listed := readyPod(platform.Namespace, "core-0", "ilm3", nil)
	listed.UID = "listed"
	recreated := listed.DeepCopy()
	recreated.UID = "recreated"
	c := fake.NewClientBuilder().WithScheme(newScheme(t)).WithObjects(recreated).WithInterceptorFuncs(interceptor.Funcs{
		SubResourceCreate: func(_ context.Context, _ client.Client, _ string, obj, sub client.Object, _ ...client.SubResourceCreateOption) error {
			e, ok := sub.(*policyv1.Eviction)
			if !ok || e.DeleteOptions == nil || e.DeleteOptions.Preconditions == nil || e.DeleteOptions.Preconditions.UID == nil {
				t.Errorf("eviction %+v without the pod's UID", sub)
				return nil
			}
			if *e.DeleteOptions.Preconditions.UID != recreated.UID {
				return apierrors.NewConflict(corev1.Resource("pods"), obj.GetName(), errors.New("the UID differs"))
			}
			return nil
		},
	}).Build()
	j := NewActions(ActionDeps{Client: c, Log: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err := j.evictPod(ctx, listed); err != nil {
		t.Errorf("evict a pod recreated since it was listed: %v, want it done", err)
	}
}

// TestShortNameIsNoStray: a node of the spec named by its short or Kubernetes node name is that node, never a stray:
// its removal drains and resets it and removes its entry.
func TestShortNameIsNoStray(t *testing.T) {
	w := newActionWorld(t, actionAppliance())
	act := w.start(v1alpha1.NodeActionRemove, "ilm3")
	wantDone(t, act)
	if act.Stray || act.Node != "ilm3.example.com" {
		t.Errorf("action %+v, want the node of the spec", act)
	}
	if calls := w.snapshot(); !slices.Contains(calls, "reset ilm3") || !slices.Contains(calls, "evict core-ilm3") ||
		w.appliance().Spec.NodeNamed("ilm3.example.com") != nil {
		t.Errorf("calls %v: want the node drained, reset and removed from the spec", calls)
	}
}

// TestSoleVotingNodePowers: the only voting node of a cluster with workers reboots and shuts down as a one-node
// cluster does, without a drain or the majority rule; it cannot be removed.
func TestSoleVotingNodePowers(t *testing.T) {
	a := actionAppliance()
	a.Spec.Cluster.Nodes = []v1alpha1.ClusterNode{a.Spec.Cluster.Nodes[0], a.Spec.Cluster.Nodes[3]}
	w := newActionWorld(t, a)
	w.talos.members = w.talos.members[:1]
	wantDone(t, w.start(v1alpha1.NodeActionReboot, "ilm.example.com"))
	wantDone(t, w.start(v1alpha1.NodeActionShutdown, "ilm.example.com"))
	if calls, want := w.snapshot(), []string{"reboot ilm", "shutdown ilm"}; !slices.Equal(calls, want) {
		t.Errorf("calls %v, want %v without a drain", calls, want)
	}
	wantReason(t, w.jobs.Start(context.Background(), v1alpha1.NodeActionRemove, "ilm.example.com", "admin"), ReasonMajority)
}

// TestUndrainReadsNoEtcd: an undrain goes without the Talos API; another action is refused as unavailable.
func TestUndrainReadsNoEtcd(t *testing.T) {
	w := newActionWorld(t, actionAppliance())
	w.jobs.deps.Nodes = func(context.Context) (talos.Cluster, error) { return nil, errors.New("no talosconfig") }
	wantDone(t, w.start(v1alpha1.NodeActionUndrain, "ilm2.example.com"))
	wantReason(t, w.jobs.Start(context.Background(), v1alpha1.NodeActionDrain, "ilm2.example.com", "admin"), ReasonTalosUnavailable)
}
