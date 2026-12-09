package update_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/OmniTrustILM/appliance-ng/api/v1alpha1"
	"github.com/OmniTrustILM/appliance-ng/internal/cluster"
	"github.com/OmniTrustILM/appliance-ng/internal/kube"
	"github.com/OmniTrustILM/appliance-ng/internal/platform"
	"github.com/OmniTrustILM/appliance-ng/internal/release"
	"github.com/OmniTrustILM/appliance-ng/internal/secureboot"
	"github.com/OmniTrustILM/appliance-ng/internal/talos"
	"github.com/OmniTrustILM/appliance-ng/internal/update"
)

// The nodes of the cluster besides the manager's: two more voting nodes and a worker.
const (
	nodeB      = "node-b"
	nodeC      = "node-c"
	nodeWorker = "node-w"
	domain     = ".example.com"
)

// fakeCluster is the Talos API of every node, their etcd members, their drains and the console on each node. Every
// call to a node's Talos API and every drain is logged with the node's name, in order.
type fakeCluster struct {
	e     *systemEnv
	nodes map[string]*fakeNode

	mu sync.Mutex
	// voting are the nodes with an etcd member; unhealthy those whose member is unhealthy.
	voting      []string
	unhealthy   map[string]bool
	consoleDown map[string]bool
	events      []string
	// drainErr fails the drain of the node it names; stays are the nodes drained leaving the single database instance.
	drainErr map[string]error
	stays    []string
	// onEvent, when set, sees each event after it is logged; staleDeadlines are the events at which the status was at
	// the talos step of a cluster with a deadline, which an older release's first boot takes for an overdue hand-over.
	onEvent        func(event string)
	staleDeadlines []string
	// used records any use, which a single node never makes.
	used bool
}

func (c *fakeCluster) log(event string) {
	c.mu.Lock()
	c.used = true
	c.events = append(c.events, event)
	onEvent := c.onEvent
	c.mu.Unlock()
	if onEvent != nil {
		onEvent(event)
	}
	c.checkDeadline(event)
}

// checkDeadline records event as stale when the status at it shows the talos step of a cluster with a deadline.
func (c *fakeCluster) checkDeadline(event string) {
	if c.e == nil {
		return
	}
	a := &v1alpha1.Appliance{}
	if c.e.c.Get(context.Background(), client.ObjectKey{Name: v1alpha1.ApplianceName}, a) != nil {
		return
	}
	if u := a.Status.Update; u != nil && u.Step == update.StepTalos && len(u.Nodes) > 0 && u.Deadline != nil {
		c.set(func(c *fakeCluster) { c.staleDeadlines = append(c.staleDeadlines, event) })
	}
}

// wantNoStaleDeadline checks that the status never showed an older first boot an overdue hand-over mid-update.
func (c *fakeCluster) wantNoStaleDeadline(t *testing.T) {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.staleDeadlines) != 0 {
		t.Errorf("the talos step showed a deadline at %q", c.staleDeadlines)
	}
}

func (c *fakeCluster) Node(name string) update.TalosNode {
	c.mu.Lock()
	c.used = true
	c.mu.Unlock()
	return c.nodes[name]
}

func (c *fakeCluster) EtcdMembers(context.Context) ([]talos.EtcdMember, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.used = true
	var members []talos.EtcdMember
	for i, name := range c.voting {
		members = append(members, talos.EtcdMember{ID: uint64(i + 1), HostName: name, Healthy: !c.unhealthy[name]})
	}
	return members, nil
}

// Drain drains the node; one whose lead the drain gave up, as at the cordon of the leader's own node, fails with the
// cancellation as the drain of the cluster does.
func (c *fakeCluster) Drain(ctx context.Context, node v1alpha1.ClusterNode, stay bool) error {
	name := strings.TrimSuffix(node.HostName, domain)
	c.log(name + " drain")
	c.mu.Lock()
	defer c.mu.Unlock()
	if stay {
		c.stays = append(c.stays, name)
	}
	if ctx.Err() != nil {
		return &cluster.Error{Reason: cluster.ReasonDrainTimedOut}
	}
	return c.drainErr[name]
}

func (c *fakeCluster) Undrain(_ context.Context, node v1alpha1.ClusterNode) error {
	c.log(strings.TrimSuffix(node.HostName, domain) + " undrain")
	return nil
}

// console answers on a voting node, which runs the manager, unless it is down; a worker runs none.
func (c *fakeCluster) console(_ context.Context, name string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.consoleDown[name] || !slices.Contains(c.voting, name) {
		return errors.New("connection refused")
	}
	return nil
}

func (c *fakeCluster) set(change func(c *fakeCluster)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	change(c)
}

// of are the events of the node named node, without its name.
func (c *fakeCluster) of(node string) []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []string
	for _, e := range c.events {
		if name, call, _ := strings.Cut(e, " "); name == node {
			out = append(out, call)
		}
	}
	return out
}

// order are the nodes in the order of their first event that starts with call.
func (c *fakeCluster) order(call string) []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []string
	for _, e := range c.events {
		name, rest, _ := strings.Cut(e, " ")
		if strings.HasPrefix(rest, call) && !slices.Contains(out, name) {
			out = append(out, name)
		}
	}
	return out
}

// talosNode is the fake Talos API of the node named name.
func (e *systemEnv) talosNode(name string) *fakeNode {
	if c, ok := e.cluster.(*fakeCluster); ok && c.nodes[name] != nil {
		return c.nodes[name]
	}
	return e.node
}

// newClusterEnv is the systemEnv on a cluster of the manager's node, the first, with voting more voting nodes and
// workers workers, each node ready with its control plane, a ready DaemonSet pod and its Talos API.
func newClusterEnv(t *testing.T, voting []string, workers ...string) (*systemEnv, *fakeCluster) {
	t.Helper()
	e := newSystemEnv(t)
	c := &fakeCluster{
		e: e, nodes: map[string]*fakeNode{nodeName: e.node}, voting: append([]string{nodeName}, voting...),
		unhealthy: map[string]bool{}, consoleDown: map[string]bool{},
	}
	e.node.log = c.log
	e.cluster, e.drains, e.nodeConsole, e.nodeHealth = c, c, c.console, 10*time.Second
	entries := []v1alpha1.ClusterNode{{HostName: nodeName + domain, Role: v1alpha1.NodeRoleVoting}}
	for _, name := range append(slices.Clone(voting), workers...) {
		role := v1alpha1.NodeRoleVoting
		if slices.Contains(workers, name) {
			role = v1alpha1.NodeRoleWorker
		}
		entries = append(entries, v1alpha1.ClusterNode{HostName: name + domain, Role: role})
		c.nodes[name] = &fakeNode{e: e, name: name, log: c.log, kube: oldKubernetes, talos: oldTalos, extension: fromBundle}
		e.addNode(name, role == v1alpha1.NodeRoleVoting)
	}
	states := map[string]string{}
	for _, entry := range entries {
		states[strings.TrimSuffix(entry.HostName, domain)] = secureboot.Disabled
	}
	e.reportSecureBoot(states)
	ds := e.createDaemonSet()
	for _, name := range append([]string{nodeName}, append(slices.Clone(voting), workers...)...) {
		e.createDaemonSetPod(ds, name)
	}
	e.setSpec(func(a *v1alpha1.Appliance) { a.Spec.Cluster.Nodes = entries })
	e.createPinnedPods(cluster.SizingOf(e.appliance()), voting)
	t.Cleanup(func() {
		for _, name := range append(slices.Clone(voting), workers...) {
			_ = e.c.Delete(context.Background(), &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name}})
		}
	})
	return e, c
}

// createPinnedPods runs the ready database instances and messaging members the platform is sized for as s, on the
// nodes named nodes in turn, and again on the manager's node when nodes run out.
func (e *systemEnv) createPinnedPods(s platform.Sizing, nodes []string) {
	e.t.Helper()
	nodes = append([]string{nodeName}, nodes...)
	for i := range s.Database {
		e.createReadyPinnedPod(fmt.Sprintf("ready-%s-%d", platform.DatabaseCluster, i), databaseLabels, nodes[int(i)%len(nodes)])
	}
	for i := range s.Messaging {
		e.createReadyPinnedPod(fmt.Sprintf("%s-messaging-server-ready-%d", platform.Name, i), messagingLabels, nodes[int(i)%len(nodes)])
	}
}

// createReadyPinnedPod runs the ready pod name of a database instance or messaging member, by labels, on node.
func (e *systemEnv) createReadyPinnedPod(name string, labels map[string]string, node string) {
	e.t.Helper()
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: platform.Namespace, Name: name, Labels: labels},
		Spec:       corev1.PodSpec{NodeName: node, Containers: []corev1.Container{{Name: "main", Image: "main"}}},
	}
	e.createReadyPod(pod)
	e.t.Cleanup(func() { _ = e.c.Delete(context.Background(), pod, client.GracePeriodSeconds(0)) })
}

// createDaemonSet creates the DaemonSet of the network agent, an appliance's DaemonSet in kube-system.
func (e *systemEnv) createDaemonSet() *appsv1.DaemonSet {
	e.t.Helper()
	if err := e.c.DeleteAllOf(e.t.Context(), &appsv1.DaemonSet{}, client.InNamespace(kubeSystem)); err != nil {
		e.t.Fatal(err)
	}
	labels := map[string]string{"app": "cilium"}
	ds := &appsv1.DaemonSet{
		ObjectMeta: metav1.ObjectMeta{Namespace: kubeSystem, Name: "cilium"},
		Spec: appsv1.DaemonSetSpec{
			Selector: &metav1.LabelSelector{MatchLabels: labels},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels},
				Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "agent", Image: "cilium"}}},
			},
		},
	}
	if err := e.c.Create(e.t.Context(), ds); err != nil {
		e.t.Fatal(err)
	}
	return ds
}

// createDaemonSetPod runs a ready pod of the DaemonSet ds on the node named node.
func (e *systemEnv) createDaemonSetPod(ds *appsv1.DaemonSet, node string) {
	e.createReadyPod(&corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: kubeSystem, Name: "ds-" + node,
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: "apps/v1", Kind: "DaemonSet", Name: ds.Name, UID: ds.UID, Controller: new(true),
			}},
		},
		Spec: corev1.PodSpec{NodeName: node, Containers: []corev1.Container{{Name: "agent", Image: "cilium"}}},
	})
}

// join adds the worker named name to the cluster, ready at its first boot on the old Talos.
func (c *fakeCluster) join(name string) {
	e := c.e
	e.t.Helper()
	c.set(func(c *fakeCluster) {
		c.nodes[name] = &fakeNode{e: e, name: name, log: c.log, kube: oldKubernetes, talos: oldTalos, extension: fromBundle}
	})
	e.addNode(name, false)
	e.createDaemonSetPod(e.daemonSet(), name)
	e.setSpec(func(a *v1alpha1.Appliance) {
		a.Spec.Cluster.Nodes = append(a.Spec.Cluster.Nodes, v1alpha1.ClusterNode{HostName: name + domain, Role: v1alpha1.NodeRoleWorker})
	})
	e.updateStatus(func(st *v1alpha1.ApplianceStatus) {
		st.Cluster.Nodes = append(st.Cluster.Nodes, v1alpha1.NodeStatus{HostName: name + domain, SecureBoot: secureboot.Disabled,
			Encryption: talos.EncryptionNodeKey})
	})
	e.t.Cleanup(func() { _ = e.c.Delete(context.Background(), &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name}}) })
}

func (e *systemEnv) daemonSet() *appsv1.DaemonSet {
	e.t.Helper()
	ds := &appsv1.DaemonSet{}
	if err := e.c.Get(e.t.Context(), client.ObjectKey{Namespace: kubeSystem, Name: "cilium"}, ds); err != nil {
		e.t.Fatal(err)
	}
	return ds
}

// leave takes the node named name out of the cluster's spec.
func (e *systemEnv) leave(name string) {
	e.setSpec(func(a *v1alpha1.Appliance) {
		a.Spec.Cluster.Nodes = slices.DeleteFunc(a.Spec.Cluster.Nodes, func(n v1alpha1.ClusterNode) bool { return n.HostName == name+domain })
	})
}

// addNode registers the node named name, ready at its first boot, with its control plane on a voting node.
func (e *systemEnv) addNode(name string, voting bool) {
	e.t.Helper()
	_ = e.c.Delete(e.t.Context(), &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name}})
	if err := e.c.Create(e.t.Context(), &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name}}); err != nil {
		e.t.Fatal(err)
	}
	e.setNodeNamed(name, func(n *corev1.Node) {
		n.Status.NodeInfo = corev1.NodeSystemInfo{BootID: bootID(0), KubeletVersion: oldKubernetes}
		n.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}
	})
	if voting {
		e.createControlPlane(name)
	}
}

// setSpec changes the Appliance's spec with a merge patch, which, without a resourceVersion, never conflicts with the
// status writes of the update and the fake reconciler.
func (e *systemEnv) setSpec(change func(a *v1alpha1.Appliance)) {
	e.t.Helper()
	a := e.appliance()
	patch := client.MergeFrom(a.DeepCopy())
	change(a)
	if err := e.c.Patch(e.t.Context(), a, patch); err != nil {
		e.t.Fatal(err)
	}
}

// setReady reports the node named name ready or not.
func (e *systemEnv) setReady(name string, ready bool) {
	status := corev1.ConditionTrue
	if !ready {
		status = corev1.ConditionFalse
	}
	e.setNodeNamed(name, func(n *corev1.Node) {
		n.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: status}}
	})
}

// nodeCalls are the Talos calls and drains that update one node.
var nodeCalls = append(append([]string{"drain"}, upgradeCalls...), "undrain")

// controlPlaneCalls are the calls that move a voting node to Kubernetes version, and workerCalls a worker.
func controlPlaneCalls(version string) []string { return kubernetesCalls(version) }

func workerCalls(version string) []string { return kubernetesCalls(version)[3:] }

// TestRollingOrder updates a cluster node by node, workers first, then the voting nodes, the leader's node last: each
// is drained, installed, rebooted, checked and undrained before the next; then Kubernetes moves node by node.
func TestRollingOrder(t *testing.T) {
	for _, tc := range []struct {
		name    string
		voting  []string
		workers []string
		order   []string
		// single is a database with a single instance, which stays on each node through its drain.
		single bool
	}{
		{"three voting nodes and a worker", []string{nodeB, nodeC}, []string{nodeWorker}, []string{nodeWorker, nodeB, nodeC, nodeName}, false},
		{"two voting nodes", []string{nodeB}, nil, []string{nodeB, nodeName}, true},
		{"one voting node and a worker", nil, []string{nodeWorker}, []string{nodeWorker, nodeName}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, c := newClusterEnv(t, tc.voting, tc.workers...)
			u := e.update()
			if u.Step != update.StepDone || u.Message != "" || !u.PointOfNoReturn || u.BootID != "" {
				t.Errorf("update %+v", u)
			}
			c.wantUpdatedInOrder(t, tc.order, tc.workers)
			wantNodesDone(t, u, tc.order)
			if stays := c.drainedStaying(); tc.single != slices.Equal(stays, tc.order) || !tc.single && len(stays) != 0 {
				t.Errorf("drained leaving the database instance %v, want every node %v", stays, tc.single)
			}
			c.wantNoStaleDeadline(t)
			e.wantHoldFree()
		})
	}
}

// wantUpdatedInOrder checks that the nodes were updated in order, each completely before the next, and then moved to
// the new Kubernetes as its version-skew policy requires: each control-plane component on every voting node, in their
// order, before the next component, then the kubelet on the voting nodes, then on the workers.
func (c *fakeCluster) wantUpdatedInOrder(t *testing.T, order, workers []string) {
	t.Helper()
	if got := c.order("drain"); !slices.Equal(got, order) {
		t.Errorf("nodes updated in the order %v, want %v", got, order)
	}
	voting := slices.DeleteFunc(slices.Clone(order), func(n string) bool { return slices.Contains(workers, n) })
	if got, want := c.sets(), kubernetesOrder(voting, workers); !slices.Equal(got, want) {
		t.Errorf("Kubernetes moved\n%q\nwant\n%q", got, want)
	}
	for _, name := range order {
		want := append(slices.Clone(nodeCalls), controlPlaneCalls(newKubernetes)...)
		if slices.Contains(workers, name) {
			want = append(slices.Clone(nodeCalls), workerCalls(newKubernetes)...)
		}
		if got := c.of(name); !slices.Equal(got, want) {
			t.Errorf("calls of %s\n%q\nwant\n%q", name, got, want)
		}
	}
}

// sets are the Kubernetes component changes, in order, each with its node's name.
func (c *fakeCluster) sets() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.DeleteFunc(slices.Clone(c.events), func(e string) bool {
		_, call, _ := strings.Cut(e, " ")
		return !strings.HasPrefix(call, "set ")
	})
}

// drainedStaying are the nodes drained leaving the single database instance on them.
func (c *fakeCluster) drainedStaying() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.stays)
}

// kubernetesOrder are the component changes that move the voting nodes, then the workers, to the new Kubernetes.
func kubernetesOrder(voting, workers []string) []string {
	calls := kubernetesCalls(newKubernetes)
	var out []string
	for _, call := range calls[:3] {
		for _, n := range voting {
			out = append(out, n+" "+call)
		}
	}
	for _, n := range append(slices.Clone(voting), workers...) {
		out = append(out, n+" "+calls[3])
	}
	return out
}

// wantNodesDone checks that the status shows the nodes done, in order.
func wantNodesDone(t *testing.T, u *v1alpha1.UpdateStatus, order []string) {
	t.Helper()
	if len(u.Nodes) != len(order) {
		t.Fatalf("nodes %+v", u.Nodes)
	}
	for i, n := range u.Nodes {
		if n.Name != order[i]+domain || !n.Done || n.Step != update.NodeStepUndrain {
			t.Errorf("node %d: %+v", i, n)
		}
	}
}

// crashedAtNode leaves the status as a manager stopped at step of the leader's node, updated last, leaves it: the
// worker and the other voting nodes are done.
func (e *systemEnv) crashedAtNode(c *fakeCluster, step string) {
	e.t.Helper()
	e.crashedAtSystem(update.StepTalos, 3)
	var nodes []v1alpha1.NodeUpdate
	for _, name := range []string{nodeWorker, nodeB, nodeC} {
		n := c.nodes[name]
		n.installed = true
		n.runs(newTalos, systemTo)
		n.reboot()
		nodes = append(nodes, v1alpha1.NodeUpdate{Name: name + domain, Step: update.NodeStepUndrain, Boot: bootID(0), Done: true})
	}
	deadline := metav1.NewTime(time.Now().Add(time.Minute))
	leader := v1alpha1.NodeUpdate{Name: nodeName + domain, Step: step}
	switch step {
	case update.NodeStepReboot:
		e.node.installed, leader.Boot, leader.Deadline = true, bootID(0), &deadline
	case update.NodeStepGate, update.NodeStepUndrain:
		e.node.installed, leader.Boot, leader.Deadline = true, bootID(0), &deadline
		e.node.runs(newTalos, systemTo)
		e.node.reboot()
	}
	e.updateStatus(func(st *v1alpha1.ApplianceStatus) {
		st.Update.Nodes, st.Update.Deadline = append(nodes, leader), nil
	})
}

// TestSystemUpdateResumesAtEveryNodeStep stops the leader at each step of its own node, updated last, as its reboot
// does: another voting node's manager leads and resumes the update from the recorded step, never running a step of
// the node twice.
func TestSystemUpdateResumesAtEveryNodeStep(t *testing.T) {
	steps := []string{update.NodeStepDrain, update.NodeStepInstall, update.NodeStepReboot, update.NodeStepGate, update.NodeStepUndrain}
	for i, step := range steps {
		t.Run(step, func(t *testing.T) {
			e, c := newClusterEnv(t, []string{nodeB, nodeC}, nodeWorker)
			e.crashedAtNode(c, step)
			e.self = nodeB
			u := e.takeOver()
			if u.Step != update.StepDone || u.Message != "" || !u.PointOfNoReturn {
				t.Fatalf("update %+v", u)
			}
			c.wantStepsOnce(t, nodeName, i)
			for _, name := range []string{nodeWorker, nodeB, nodeC} {
				if got := c.of(name); slices.ContainsFunc(got, func(c string) bool { return !strings.HasPrefix(c, "set ") }) {
					t.Errorf("calls of %s %q, want only Kubernetes", name, got)
				}
			}
			if last := u.Nodes[len(u.Nodes)-1]; !last.Done {
				t.Errorf("the leader's node %+v", last)
			}
		})
	}
}

// wantStepsOnce checks that each step of the node named node from the i-th on ran once and none before it.
func (c *fakeCluster) wantStepsOnce(t *testing.T, node string, i int) {
	t.Helper()
	calls := c.of(node)
	count := func(call string) int {
		return len(slices.DeleteFunc(slices.Clone(calls), func(c string) bool { return !strings.HasPrefix(c, call) }))
	}
	once := func(last int) int {
		if i <= last {
			return 1
		}
		return 0
	}
	if count("drain") != once(0) || count("upgrade") != once(1) || count("reboot") != once(2) || count("undrain") != 1 ||
		count("rollback") != 0 {
		t.Errorf("calls of %s %q", node, calls)
	}
}

// TestFailedGateRollsBackUpdatedNodes fails the health gate of the third node: it and the nodes updated before it are
// rolled back to the old Talos in reverse order, each waited for, then the update is handed back to the previous
// manager. The leader's node is never touched.
func TestFailedGateRollsBackUpdatedNodes(t *testing.T) {
	e, c := newClusterEnv(t, []string{nodeB, nodeC}, nodeWorker)
	e.nodeHealth = 2 * time.Second
	c.set(func(c *fakeCluster) { c.consoleDown[nodeC] = true })
	c.unhealthyAfterRollback(t, nodeC, nodeB)
	u := e.update()
	if u.Step != update.StepRolledBack || u.Message != update.HealthCheckFailed || u.PointOfNoReturn {
		t.Errorf("update %+v", u)
	}
	if got := c.order("rollback"); !slices.Equal(got, []string{nodeC, nodeB, nodeWorker}) {
		t.Errorf("rolled back %v, want the failed node, then the updated ones in reverse order", got)
	}
	if got := c.of(nodeC); !slices.Equal(got, append(slices.Clone(nodeCalls[:len(nodeCalls)-1]), "drain", "rollback", "undrain")) {
		t.Errorf("calls of the failed node %q", got)
	}
	for _, name := range []string{nodeB, nodeWorker} {
		if got := c.of(name); !slices.Equal(got[len(got)-3:], []string{"drain", "rollback", "undrain"}) {
			t.Errorf("calls of %s %q, want it drained before its rollback and back in service after", name, got)
		}
	}
	c.wantNoStaleDeadline(t)
	if got := c.of(nodeName); len(got) != 0 {
		t.Errorf("calls of the leader's node %q", got)
	}
	c.wantRolledBack(t, u, nodeWorker, nodeB, nodeC)
	if u.Nodes[3].Step != "" {
		t.Errorf("the leader's node %+v", u.Nodes[3])
	}
	e.wantHoldFree()
}

// wantRolledBack checks that the nodes named, the first in the status, run the old Talos again and show it.
func (c *fakeCluster) wantRolledBack(t *testing.T, u *v1alpha1.UpdateStatus, names ...string) {
	t.Helper()
	for i, name := range names {
		if v, _, _ := c.nodes[name].Versions(t.Context()); v != oldTalos {
			t.Errorf("%s runs Talos %s", name, v)
		}
		if n := u.Nodes[i]; n.Step != update.NodeStepRolledBack || n.Done {
			t.Errorf("node %d: %+v", i, n)
		}
	}
}

// TestRollingRefusedWhenNodeDown refuses to start, and to move on to the next node, while a node is not ready or a
// voting node's etcd member is unhealthy; once it is back, the update goes on.
func TestRollingRefusedWhenNodeDown(t *testing.T) {
	for name, down := range map[string]func(e *systemEnv, c *fakeCluster){
		"node not ready":   func(e *systemEnv, _ *fakeCluster) { e.setReady(nodeC, false) },
		"worker down":      func(e *systemEnv, _ *fakeCluster) { e.setReady(nodeWorker, false) },
		"member unhealthy": func(_ *systemEnv, c *fakeCluster) { c.set(func(c *fakeCluster) { c.unhealthy[nodeC] = true }) },
	} {
		t.Run("start/"+name, func(t *testing.T) {
			e, c := newClusterEnv(t, []string{nodeB, nodeC}, nodeWorker)
			down(e, c)
			err := e.oldManager().StartSystem(t.Context(), systemTo, "admin")
			if update.Reason(err) != update.ClusterNotReady {
				t.Errorf("start %v, want %s", err, update.ClusterNotReady)
			}
			if u := e.appliance().Status.Update; u != nil {
				t.Errorf("update %+v recorded", u)
			}
			e.wantHoldFree()
		})
	}
	t.Run("next node", func(t *testing.T) {
		e, c := newClusterEnv(t, []string{nodeB, nodeC}, nodeWorker)
		e.atNodes(v1alpha1.NodeUpdate{Name: nodeWorker + domain, Step: update.NodeStepUndrain, Done: true}, nodeB, nodeC, nodeName)
		c.nodes[nodeWorker].runs(newTalos, systemTo)
		e.setReady(nodeC, false)
		e.wantWaitingBefore(c, nodeB)
		e.setReady(nodeC, true)
		if u := e.takeOver(); u.Step != update.StepDone || u.Message != "" {
			t.Errorf("update %+v", u)
		}
	})
}

// TestVotingNodeInMaintenanceKeepsTheMajority counts a voting node in maintenance, ready with a healthy etcd member,
// toward the majority: it blocks neither the other nodes' update nor their rollback, and stays in maintenance.
func TestVotingNodeInMaintenanceKeepsTheMajority(t *testing.T) {
	for _, failed := range []bool{false, true} {
		t.Run(fmt.Sprintf("failed %v", failed), func(t *testing.T) {
			e, c := newClusterEnv(t, []string{nodeB, nodeC}, nodeWorker)
			e.nodeHealth = time.Second
			e.setSpec(func(a *v1alpha1.Appliance) { a.Spec.NodeNamed(nodeC + domain).Maintenance = true })
			c.set(func(c *fakeCluster) { c.consoleDown[nodeName] = failed })
			u := e.update()
			if done := u.Step == update.StepDone; done == failed || u.Message != "" && u.Message != update.HealthCheckFailed {
				t.Errorf("failed %v: update %+v", failed, u)
			}
			if got := c.order("drain"); !slices.Equal(got, []string{nodeWorker, nodeB, nodeC, nodeName}) {
				t.Errorf("failed %v: drained %v, want every node", failed, got)
			}
			if got := c.of(nodeC); slices.Contains(got, "undrain") {
				t.Errorf("failed %v: calls of the node in maintenance %q", failed, got)
			}
		})
	}
}

// databaseLabels are the labels of a database instance.
var databaseLabels = map[string]string{"cnpg.io/cluster": platform.DatabaseCluster, "cnpg.io/podRole": "instance"}

// TestVotingNodeInMaintenanceHoldsItsPinnedPods waits for a database instance pending for a voting node in
// maintenance: the update is refused, and on the way it does not drain another voting node.
func TestVotingNodeInMaintenanceHoldsItsPinnedPods(t *testing.T) {
	inMaintenance := func(e *systemEnv) {
		e.setSpec(func(a *v1alpha1.Appliance) { a.Spec.NodeNamed(nodeC + domain).Maintenance = true })
		e.pendingPinned(nodeC, platform.DatabaseCluster+"-2", databaseLabels)
	}
	t.Run("start", func(t *testing.T) {
		e, c := newClusterEnv(t, []string{nodeB, nodeC}, nodeWorker)
		inMaintenance(e)
		if err := e.oldManager().StartSystem(t.Context(), systemTo, "admin"); update.Reason(err) != update.ClusterNotReady {
			t.Errorf("start %v, want %s", err, update.ClusterNotReady)
		}
		if got := c.order("drain"); len(got) != 0 {
			t.Errorf("drained %v", got)
		}
	})
	t.Run("next node", func(t *testing.T) {
		e, c := newClusterEnv(t, []string{nodeB, nodeC}, nodeWorker)
		e.atNodes(v1alpha1.NodeUpdate{Name: nodeWorker + domain, Step: update.NodeStepUndrain, Done: true}, nodeB, nodeC, nodeName)
		c.nodes[nodeWorker].runs(newTalos, systemTo)
		inMaintenance(e)
		e.wantWaitingBefore(c, nodeB)
	})
}

// TestNodeHealthTimeoutDefault waits ten minutes for a node by default.
func TestNodeHealthTimeoutDefault(t *testing.T) {
	e, c := newClusterEnv(t, []string{nodeB, nodeC}, nodeWorker)
	e.nodeHealth = 0
	e.atNodes(v1alpha1.NodeUpdate{}, nodeB, nodeC, nodeName)
	e.setReady(nodeC, false)
	e.wantWaitingBefore(c, nodeB)
	deadline := e.appliance().Status.Update.Nodes[0].Deadline
	if want := time.Now().Add(10 * time.Minute); deadline == nil || deadline.Sub(want).Abs() > 10*time.Second {
		t.Errorf("deadline %v, want about %v", deadline, want)
	}
}

// TestRollingWaitsForThePinnedPods drains the next node only once every database instance and messaging member is
// ready again after the previous node's undrain, the messaging member on the worker here.
func TestRollingWaitsForThePinnedPods(t *testing.T) {
	e, c := newClusterEnv(t, []string{nodeB, nodeC}, nodeWorker)
	e.atNodes(v1alpha1.NodeUpdate{Name: nodeWorker + domain, Step: update.NodeStepUndrain, Done: true}, nodeB, nodeC, nodeName)
	c.nodes[nodeWorker].runs(newTalos, systemTo)
	member := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: platform.Namespace, Name: platform.Name + "-messaging-server-1",
			Labels: map[string]string{"app.kubernetes.io/name": platform.Name + "-messaging"},
		},
		Spec: corev1.PodSpec{NodeName: nodeWorker, Containers: []corev1.Container{{Name: "rabbitmq", Image: "rabbitmq"}}},
	}
	if err := e.c.Create(t.Context(), member); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = e.c.Delete(context.Background(), member, client.GracePeriodSeconds(0)) })
	e.wantWaitingBefore(c, nodeB)
	member.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
	if err := e.c.Status().Update(t.Context(), member); err != nil {
		t.Fatal(err)
	}
	if u := e.takeOver(); u.Step != update.StepDone || u.Message != "" {
		t.Errorf("update %+v", u)
	}
}

// TestRollingWaitsForAMissingPinnedPod drains the next node only once every database instance and messaging member the
// platform is sized for exists, ready: one that is missing, as when its pod is not yet recreated, holds the update.
func TestRollingWaitsForAMissingPinnedPod(t *testing.T) {
	for _, name := range []string{"ready-" + platform.DatabaseCluster + "-1", platform.Name + "-messaging-server-ready-1"} {
		t.Run(name, func(t *testing.T) {
			e, c := newClusterEnv(t, []string{nodeB, nodeC}, nodeWorker)
			e.atNodes(v1alpha1.NodeUpdate{Name: nodeWorker + domain, Step: update.NodeStepUndrain, Done: true}, nodeB, nodeC, nodeName)
			c.nodes[nodeWorker].runs(newTalos, systemTo)
			pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: platform.Namespace, Name: name}}
			if err := e.c.Get(t.Context(), client.ObjectKeyFromObject(pod), pod); err != nil {
				t.Fatal(err)
			}
			if err := e.c.Delete(t.Context(), pod, client.GracePeriodSeconds(0)); err != nil {
				t.Fatal(err)
			}
			e.wantWaitingBefore(c, nodeB)
			e.createReadyPod(&corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Namespace: platform.Namespace, Name: pod.Name, Labels: pod.Labels},
				Spec:       corev1.PodSpec{NodeName: nodeC, Containers: []corev1.Container{{Name: "main", Image: "main"}}},
			})
			if u := e.takeOver(); u.Step != update.StepDone || u.Message != "" {
				t.Errorf("update %+v", u)
			}
		})
	}
}

// TestRollbackPowerCyclesAFrozenNode power-cycles a node that keeps its boot after its rollback, as when the
// rollback's kexec froze, and goes on once it booted the old Talos.
func TestRollbackPowerCyclesAFrozenNode(t *testing.T) {
	e, c := newClusterEnv(t, []string{nodeB, nodeC}, nodeWorker)
	e.nodeHealth, e.rebootRetry = time.Second, 50*time.Millisecond
	c.set(func(c *fakeCluster) {
		c.consoleDown[nodeB] = true
		c.nodes[nodeWorker].rollbackKeepsBoot = true
	})
	u := e.update()
	if u.Message != update.HealthCheckFailed {
		t.Errorf("update %+v", u)
	}
	if got := c.of(nodeWorker); !slices.Equal(got[len(got)-4:], []string{"drain", "rollback", "reboot", "undrain"}) {
		t.Errorf("calls of the frozen node %q, want a power cycle after its rollback", got)
	}
	c.wantRolledBack(t, u, nodeWorker, nodeB)
}

// TestLeaderChangeWhileItsNodeDrains takes the lead from the manager as the drain of its own node cordons it: the old
// leader stops at once, and the next leader resumes the update from the drain, whose node's database instance and
// messaging member stay pending under its cordon.
func TestLeaderChangeWhileItsNodeDrains(t *testing.T) {
	e, c := newClusterEnv(t, []string{nodeB, nodeC}, nodeWorker)
	e.crashedAtNode(c, update.NodeStepDrain)
	leading, lost := context.WithCancel(t.Context())
	c.set(func(c *fakeCluster) {
		c.onEvent = func(event string) {
			if event == nodeName+" drain" {
				e.pendingPinned(nodeName, platform.DatabaseCluster+"-1", map[string]string{
					"cnpg.io/cluster": platform.DatabaseCluster, "cnpg.io/podRole": "instance",
				})
				e.pendingPinned(nodeName, platform.Name+"-messaging-server-0", messagingLabels)
				lost()
				// The lead is gone before the drain returns, as the lease yields at the cordon.
				time.Sleep(50 * time.Millisecond)
			}
		}
	})
	leader := e.newManager()
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = leader.KeepResuming(leading)
	}()
	<-done
	e.waitStopped(leader)
	if got := c.of(nodeName); !slices.Equal(got, []string{"drain"}) {
		t.Fatalf("calls of the leader's node %q, want the old leader stopped after the drain", got)
	}
	c.set(func(c *fakeCluster) { c.onEvent = nil })
	e.self = nodeB
	if u := e.takeOver(); u.Step != update.StepDone || u.Message != "" {
		t.Fatalf("update %+v", u)
	}
	calls := c.of(nodeName)
	if count := func(call string) int {
		return len(slices.DeleteFunc(slices.Clone(calls), func(c string) bool { return !strings.HasPrefix(c, call) }))
	}; count("upgrade") != 1 || count("reboot") != 1 || count("undrain") != 1 {
		t.Errorf("calls of the leader's node %q", calls)
	}
}

// messagingLabels are the labels of a messaging member.
var messagingLabels = map[string]string{"app.kubernetes.io/name": platform.Name + "-messaging"}

// pendingPinned creates the pinned pod name with labels, pending on the cordoned node named node: unscheduled, its
// volume claim bound to that node.
func (e *systemEnv) pendingPinned(node, name string, labels map[string]string) {
	claim := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: platform.Namespace, Name: "data-" + name,
			Annotations: map[string]string{"volume.kubernetes.io/selected-node": node},
		},
		Spec: corev1.PersistentVolumeClaimSpec{
			AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			Resources:   corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Gi")}},
		},
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: platform.Namespace, Name: name, Labels: labels},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: "main", Image: "main"}},
			Volumes: []corev1.Volume{{Name: "data", VolumeSource: corev1.VolumeSource{
				PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: claim.Name},
			}}},
		},
	}
	for _, obj := range []client.Object{claim, pod} {
		if err := e.c.Create(context.Background(), obj); err != nil {
			e.t.Error(err)
		}
		e.t.Cleanup(func() {
			// No controller removes the claim's protection finalizer here.
			patch := client.MergeFrom(obj.DeepCopyObject().(client.Object))
			obj.SetFinalizers(nil)
			_ = e.c.Patch(context.Background(), obj, patch)
			_ = e.c.Delete(context.Background(), obj, client.GracePeriodSeconds(0))
		})
	}
}

// TestDrainForRollbackFailures fails the update when a drain before a rollback fails for a reason, and leaves one that
// may pass to be resumed.
func TestDrainForRollbackFailures(t *testing.T) {
	e, c := newClusterEnv(t, []string{nodeB, nodeC}, nodeWorker)
	jobs := e.newManager()
	for _, tc := range []struct {
		err  error
		want func(err error) bool
	}{
		{&cluster.Error{Reason: cluster.ReasonDrainTimedOut}, func(err error) bool { return update.Reason(err) == update.RollbackDrainFailed }},
		{errors.New("connection refused"), update.Interrupted},
		{nil, func(err error) bool { return err == nil }},
	} {
		c.set(func(c *fakeCluster) { c.drainErr = map[string]error{nodeB: tc.err} })
		if err := jobs.DrainForRollback(t.Context(), nodeB+domain); !tc.want(err) {
			t.Errorf("drain with %v: %v", tc.err, err)
		}
	}
}

// atNodes leaves the status at the talos step of a cluster with the nodes recorded, done the first unless it has no
// name, then those named next, none started.
func (e *systemEnv) atNodes(done v1alpha1.NodeUpdate, next ...string) {
	e.t.Helper()
	e.crashedAtSystem(update.StepTalos, 3)
	var nodes []v1alpha1.NodeUpdate
	if done.Name != "" {
		nodes = append(nodes, done)
	}
	for _, name := range next {
		nodes = append(nodes, v1alpha1.NodeUpdate{Name: name + domain})
	}
	e.updateStatus(func(st *v1alpha1.ApplianceStatus) { st.Update.Nodes, st.Update.Deadline = nodes, nil })
}

// wantWaitingBefore resumes the update in the new manager and checks that it stops before the drain of the node named
// node, leaving the update unfinished.
func (e *systemEnv) wantWaitingBefore(c *fakeCluster, node string) {
	e.t.Helper()
	jobs := e.newManager()
	if err := jobs.Resume(e.t.Context()); err != nil {
		e.t.Fatal(err)
	}
	e.waitStopped(jobs)
	u := e.appliance().Status.Update
	i := slices.IndexFunc(u.Nodes, func(n v1alpha1.NodeUpdate) bool { return n.Name == node+domain })
	if u.Message != "" || i < 0 || u.Nodes[i].Step != update.NodeStepDrain || len(c.of(node)) != 0 {
		e.t.Fatalf("update %+v, calls %q: want it waiting before the drain of %s", u, c.of(node), node)
	}
}

// TestOneNodeUnchanged runs the system update of a single node as before the cluster: no node is drained and no node
// is reached through the cluster.
func TestOneNodeUnchanged(t *testing.T) {
	e := newSystemEnv(t)
	c := &fakeCluster{e: e, nodes: map[string]*fakeNode{}}
	e.cluster, e.drains, e.nodeConsole = c, c, c.console
	u := e.update()
	if u.Step != update.StepDone || u.Message != "" || !u.PointOfNoReturn || len(u.Nodes) != 0 || u.BootID != bootID(0) {
		t.Errorf("update %+v", u)
	}
	e.wantCalls(append(slices.Clone(upgradeCalls), kubernetesCalls(newKubernetes)...)...)
	if c.used {
		t.Error("the update of a single node reached the cluster")
	}
	e.wantHoldFree()
}

// TestRollingWaitsForTheManagers starts the nodes only once every voting node runs the new manager; a manager that
// does not roll out by the hand-over deadline hands the update back.
func TestRollingWaitsForTheManagers(t *testing.T) {
	e, c := newClusterEnv(t, []string{nodeB, nodeC}, nodeWorker)
	e.crashedAtSystem(update.StepTalos, 3)
	e.setManagersRolledOut(false)
	e.updateStatus(func(st *v1alpha1.ApplianceStatus) {
		deadline := metav1.NewTime(time.Now().Add(300 * time.Millisecond))
		st.Update.Deadline = &deadline
	})
	jobs := e.newManager()
	if err := jobs.Resume(t.Context()); err != nil {
		t.Fatal(err)
	}
	e.handedBack(jobs, update.ManagerDidNotStart)
	if len(c.events) != 0 {
		t.Errorf("calls %q before the managers rolled out", c.events)
	}
}

// setManagersRolledOut reports the manager's DaemonSet rolled out on every node, or one node still on the old one.
func (e *systemEnv) setManagersRolledOut(done bool) {
	e.t.Helper()
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		d := e.managerDaemonSet()
		d.Status.DesiredNumberScheduled, d.Status.UpdatedNumberScheduled, d.Status.NumberAvailable = 3, 3, 3
		if !done {
			d.Status.UpdatedNumberScheduled = 2
		}
		return e.c.Status().Update(e.t.Context(), d)
	})
	if err != nil {
		e.t.Fatal(err)
	}
}

func (e *systemEnv) managerDaemonSet() *appsv1.DaemonSet {
	e.t.Helper()
	d := &appsv1.DaemonSet{}
	if err := e.c.Get(e.t.Context(), client.ObjectKey{Namespace: kube.SystemNamespace, Name: managerName}, d); err != nil {
		e.t.Fatal(err)
	}
	return d
}

// TestNodeFailuresUndoTheUpdate fails the update of the second node: it is returned to service, the worker updated
// before it is rolled back and the update handed back, as the Talos the node runs decides. A rollback that does not
// take fails the update.
func TestNodeFailuresUndoTheUpdate(t *testing.T) {
	for _, tc := range []struct {
		name   string
		fail   func(c *fakeCluster)
		reason string
		// rolledBack are the nodes rolled back.
		rolledBack []string
	}{
		{"drain on the first node", func(c *fakeCluster) {
			c.drainErr = map[string]error{nodeWorker: &cluster.Error{Reason: cluster.ReasonDrainTimedOut}}
		}, update.NodeDrainFailed, nil},
		{"upgrade refused", func(c *fakeCluster) { c.nodes[nodeB].upgradeErr = errors.New("refused") }, update.TalosUpgradeRefused,
			[]string{nodeWorker}},
		{"old Talos booted", func(c *fakeCluster) { c.nodes[nodeB].oldTalosBoots = true }, update.TalosNotRebooted, []string{nodeWorker}},
		{"no reboot", func(c *fakeCluster) { c.nodes[nodeB].stuck = true }, update.TalosInstalledNotRebooted, []string{nodeWorker}},
		{"rollback without a reboot", func(c *fakeCluster) {
			c.consoleDown[nodeB] = true
			c.nodes[nodeWorker].rollbackCutOff, c.nodes[nodeWorker].rollbackErr = true, status.Error(codes.Unavailable, "cut off")
			c.nodes[nodeWorker].rollbackKeepsBoot = true
		}, update.HealthCheckFailed, []string{nodeB, nodeWorker}},
		{"rollback that does not take", func(c *fakeCluster) {
			c.consoleDown[nodeB] = true
			c.nodes[nodeWorker].rollbackBootsNew = true
		}, update.TalosRollbackFailed, []string{nodeB, nodeWorker}},
		{"rollback refused", func(c *fakeCluster) {
			c.consoleDown[nodeB] = true
			c.nodes[nodeB].rollbackErr = errors.New("no fallback")
		}, update.TalosRollbackFailed, []string{nodeB}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, c := newClusterEnv(t, []string{nodeB, nodeC}, nodeWorker)
			e.nodeHealth = 500 * time.Millisecond
			c.set(tc.fail)
			u := e.failedUpdate(tc.reason)
			if u.Message != tc.reason || u.PointOfNoReturn {
				t.Errorf("update %+v, want failed with %s", u, tc.reason)
			}
			if got := c.order("rollback"); !slices.Equal(got, tc.rolledBack) {
				t.Errorf("rolled back %v, want %v", got, tc.rolledBack)
			}
			if got := c.of(nodeC); len(got) != 0 {
				t.Errorf("calls of a node after the failed one %q", got)
			}
			c.wantBackInService(t, tc.reason)
			e.wantHoldFree()
		})
	}
}

// TestRollbackThatDoesNotTakeIsIssuedTwice rolls a node back once more before it fails the update as a rollback that
// did not take, no more.
func TestRollbackThatDoesNotTakeIsIssuedTwice(t *testing.T) {
	e, c := newClusterEnv(t, []string{nodeB, nodeC}, nodeWorker)
	e.nodeHealth = 500 * time.Millisecond
	c.set(func(c *fakeCluster) {
		c.consoleDown[nodeB] = true
		c.nodes[nodeWorker].rollbackBootsNew = true
	})
	if u := e.updateInTheNewManager(); u.Message != update.TalosRollbackFailed {
		t.Errorf("update %+v, want failed with %s", u, update.TalosRollbackFailed)
	}
	if got := c.nodes[nodeWorker].count("rollback"); got != 2 {
		t.Errorf("%d rollbacks of the node, want 2", got)
	}
}

// failedUpdate runs the system update that fails with reason to its end: a rollback that does not take ends in the new
// manager, every other failure in the previous one.
func (e *systemEnv) failedUpdate(reason string) *v1alpha1.UpdateStatus {
	if reason == update.TalosRollbackFailed {
		return e.updateInTheNewManager()
	}
	return e.update()
}

// wantBackInService checks that the node that failed for reason, the worker's drain or else the second node, ended
// back in service; after a rollback that did not take it may not.
func (c *fakeCluster) wantBackInService(t *testing.T, reason string) {
	t.Helper()
	failed := nodeB
	if reason == update.NodeDrainFailed {
		failed = nodeWorker
	}
	if got := c.of(failed); reason != update.TalosRollbackFailed && !strings.HasSuffix(strings.Join(got, ","), "undrain") {
		t.Errorf("calls of the failed node %q, want it back in service", got)
	}
}

// updateInTheNewManager runs the system update to its end in the new manager, which keeps it, as after a Talos
// rollback that did not take.
func (e *systemEnv) updateInTheNewManager() *v1alpha1.UpdateStatus {
	e.t.Helper()
	old := e.oldManager()
	if err := old.StartSystem(e.t.Context(), systemTo, "admin"); err != nil {
		e.t.Fatal(err)
	}
	e.waitHandedOver()
	jobs := e.newManager()
	if err := jobs.Resume(e.t.Context()); err != nil {
		e.t.Fatal(err)
	}
	u := e.waitEnded(jobs)
	e.waitStopped(old)
	if got := e.managerImage(); got != managerRef {
		e.t.Errorf("manager image %s, want the new one kept", got)
	}
	return u
}

// stubCluster is a Talos API of the cluster whose nodes have no connection.
type stubCluster struct{ talos.Cluster }

func (stubCluster) Node(string) talos.Node { return nil }

func TestTalosCluster(t *testing.T) {
	if node := update.TalosCluster(stubCluster{}).Node(nodeB); node != nil {
		t.Errorf("node %v, want the cluster's", node)
	}
}

// unhealthyAfterRollback keeps the etcd member of the node named failed unhealthy for a while after its rollback, and
// checks that the node named next is not rolled back before it is healthy again.
func (c *fakeCluster) unhealthyAfterRollback(t *testing.T, failed, next string) {
	healthyAgain := make(chan struct{})
	c.set(func(c *fakeCluster) {
		c.onEvent = func(event string) {
			switch event {
			case failed + " rollback":
				c.set(func(c *fakeCluster) { c.unhealthy[failed] = true })
				go func() {
					time.Sleep(300 * time.Millisecond)
					c.set(func(c *fakeCluster) { c.unhealthy[failed] = false })
					close(healthyAgain)
				}()
			case next + " rollback":
				select {
				case <-healthyAgain:
				default:
					t.Errorf("%s was rolled back while the etcd member of %s was unhealthy", next, failed)
				}
			}
		}
	})
}

// TestRollbackKeepsTheMajority stops the rollback before a voting node whose reboot would leave the etcd members
// below their majority, as the failed node's member never got healthy again: the update fails without that reboot.
func TestRollbackKeepsTheMajority(t *testing.T) {
	e, c := newClusterEnv(t, []string{nodeB, nodeC}, nodeWorker)
	e.nodeHealth = time.Second
	c.set(func(c *fakeCluster) {
		c.consoleDown[nodeC] = true
		c.onEvent = func(event string) {
			if event == nodeC+" rollback" {
				c.set(func(c *fakeCluster) { c.unhealthy[nodeC] = true })
			}
		}
	})
	u := e.updateInTheNewManager()
	if u.Message != update.RollbackMajorityAtRisk || u.Step != update.StepRolledBack {
		t.Errorf("update %+v, want failed with %s", u, update.RollbackMajorityAtRisk)
	}
	if got := c.order("rollback"); !slices.Equal(got, []string{nodeC}) {
		t.Errorf("rolled back %v, want only the failed node", got)
	}
	if got := c.of(nodeB); slices.Contains(got[len(nodeCalls):], "drain") {
		t.Errorf("calls of node-b %q, want it left in service", got)
	}
	e.wantHoldFree()
}

// TestRollingStopsWaitingForADownNode waits for a node that is down before the next drain only until the node's
// deadline, then fails the update for a reason it may run again with, rolling nothing back. Run again once the node
// is back, it goes on from the node it stopped at.
func TestRollingStopsWaitingForADownNode(t *testing.T) {
	e, c := newClusterEnv(t, []string{nodeB, nodeC}, nodeWorker)
	e.nodeHealth = 300 * time.Millisecond
	e.atNodes(v1alpha1.NodeUpdate{Name: nodeWorker + domain, Step: update.NodeStepUndrain, Done: true}, nodeB, nodeC, nodeName)
	c.nodes[nodeWorker].runs(newTalos, systemTo)
	e.setReady(nodeC, false)
	jobs := e.newManager()
	start := func() {
		if err := jobs.StartSystem(t.Context(), systemTo, "admin"); err != nil {
			t.Fatal(err)
		}
	}
	for jobs.Resume(t.Context()) == nil && e.appliance().Status.Update.Message == "" {
		time.Sleep(10 * time.Millisecond)
	}
	u := e.waitEnded(jobs)
	if u.Message != update.ClusterNotReady || !update.Retryable(u, systemTo) || len(c.events) != 0 {
		t.Fatalf("update %+v, calls %q: want it failed before the drain, nothing rolled back", u, c.events)
	}
	if !u.HoldsAddons() {
		t.Error("the failed update with the worker on the new Talos released the add-on pass")
	}
	e.setReady(nodeC, true)
	start()
	if u := e.waitEnded(jobs); u.Step != update.StepDone || u.Message != "" {
		t.Errorf("update %+v", u)
	}
	if got := c.order("drain"); !slices.Equal(got, []string{nodeB, nodeC, nodeName}) {
		t.Errorf("updated %v, want the nodes left", got)
	}
}

// TestRollingStopsWaitingForTheNextNodeDown waits for the next node to update while it is itself down, and fails the
// update for a reason it may run again with at the deadline, without draining that node or rolling anything back.
func TestRollingStopsWaitingForTheNextNodeDown(t *testing.T) {
	e, c := newClusterEnv(t, []string{nodeB, nodeC}, nodeWorker)
	e.nodeHealth = 300 * time.Millisecond
	e.atNodes(v1alpha1.NodeUpdate{Name: nodeWorker + domain, Step: update.NodeStepUndrain, Done: true}, nodeB, nodeC, nodeName)
	c.nodes[nodeWorker].runs(newTalos, systemTo)
	e.setReady(nodeB, false)
	jobs := e.newManager()
	for limit := time.Now().Add(5 * time.Second); time.Now().Before(limit) && e.appliance().Status.Update.Message == ""; {
		if err := jobs.Resume(t.Context()); err != nil {
			t.Fatal(err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	u := e.waitEnded(jobs)
	if u.Message != update.ClusterNotReady || !update.Retryable(u, systemTo) || len(c.events) != 0 {
		t.Errorf("update %+v, calls %q: want it failed before the drain of the down node, nothing rolled back", u, c.events)
	}
}

// TestMaintenanceKeptAcrossTheUpdate leaves a node the administrator put in maintenance before the update in
// maintenance after its update, and after its rollback.
func TestMaintenanceKeptAcrossTheUpdate(t *testing.T) {
	for _, failed := range []bool{false, true} {
		t.Run(fmt.Sprintf("failed %v", failed), func(t *testing.T) {
			e, c := newClusterEnv(t, []string{nodeB, nodeC}, nodeWorker)
			e.nodeHealth = 500 * time.Millisecond
			e.setSpec(func(a *v1alpha1.Appliance) { a.Spec.NodeNamed(nodeWorker + domain).Maintenance = true })
			c.set(func(c *fakeCluster) { c.consoleDown[nodeB] = failed })
			u := e.update()
			if done := u.Step == update.StepDone; done == failed || !u.Nodes[0].Maintenance {
				t.Errorf("update %+v", u)
			}
			if got := c.of(nodeWorker); slices.Contains(got, "undrain") || !slices.Contains(got, "drain") {
				t.Errorf("failed %v: calls of the node in maintenance %q, want it never undrained", failed, got)
			}
		})
	}
}

// resumedUntil resumes the update in jobs every few milliseconds, as KeepResuming does, until done.
func (e *systemEnv) resumedUntil(jobs *update.Jobs, done func() bool) {
	e.t.Helper()
	for limit := time.Now().Add(20 * time.Second); !done(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(limit) {
			e.t.Fatalf("the update did not get there: %+v", e.appliance().Status.Update)
		}
		if err := jobs.Resume(e.t.Context()); err != nil {
			e.t.Fatal(err)
		}
	}
}

// handingBack runs the system update until the new manager, resumed as KeepResuming does, hands it back.
func (e *systemEnv) handingBack() *update.Jobs {
	e.t.Helper()
	if err := e.oldManager().StartSystem(e.t.Context(), systemTo, "admin"); err != nil {
		e.t.Fatal(err)
	}
	e.waitHandedOver()
	jobs := e.newManager()
	e.resumedUntil(jobs, func() bool {
		u := e.appliance().Status.Update
		return u.Message != "" || u.HandBack != "" && !jobs.Running() && e.managerImage() == previousManager
	})
	return jobs
}

// TestNodeStepsEndAtTheDeadline waits for a node whose install or reboot cannot go on, its Talos API unreachable or
// the etcd majority at risk without it, only until its deadline; then the update is undone as at a failed gate.
func TestNodeStepsEndAtTheDeadline(t *testing.T) {
	for _, tc := range []struct {
		name   string
		fail   func(c *fakeCluster)
		reason string
	}{
		{"install unreachable", func(c *fakeCluster) { c.nodes[nodeB].pullErr = status.Error(codes.Unavailable, "unreachable") },
			update.TalosNotRebooted},
		{"majority at risk before the reboot", func(c *fakeCluster) {
			c.onEvent = func(event string) {
				if strings.HasPrefix(event, nodeB+" upgrade") {
					c.set(func(c *fakeCluster) { c.unhealthy[nodeC] = true })
				}
			}
		}, update.TalosInstalledNotRebooted},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, c := newClusterEnv(t, []string{nodeB, nodeC}, nodeWorker)
			e.nodeHealth = 500 * time.Millisecond
			c.set(tc.fail)
			e.handedBack(e.handingBack(), tc.reason)
			if got := c.order("rollback"); !slices.Equal(got, []string{nodeWorker}) {
				t.Errorf("rolled back %v, want the worker", got)
			}
			if got := c.of(nodeB); slices.Contains(got, "reboot") || !strings.HasSuffix(strings.Join(got, ","), "undrain") {
				t.Errorf("calls of node-b %q, want it back in service, never rebooted", got)
			}
		})
	}
}

// TestBundleGoneAtTheInstallUndoesTheUpdate undoes the update whose bundle this manager no longer has at a node's
// install, at the node's deadline, as it does a node that cannot be installed.
func TestBundleGoneAtTheInstallUndoesTheUpdate(t *testing.T) {
	e, c := newClusterEnv(t, []string{nodeB, nodeC}, nodeWorker)
	e.nodeHealth = 500 * time.Millisecond
	dir := filepath.Join(e.dir, release.BundleSystem, systemTo+"-"+testArch)
	c.set(func(c *fakeCluster) {
		c.onEvent = func(event string) {
			if event == nodeB+" drain" {
				if err := os.Rename(dir, dir+".gone"); err != nil {
					t.Error(err)
				}
			}
		}
	})
	if err := e.oldManager().StartSystem(t.Context(), systemTo, "admin"); err != nil {
		t.Fatal(err)
	}
	e.waitHandedOver()
	jobs := e.newManager()
	e.resumedUntil(jobs, func() bool { return e.appliance().Status.Update.HandBack != "" })
	if err := os.Rename(dir+".gone", dir); err != nil {
		t.Fatal(err)
	}
	e.resumedUntil(jobs, func() bool { return !jobs.Running() && e.managerImage() == previousManager })
	e.handedBack(jobs, update.BundleUnavailable)
	if got := c.order("rollback"); !slices.Equal(got, []string{nodeWorker}) {
		t.Errorf("rolled back %v, want the worker", got)
	}
}

// TestRetryFollowsTheClusterSpec runs a failed update again on the nodes of the cluster's spec: a node removed since
// is left out, one added is updated after the others, and one done that no longer runs the new Talos, as after a
// replace, is updated again. Past the point of no return a removed node no longer holds the Kubernetes step.
func TestRetryFollowsTheClusterSpec(t *testing.T) {
	t.Run("talos", func(t *testing.T) {
		e, c := newClusterEnv(t, []string{nodeB, nodeC}, nodeWorker)
		// The worker was updated, then replaced: it runs the old Talos.
		e.atNodes(v1alpha1.NodeUpdate{Name: nodeWorker + domain, Step: update.NodeStepUndrain, Done: true}, nodeB, nodeC, nodeName)
		e.updateStatus(func(st *v1alpha1.ApplianceStatus) { st.Update.Message = update.ClusterNotReady })
		e.leave(nodeC)
		c.join("node-x")
		u := e.retried()
		want := []string{nodeWorker, nodeB, nodeName, "node-x"}
		if u.Step != update.StepDone || u.Message != "" {
			t.Fatalf("update %+v", u)
		}
		wantNodesDone(t, u, want)
		if got := c.order("drain"); !slices.Equal(got, want) {
			t.Errorf("updated %v, want %v", got, want)
		}
		if got := c.of(nodeC); len(got) != 0 {
			t.Errorf("calls of the removed node %q", got)
		}
	})
	t.Run("kubernetes", func(t *testing.T) {
		e, c := newClusterEnv(t, []string{nodeB, nodeC}, nodeWorker)
		e.crashedAtSystem(update.StepKubernetes, 6)
		var nodes []v1alpha1.NodeUpdate
		for _, name := range []string{nodeWorker, nodeB, nodeC, nodeName} {
			c.nodes[name].runs(newTalos, systemTo)
			nodes = append(nodes, v1alpha1.NodeUpdate{Name: name + domain, Step: update.NodeStepUndrain, Done: true})
		}
		e.updateStatus(func(st *v1alpha1.ApplianceStatus) {
			st.Update.Nodes, st.Update.Message, st.Update.Deadline = nodes, update.Failed, nil
		})
		e.leave(nodeC)
		c.join("node-x")
		c.nodes["node-x"].runs(newTalos, systemTo)
		// A node joined since runs the installer already set, so it is done as the others.
		u := e.retried()
		if u.Step != update.StepDone || u.Message != "" {
			t.Errorf("update %+v", u)
		}
		wantNodesDone(t, u, []string{nodeWorker, nodeB, nodeName, "node-x"})
		if got := c.of(nodeC); len(got) != 0 {
			t.Errorf("calls of the removed node %q", got)
		}
	})
}

// TestRetryTakesTheMaintenanceOfAWaitingNode keeps a node the administrator put in maintenance after the update failed,
// before its update began, in maintenance once the update runs again.
func TestRetryTakesTheMaintenanceOfAWaitingNode(t *testing.T) {
	e, c := newClusterEnv(t, []string{nodeB, nodeC}, nodeWorker)
	e.atNodes(v1alpha1.NodeUpdate{}, nodeWorker, nodeB, nodeC, nodeName)
	e.updateStatus(func(st *v1alpha1.ApplianceStatus) { st.Update.Message = update.ClusterNotReady })
	e.setSpec(func(a *v1alpha1.Appliance) { a.Spec.NodeNamed(nodeWorker + domain).Maintenance = true })
	u := e.retried()
	if u.Step != update.StepDone || !u.Nodes[0].Maintenance {
		t.Errorf("update %+v", u)
	}
	if got := c.of(nodeWorker); slices.Contains(got, "undrain") || !slices.Contains(got, "drain") {
		t.Errorf("calls of the node in maintenance %q, want it never undrained", got)
	}
}

// retried installs the release of the failed update again in the new manager and waits for its end.
func (e *systemEnv) retried() *v1alpha1.UpdateStatus {
	e.t.Helper()
	jobs := e.newManager()
	if err := jobs.StartSystem(e.t.Context(), systemTo, "admin"); err != nil {
		e.t.Fatal(err)
	}
	return e.waitEnded(jobs)
}

// TestRollbackChecksTheMajorityAfterItsDrain stops the rollback before the reboot of a voting node whose etcd majority
// was lost while it drained, and goes on once run again with the majority back.
func TestRollbackChecksTheMajorityAfterItsDrain(t *testing.T) {
	e, c := newClusterEnv(t, []string{nodeB, nodeC}, nodeWorker)
	e.nodeHealth = time.Second
	drains := 0
	c.set(func(c *fakeCluster) {
		c.consoleDown[nodeC] = true
		c.onEvent = func(event string) {
			if event == nodeB+" drain" {
				if drains++; drains == 2 {
					c.set(func(c *fakeCluster) { c.unhealthy[nodeC] = true })
				}
			}
		}
	})
	u := e.updateInTheNewManager()
	if u.Message != update.RollbackMajorityAtRisk || !update.Retryable(u, systemTo) || !u.HoldsAddons() {
		t.Errorf("update %+v, want a retryable %s with the add-on pass held", u, update.RollbackMajorityAtRisk)
	}
	if got := c.order("rollback"); !slices.Equal(got, []string{nodeC}) {
		t.Errorf("rolled back %v, want only the failed node", got)
	}
	c.set(func(c *fakeCluster) { c.unhealthy[nodeC], c.onEvent = false, nil })
	jobs := e.newManager()
	// While the failed update holds, nothing but running it again starts.
	if err := jobs.StartSystem(t.Context(), "9.9.9", "admin"); update.Reason(err) != update.SystemUpdateFailed {
		t.Errorf("another system update: %v, want %s", err, update.SystemUpdateFailed)
	}
	if err := jobs.StartPlatform(t.Context(), "9.9.9", "admin"); update.Reason(err) != update.SystemUpdateFailed {
		t.Errorf("a platform update: %v, want %s", err, update.SystemUpdateFailed)
	}
	// A node joined while the update was rolled back may run either Talos: the rollback does not go on with it.
	c.join("node-x")
	if err := jobs.StartSystem(t.Context(), systemTo, "admin"); update.Reason(err) != update.ClusterNotReady {
		t.Errorf("run again with a node joined: %v, want %s", err, update.ClusterNotReady)
	}
	e.leave("node-x")
	if err := jobs.StartSystem(t.Context(), systemTo, "admin"); err != nil {
		t.Fatal(err)
	}
	e.handedBack(jobs, update.HealthCheckFailed)
	if got := c.order("rollback"); !slices.Equal(got, []string{nodeC, nodeB, nodeWorker}) {
		t.Errorf("rolled back %v, want every updated node", got)
	}
}

// TestRollbackWaitsForThePinnedPods drains the next node of a rollback only once the messaging member of the node
// rolled back before it is ready again; one that stays not ready stops the rollback, which goes on once run again.
func TestRollbackWaitsForThePinnedPods(t *testing.T) {
	t.Run("ready again", func(t *testing.T) {
		e, _ := rollbackWithPinned(t, false)
		if u := e.update(); u.Message != update.HealthCheckFailed {
			t.Errorf("update %+v", u)
		}
	})
	t.Run("never ready", func(t *testing.T) {
		e, member := rollbackWithPinned(t, true)
		u := e.updateInTheNewManager()
		if u.Message != update.RollbackClusterNotReady || !update.Retryable(u, systemTo) || !u.HoldsAddons() {
			t.Fatalf("update %+v, want a retryable %s with the add-on pass held", u, update.RollbackClusterNotReady)
		}
		setPodReady(e, member)
		jobs := e.newManager()
		if err := jobs.StartSystem(t.Context(), systemTo, "admin"); err != nil {
			t.Fatal(err)
		}
		e.handedBack(jobs, update.HealthCheckFailed)
	})
}

// rollbackWithPinned is a cluster whose node-c fails its gate: at its rollback its messaging member is created not
// ready, ready a moment later unless never; node-b may not be drained for its rollback before it is ready.
func rollbackWithPinned(t *testing.T, never bool) (*systemEnv, *corev1.Pod) {
	e, c := newClusterEnv(t, []string{nodeB, nodeC}, nodeWorker)
	e.nodeHealth = 2 * time.Second
	member := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: platform.Namespace, Name: platform.Name + "-messaging-server-2", Labels: messagingLabels},
		Spec:       corev1.PodSpec{NodeName: nodeC, Containers: []corev1.Container{{Name: "rabbitmq", Image: "rabbitmq"}}},
	}
	t.Cleanup(func() { _ = e.c.Delete(context.Background(), member, client.GracePeriodSeconds(0)) })
	drains := 0
	onEvent := func(event string) {
		switch event {
		case nodeC + " rollback":
			e.createPinned(member, never)
		case nodeB + " drain":
			if drains++; drains == 2 && !podReadyNow(e, member) {
				t.Error("node-b was drained for its rollback while the messaging member of node-c was not ready")
			}
		}
	}
	c.set(func(c *fakeCluster) { c.consoleDown[nodeC], c.onEvent = true, onEvent })
	return e, member
}

// createPinned creates the pinned pod p, not ready; unless never, it is ready after a while.
func (e *systemEnv) createPinned(p *corev1.Pod, never bool) {
	if err := e.c.Create(context.Background(), p); err != nil {
		e.t.Error(err)
		return
	}
	if !never {
		go func() {
			time.Sleep(300 * time.Millisecond)
			// The test may have ended, and its pod gone, by now.
			_ = markReady(e, p)
		}()
	}
}

func setPodReady(e *systemEnv, p *corev1.Pod) {
	if err := markReady(e, p); err != nil {
		e.t.Error(err)
	}
}

// markReady reports the pod p ready.
func markReady(e *systemEnv, p *corev1.Pod) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		live := &corev1.Pod{}
		if err := e.c.Get(context.Background(), client.ObjectKeyFromObject(p), live); err != nil {
			return err
		}
		live.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
		return e.c.Status().Update(context.Background(), live)
	})
}

func podReadyNow(e *systemEnv, p *corev1.Pod) bool {
	live := &corev1.Pod{}
	if err := e.c.Get(context.Background(), client.ObjectKeyFromObject(p), live); err != nil {
		return false
	}
	return slices.ContainsFunc(live.Status.Conditions, func(c corev1.PodCondition) bool {
		return c.Type == corev1.PodReady && c.Status == corev1.ConditionTrue
	})
}

// TestRollbackCallLostBeforeTheNode rolls back once more a node whose rollback call never reached it: a power cycle
// boots it into the new Talos, which it still has as its default.
func TestRollbackCallLostBeforeTheNode(t *testing.T) {
	e, c := newClusterEnv(t, []string{nodeB, nodeC}, nodeWorker)
	e.nodeHealth, e.rebootRetry = time.Second, 50*time.Millisecond
	c.set(func(c *fakeCluster) {
		c.consoleDown[nodeB] = true
		c.nodes[nodeWorker].rollbackLost = 1
	})
	u := e.update()
	if u.Message != update.HealthCheckFailed {
		t.Errorf("update %+v", u)
	}
	if got := c.of(nodeWorker); !slices.Equal(got[len(got)-5:], []string{"drain", "rollback", "reboot", "rollback", "undrain"}) {
		t.Errorf("calls of the node %q, want it rolled back again after the power cycle", got)
	}
	c.wantRolledBack(t, u, nodeWorker, nodeB)
}

// TestRollbackResumedAfterAPowerCycle rolls a node back once more when the manager that waited for its rollback is gone
// and the node booted the new Talos, as after the power cycle of the manager's own node: the new manager does not know
// the node was power-cycled.
func TestRollbackResumedAfterAPowerCycle(t *testing.T) {
	e, c := newClusterEnv(t, []string{nodeB, nodeC}, nodeWorker)
	e.crashedAtSystem(update.StepRolledBack, 3)
	node := c.nodes[nodeWorker]
	node.installed = true
	node.runs(newTalos, systemTo)
	node.reboot()
	deadline := metav1.NewTime(time.Now().Add(time.Minute))
	e.updateStatus(func(st *v1alpha1.ApplianceStatus) {
		st.Update.HandBack = update.HealthCheckFailed
		st.Update.Nodes = []v1alpha1.NodeUpdate{{Name: nodeWorker + domain, Step: update.NodeStepRollback, Boot: bootID(0), Deadline: &deadline}}
	})
	if u := e.takeOver(); u.Message != update.HealthCheckFailed {
		t.Errorf("update %+v, want it handed back and failed with %s", u, update.HealthCheckFailed)
	}
	if got := node.count("rollback"); got != 1 {
		t.Errorf("%d rollbacks, want the node rolled back once more", got)
	}
}

// TestRollbackAgainKeepsTheMajority does not roll a voting node back once more while another voting node's etcd member
// is unhealthy, which taking this node down again would leave without a majority: the rollback that never took ends
// at the node's deadline.
func TestRollbackAgainKeepsTheMajority(t *testing.T) {
	e, c := newClusterEnv(t, []string{nodeB, nodeC}, nodeWorker)
	e.nodeHealth, e.rebootRetry = time.Second, 50*time.Millisecond
	rollbackCalled := false
	c.set(func(c *fakeCluster) {
		c.consoleDown[nodeC] = true
		c.nodes[nodeC].rollbackLost = 1
		c.onEvent = func(event string) {
			switch {
			case event == nodeC+" rollback":
				rollbackCalled = true
			case event == nodeC+" reboot" && rollbackCalled:
				c.set(func(c *fakeCluster) { c.unhealthy[nodeB] = true })
			}
		}
	})
	u := e.updateInTheNewManager()
	if u.Message != update.TalosRollbackFailed {
		t.Errorf("update %+v, want failed with %s", u, update.TalosRollbackFailed)
	}
	if got := c.nodes[nodeC].count("rollback"); got != 1 {
		t.Errorf("%d rollbacks of node-c, want only the first", got)
	}
}

// TestGateRollsBackANodeKubernetesSeesOnItsOldBoot rolls back a node that runs the new Talos while Kubernetes still
// shows its old boot, as when its kubelet never started, with the nodes updated before it.
func TestGateRollsBackANodeKubernetesSeesOnItsOldBoot(t *testing.T) {
	e, c := newClusterEnv(t, []string{nodeB, nodeC}, nodeWorker)
	e.nodeHealth = time.Second
	c.set(func(c *fakeCluster) { c.nodes[nodeB].unseenBoots = 1 })
	u := e.update()
	if u.Message != update.HealthCheckFailed {
		t.Errorf("update %+v", u)
	}
	if got := c.order("rollback"); !slices.Equal(got, []string{nodeB, nodeWorker}) {
		t.Errorf("rolled back %v, want the node on the new Talos too", got)
	}
	c.wantRolledBack(t, u, nodeWorker, nodeB)
}

// TestGateUnreadableOnItsOldBootIsDecidedLater neither returns to service nor leaves out of the rollback a node past
// its gate's deadline whose Talos cannot be read while Kubernetes still shows its old boot: it may run the new Talos.
func TestGateUnreadableOnItsOldBootIsDecidedLater(t *testing.T) {
	e, c := newClusterEnv(t, []string{nodeB, nodeC}, nodeWorker)
	e.node.unseenBoots = 1
	e.crashedAtNode(c, update.NodeStepGate)
	past := metav1.NewTime(time.Now().Add(-time.Minute))
	e.updateStatus(func(st *v1alpha1.ApplianceStatus) { st.Update.Nodes[3].Deadline = &past })
	e.node.readErr = status.Error(codes.Unavailable, "no route to host")
	e.self = nodeB
	jobs := e.newManager()
	if err := jobs.Resume(t.Context()); err != nil {
		t.Fatal(err)
	}
	e.waitStopped(jobs)
	if u := e.appliance().Status.Update; u.Message != "" || u.Nodes[3].Step != update.NodeStepGate {
		t.Errorf("update %+v, want the node kept at its gate", u)
	}
	if got := c.of(nodeName); slices.Contains(got, "undrain") {
		t.Errorf("calls of the node %q, want it not returned to service", got)
	}
}

// TestPinnedPodGoingAwayHoldsTheNextNode drains the next node only once a messaging member that is going away is gone.
func TestPinnedPodGoingAwayHoldsTheNextNode(t *testing.T) {
	e, c := newClusterEnv(t, []string{nodeB, nodeC}, nodeWorker)
	e.atNodes(v1alpha1.NodeUpdate{Name: nodeWorker + domain, Step: update.NodeStepUndrain, Done: true}, nodeB, nodeC, nodeName)
	c.nodes[nodeWorker].runs(newTalos, systemTo)
	member := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: platform.Namespace, Name: platform.Name + "-messaging-server-1", Labels: messagingLabels,
			Finalizers: []string{"test.example.com/keep"},
		},
		Spec: corev1.PodSpec{NodeName: nodeC, Containers: []corev1.Container{{Name: "rabbitmq", Image: "rabbitmq"}}},
	}
	e.createReadyPod(member)
	if err := e.c.Delete(t.Context(), member, client.GracePeriodSeconds(0)); err != nil {
		t.Fatal(err)
	}
	e.wantWaitingBefore(c, nodeB)
	patch := client.MergeFrom(member.DeepCopy())
	member.Finalizers = nil
	if err := e.c.Patch(t.Context(), member, patch); err != nil {
		t.Fatal(err)
	}
	if u := e.takeOver(); u.Step != update.StepDone || u.Message != "" {
		t.Errorf("update %+v", u)
	}
}

// TestInstallResumedAfterTheNodeBootedTheNewTalos does not install again a node that booted the new Talos since its
// install, which would replace the Talos its rollback boots.
func TestInstallResumedAfterTheNodeBootedTheNewTalos(t *testing.T) {
	e, c := newClusterEnv(t, []string{nodeB, nodeC}, nodeWorker)
	e.crashedAtNode(c, update.NodeStepInstall)
	e.updateStatus(func(st *v1alpha1.ApplianceStatus) { st.Update.Nodes[3].Boot = bootID(0) })
	e.node.installed = true
	e.node.runs(newTalos, systemTo)
	e.node.reboot()
	e.self = nodeB
	if u := e.takeOver(); u.Step != update.StepDone || u.Message != "" {
		t.Fatalf("update %+v", u)
	}
	if got := c.of(nodeName); slices.ContainsFunc(got, func(c string) bool { return strings.HasPrefix(c, "upgrade") || c == "reboot" }) {
		t.Errorf("calls of the node %q, want no install or reboot again", got)
	}
}

// TestInstallResumedWhileTheNodeCannotBeRead keeps the boot recorded before the install, and installs nothing, when
// the node booted since but the Talos it runs cannot be read: the node may have booted the new Talos, and its install
// would replace the Talos its rollback boots. Past the deadline of its step the gate decides instead.
func TestInstallResumedWhileTheNodeCannotBeRead(t *testing.T) {
	for name, deadline := range map[string]time.Duration{"before the deadline": time.Minute, "past the deadline": -time.Minute} {
		t.Run(name, func(t *testing.T) {
			e, c := newClusterEnv(t, []string{nodeB, nodeC}, nodeWorker)
			e.crashedAtNode(c, update.NodeStepInstall)
			due := metav1.NewTime(time.Now().Add(deadline))
			e.updateStatus(func(st *v1alpha1.ApplianceStatus) {
				st.Update.Nodes[3].Boot, st.Update.Nodes[3].Deadline = bootID(0), &due
			})
			e.node.installed = true
			e.node.reboot()
			e.node.readErr = status.Error(codes.Unavailable, "no route to host")
			e.self = nodeB
			jobs := e.newManager()
			if err := jobs.Resume(t.Context()); err != nil {
				t.Fatal(err)
			}
			e.waitStopped(jobs)
			u := e.appliance().Status.Update
			if n := u.Nodes[3]; u.Message != "" || n.Step != update.NodeStepInstall || n.Boot != bootID(0) {
				t.Errorf("update %+v, want the node kept at its install with its recorded boot", u)
			}
			if got := c.of(nodeName); slices.ContainsFunc(got, func(c string) bool { return strings.HasPrefix(c, "upgrade") || strings.HasPrefix(c, "pull") }) {
				t.Errorf("calls of the node %q, want no install", got)
			}
		})
	}
}

// TestGateIgnoresForgedDaemonSetPods ignores, in a node's health gate, a pod that names a DaemonSet as its owner but
// is no pod of a DaemonSet of the appliance.
func TestGateIgnoresForgedDaemonSetPods(t *testing.T) {
	e, _ := newClusterEnv(t, []string{nodeB, nodeC}, nodeWorker)
	for _, ns := range []string{kubeSystem, "default"} {
		forged := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: ns, Name: "forged",
				OwnerReferences: []metav1.OwnerReference{{
					APIVersion: "apps/v1", Kind: "DaemonSet", Name: "cilium", UID: "forged", Controller: new(true),
				}},
			},
			Spec: corev1.PodSpec{NodeName: nodeB, Containers: []corev1.Container{{Name: "x", Image: "x"}}},
		}
		if err := e.c.Create(t.Context(), forged); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = e.c.Delete(context.Background(), forged, client.GracePeriodSeconds(0)) })
	}
	if u := e.update(); u.Step != update.StepDone || u.Message != "" {
		t.Errorf("update %+v", u)
	}
}

// TestGateWaitsForTheAppliancesDaemonSetPods fails the gate of a node whose pod of a DaemonSet of the appliance is not
// ready.
func TestGateWaitsForTheAppliancesDaemonSetPods(t *testing.T) {
	e, c := newClusterEnv(t, []string{nodeB, nodeC}, nodeWorker)
	e.nodeHealth = 500 * time.Millisecond
	pod := &corev1.Pod{}
	if err := e.c.Get(t.Context(), client.ObjectKey{Namespace: kubeSystem, Name: "ds-" + nodeB}, pod); err != nil {
		t.Fatal(err)
	}
	pod.Status.Conditions = nil
	if err := e.c.Status().Update(t.Context(), pod); err != nil {
		t.Fatal(err)
	}
	if u := e.update(); u.Message != update.HealthCheckFailed {
		t.Errorf("update %+v", u)
	}
	if got := c.order("rollback"); !slices.Equal(got, []string{nodeB, nodeWorker}) {
		t.Errorf("rolled back %v", got)
	}
}

// TestGateIgnoresDaemonSetPodsOutsideTheirNamespace ignores, in a node's health gate, a pod owned by a DaemonSet of
// the appliance by UID but in another namespace.
func TestGateIgnoresDaemonSetPodsOutsideTheirNamespace(t *testing.T) {
	e, _ := newClusterEnv(t, []string{nodeB, nodeC}, nodeWorker)
	ds := e.daemonSet()
	stray := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "default", Name: "stray",
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: "apps/v1", Kind: "DaemonSet", Name: ds.Name, UID: ds.UID, Controller: new(true),
			}},
		},
		Spec: corev1.PodSpec{NodeName: nodeB, Containers: []corev1.Container{{Name: "x", Image: "x"}}},
	}
	if err := e.c.Create(t.Context(), stray); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = e.c.Delete(context.Background(), stray, client.GracePeriodSeconds(0)) })
	if u := e.update(); u.Step != update.StepDone || u.Message != "" {
		t.Errorf("update %+v", u)
	}
}
