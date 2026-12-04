package manager

import (
	"context"
	"errors"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/leaderelection/resourcelock"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/OmniTrustILM/appliance-ng/api/v1alpha1"
	"github.com/OmniTrustILM/appliance-ng/internal/peer"
	"github.com/OmniTrustILM/appliance-ng/internal/talos"
)

// TestLeaderStepsDownForMaintenance: a leader whose node goes into maintenance stops writing at once, releases the
// Lease for another manager and is told it lost the lead; once it follows, it does not take the lead again while it
// yields, and takes it once it no longer does.
func TestLeaderStepsDownForMaintenance(t *testing.T) {
	ctx := context.Background()
	lease, lock, _, lost := heldLease(t)
	var yield atomic.Bool
	lease.YieldWhen(func(context.Context, bool) bool { return yield.Load() })
	renewal := resourcelock.LeaderElectionRecord{HolderIdentity: lock.identity, LeaderTransitions: 3}
	if err := lease.Update(ctx, renewal); err != nil || lease.Check() != nil {
		t.Fatalf("renew while in service: %v", err)
	}

	yield.Store(true)
	if err := lease.Update(ctx, renewal); !errors.Is(err, errYield) {
		t.Fatalf("renew in maintenance: %v, want it refused", err)
	}
	if err := lease.Check(); !errors.Is(err, ErrNotLeader) {
		t.Errorf("Check after stepping down: %v, want %v", err, ErrNotLeader)
	}
	if r := lock.record; r.HolderIdentity != "" || r.LeaderTransitions != 3 || r.LeaseDurationSeconds != 1 {
		t.Errorf("record %+v, want the Lease released", r)
	}
	if lost.Load() != 1 {
		t.Errorf("lost the lead %d times, want once", lost.Load())
	}

	if err := lease.Create(ctx, renewal); !errors.Is(err, errYield) || lock.record.HolderIdentity != "" {
		t.Errorf("took the lead while yielding: %v, record %+v", err, lock.record)
	}
	if lost.Load() != 1 {
		t.Error("a follower that yields was told it lost the lead")
	}
	yield.Store(false)
	if err := lease.Update(ctx, renewal); err != nil || lease.Check() != nil {
		t.Errorf("take the lead back in service: %v", err)
	}
	// A release by the leader election itself is no renewal and passes.
	yield.Store(true)
	if err := lease.Update(ctx, resourcelock.LeaderElectionRecord{}); err != nil {
		t.Errorf("release: %v", err)
	}
}

func readyManager(name, node string, ready bool) *corev1.Pod {
	status := corev1.ConditionFalse
	if ready {
		status = corev1.ConditionTrue
	}
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: SystemNamespace, Name: name, Labels: map[string]string{"app.kubernetes.io/name": managerDaemonSet}},
		Spec:       corev1.PodSpec{NodeName: node},
		Status:     corev1.PodStatus{Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: status}}},
	}
}

// TestHandsOver: a manager gives up the lead only while its node is in maintenance and the manager of another voting
// node in service runs ready.
func TestHandsOver(t *testing.T) {
	ctx := context.Background()
	appliance := func(maintenance ...string) *v1alpha1.Appliance {
		a := &v1alpha1.Appliance{ObjectMeta: metav1.ObjectMeta{Name: v1alpha1.ApplianceName}}
		for _, host := range []string{"ilm", "ilm2", "ilm3"} {
			role := v1alpha1.NodeRoleVoting
			if host == "ilm3" {
				role = v1alpha1.NodeRoleWorker
			}
			n := v1alpha1.ClusterNode{HostName: host + ".example.com", Role: role}
			for _, m := range maintenance {
				n.Maintenance = n.Maintenance || m == host
			}
			a.Spec.Cluster.Nodes = append(a.Spec.Cluster.Nodes, n)
		}
		return a
	}
	behind := func(maintenance ...string) *v1alpha1.Appliance {
		a := appliance(maintenance...)
		a.Status.Cluster = &v1alpha1.ClusterStatus{Nodes: []v1alpha1.NodeStatus{
			{HostName: "ilm.example.com", CopyBehind: true}, {HostName: "ilm2.example.com", CopyBehind: true},
		}}
		return a
	}
	selfBehind := appliance("ilm")
	selfBehind.Status.Cluster = &v1alpha1.ClusterStatus{Nodes: []v1alpha1.NodeStatus{{HostName: "ilm.example.com", CopyBehind: true}}}
	nodes := []client.Object{
		&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "ilm"}}, &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "ilm2"}},
		&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "ilm3"}},
	}
	for _, tc := range []struct {
		name string
		objs []client.Object
		want bool
	}{
		{"in service", []client.Object{appliance(), readyManager("m2", "ilm2", true)}, false},
		{"maintenance with a ready voting manager", []client.Object{appliance("ilm"), readyManager("m2", "ilm2", true)}, true},
		{"maintenance with the other manager not ready", []client.Object{appliance("ilm"), readyManager("m2", "ilm2", false)}, false},
		{"maintenance with the other voting node drained too", []client.Object{appliance("ilm", "ilm2"), readyManager("m2", "ilm2", true)}, false},
		{"maintenance with a manager on a worker only", []client.Object{appliance("ilm"), readyManager("m3", "ilm3", true)}, false},
		{"no Appliance", []client.Object{readyManager("m2", "ilm2", true)}, false},
		{"maintenance while the other voting node lacks files", []client.Object{behind("ilm"), readyManager("m2", "ilm2", true)}, false},
		{"maintenance while only its own node lacks files", []client.Object{selfBehind, readyManager("m2", "ilm2", true)}, true},
	} {
		c := fake.NewClientBuilder().WithScheme(testClient.Scheme()).WithObjects(append(tc.objs, nodes...)...).Build()
		if got := NewHandOver(c, "ilm").HandsOver(ctx); got != tc.want {
			t.Errorf("%s: HandsOver = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// TestHandOverAnyway: while another voting node lacks the leader's files, the manager could hand over but does not,
// until told to hand over anyway; that lasts until its node leaves maintenance.
func TestHandOverAnyway(t *testing.T) {
	ctx := context.Background()
	a := &v1alpha1.Appliance{ObjectMeta: metav1.ObjectMeta{Name: v1alpha1.ApplianceName}}
	a.Spec.Cluster.Nodes = []v1alpha1.ClusterNode{
		{HostName: "ilm.example.com", Role: v1alpha1.NodeRoleVoting, Maintenance: true},
		{HostName: "ilm2.example.com", Role: v1alpha1.NodeRoleVoting},
	}
	a.Status.Cluster = &v1alpha1.ClusterStatus{Nodes: []v1alpha1.NodeStatus{{HostName: "ilm2.example.com", CopyBehind: true}}}
	c := fake.NewClientBuilder().WithScheme(testClient.Scheme()).WithObjects(a, readyManager("m2", "ilm2", true),
		&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "ilm"}}, &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "ilm2"}}).Build()
	h := NewHandOver(c, "ilm")
	if h.HandsOver(ctx) || !h.CouldHandOver(ctx) {
		t.Fatalf("hands over %v, could %v; want only could while copies are behind", h.HandsOver(ctx), h.CouldHandOver(ctx))
	}
	h.Anyway()
	if !h.HandsOver(ctx) {
		t.Fatal("does not hand over anyway")
	}
	a.Spec.Cluster.Nodes[0].Maintenance = false
	if err := c.Update(ctx, a); err != nil {
		t.Fatal(err)
	}
	if h.HandsOver(ctx) {
		t.Fatal("hands over in service")
	}
	a.Spec.Cluster.Nodes[0].Maintenance = true
	if err := c.Update(ctx, a); err != nil {
		t.Fatal(err)
	}
	if h.HandsOver(ctx) {
		t.Error("hands over anyway after its node was back in service")
	}
}

// TestHandsOverAfterAFreshCopy: a manager hands over only once a copy run at that moment left no other voting node in
// service behind, so that what it wrote since the last round of copies is not lost with its node; the copy is bounded,
// and is not run when it could not hand over or hands over anyway.
func TestHandsOverAfterAFreshCopy(t *testing.T) {
	ctx := context.Background()
	a := &v1alpha1.Appliance{ObjectMeta: metav1.ObjectMeta{Name: v1alpha1.ApplianceName}}
	a.Spec.Cluster.Nodes = []v1alpha1.ClusterNode{
		{HostName: "ilm.example.com", Role: v1alpha1.NodeRoleVoting, Maintenance: true},
		{HostName: "ilm2.example.com", Role: v1alpha1.NodeRoleVoting},
		{HostName: "ilm3.example.com", Role: v1alpha1.NodeRoleVoting, Maintenance: true},
	}
	c := fake.NewClientBuilder().WithScheme(testClient.Scheme()).WithObjects(a, readyManager("m2", "ilm2", true),
		&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "ilm"}}, &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "ilm2"}}).Build()
	h := NewHandOver(c, "ilm")
	var (
		behind  map[string]bool
		failure error
		copies  int
		bounded bool
	)
	h.CopyWith(func(ctx context.Context) (map[string]bool, error) {
		copies++
		deadline, ok := ctx.Deadline()
		bounded = ok && time.Until(deadline) <= handOverCopyTimeout
		return behind, failure
	})
	for _, tc := range []struct {
		name    string
		behind  map[string]bool
		failure error
		want    bool
	}{
		{"the node in service behind", map[string]bool{"ilm2.example.com": true}, nil, false},
		{"no voting nodes read", nil, errors.New("cache not synced"), false},
		{"caught up", map[string]bool{"ilm2.example.com": false}, nil, true},
		{"only a node in maintenance behind", map[string]bool{"ilm2.example.com": false, "ilm3.example.com": true}, nil, true},
	} {
		behind, failure = tc.behind, tc.failure
		if got := h.HandsOver(ctx); got != tc.want || !bounded {
			t.Errorf("%s: HandsOver = %v, bounded %v; want %v after a bounded copy", tc.name, got, bounded, tc.want)
		}
	}

	copies, behind = 0, map[string]bool{"ilm2.example.com": true}
	if !h.CouldHandOver(ctx) || copies != 0 {
		t.Errorf("could hand over: copied %d times, want none", copies)
	}
	h.Anyway()
	if !h.HandsOver(ctx) || copies != 0 {
		t.Errorf("hands over anyway: copied %d times, want none", copies)
	}
}

// TestYieldCopiesOnlyWhileLeading: only a manager that holds the lead runs the fresh copy of its files before it gives
// it up; one that does not lead yet, whose copy every follower would refuse, yields on the last round of copies, so
// that a manager on a node in maintenance does not take the lead from a ready manager in service.
func TestYieldCopiesOnlyWhileLeading(t *testing.T) {
	ctx := context.Background()
	a := &v1alpha1.Appliance{ObjectMeta: metav1.ObjectMeta{Name: v1alpha1.ApplianceName}}
	a.Spec.Cluster.Nodes = []v1alpha1.ClusterNode{
		{HostName: "ilm.example.com", Role: v1alpha1.NodeRoleVoting, Maintenance: true},
		{HostName: "ilm2.example.com", Role: v1alpha1.NodeRoleVoting},
	}
	c := fake.NewClientBuilder().WithScheme(testClient.Scheme()).WithObjects(a, readyManager("m2", "ilm2", true),
		&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "ilm"}}, &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "ilm2"}}).Build()
	h := NewHandOver(c, "ilm")
	copies := 0
	h.CopyWith(func(context.Context) (map[string]bool, error) {
		copies++
		return nil, peer.ErrNotFollower
	})
	if !h.Yields(ctx, false) || copies != 0 {
		t.Errorf("before it leads: yields %v after %d copies, want it to yield without a copy", h.Yields(ctx, false), copies)
	}
	if h.Yields(ctx, true) || copies != 1 {
		t.Errorf("while it leads: yields after %d copies, want it to keep the lead after the failed copy", copies)
	}

	a.Status.Cluster = &v1alpha1.ClusterStatus{Nodes: []v1alpha1.NodeStatus{{HostName: "ilm2.example.com", CopyBehind: true}}}
	if err := c.Update(ctx, a); err != nil {
		t.Fatal(err)
	}
	if h.Yields(ctx, false) {
		t.Error("before it leads: yields while the last round left the node in service behind")
	}
}

// TestLeaseTellsYieldWhetherItLeads: the lease asks whether to yield with whether this manager holds the lead, false
// when it would take it and true when it would renew it.
func TestLeaseTellsYieldWhetherItLeads(t *testing.T) {
	ctx := context.Background()
	lock := &memoryLock{identity: peer.HolderIdentity("node-a")}
	lease := newLease(lock, time.Now, nil)
	var asked []bool
	lease.YieldWhen(func(_ context.Context, leading bool) bool {
		asked = append(asked, leading)
		return false
	})
	record := resourcelock.LeaderElectionRecord{HolderIdentity: lock.identity}
	if err := lease.Create(ctx, record); err != nil {
		t.Fatal(err)
	}
	if err := lease.Update(ctx, record); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(asked, []bool{false, true}) {
		t.Errorf("asked with leading %v, want false to take the lead and true to renew it", asked)
	}
}

// deadlineReader records whether each read had a deadline of at most handOverReadTimeout, and fails it.
type deadlineReader struct {
	client.Reader
	bounded bool
}

func (r *deadlineReader) Get(ctx context.Context, _ client.ObjectKey, _ client.Object, _ ...client.GetOption) error {
	deadline, ok := ctx.Deadline()
	r.bounded = ok && time.Until(deadline) <= handOverReadTimeout
	return context.DeadlineExceeded
}

// TestHandsOverReadsAreBounded: the reads of the check, which runs on every renewal of the lead, have their own short
// deadline, so that a slow API server does not cost the renewal.
func TestHandsOverReadsAreBounded(t *testing.T) {
	r := &deadlineReader{}
	if NewHandOver(r, "ilm").HandsOver(context.Background()) || !r.bounded {
		t.Errorf("bounded %v, want a read bounded by %s that keeps the lead", r.bounded, handOverReadTimeout)
	}
}

// blockingNode is a node whose reboot runs until release is closed.
type blockingNode struct {
	talos.Node
	started, release chan struct{}
}

func (n *blockingNode) Reboot(context.Context) error {
	close(n.started)
	<-n.release
	return nil
}

// holder returns the holder of lock's record.
func holder(lock *memoryLock) string {
	lock.mu.Lock()
	defer lock.mu.Unlock()
	return lock.record.HolderIdentity
}

// TestStepDownWaitsForFencedWrites: a leader that steps down releases the Lease only once the fenced writes that
// passed the fence returned, so that none lands after another manager could lead; a write started after the step-down
// is refused, and a write that never returns holds the release up for the bounded margin only.
func TestStepDownWaitsForFencedWrites(t *testing.T) {
	ctx := context.Background()
	lease, lock, _, _ := heldLease(t)
	lease.YieldWhen(func(context.Context, bool) bool { return true })
	node := &blockingNode{started: make(chan struct{}), release: make(chan struct{})}
	fenced := fencedNode{Node: node, lease: lease}
	rebooted := make(chan error, 1)
	go func() { rebooted <- fenced.Reboot(ctx) }()
	<-node.started

	stepped := make(chan error, 1)
	go func() { stepped <- lease.Update(ctx, resourcelock.LeaderElectionRecord{HolderIdentity: lock.identity}) }()
	time.Sleep(50 * time.Millisecond)
	if holder(lock) != lock.identity {
		t.Fatal("the Lease was released while a fenced write was in flight")
	}
	if err := (fencedNode{Node: node, lease: lease}).Reboot(ctx); !errors.Is(err, ErrNotLeader) {
		t.Errorf("a write after the step-down began: %v, want %v", err, ErrNotLeader)
	}
	close(node.release)
	if err := <-rebooted; err != nil {
		t.Fatal(err)
	}
	if err := <-stepped; !errors.Is(err, errYield) || holder(lock) != "" {
		t.Errorf("step-down %v, holder %q: want the Lease released once the write returned", err, holder(lock))
	}

	lease, lock, _, _ = heldLease(t)
	lease.YieldWhen(func(context.Context, bool) bool { return true })
	lease.drainWait = 50 * time.Millisecond
	stuck := &blockingNode{started: make(chan struct{}), release: make(chan struct{})}
	defer close(stuck.release)
	go func() { _ = (fencedNode{Node: stuck, lease: lease}).Reboot(ctx) }()
	<-stuck.started
	if err := lease.Update(ctx, resourcelock.LeaderElectionRecord{HolderIdentity: lock.identity}); !errors.Is(err, errYield) || holder(lock) != "" {
		t.Errorf("step-down %v, holder %q: want the Lease released after the margin", err, holder(lock))
	}
}

// TestFencedWrite: a write that leaves the process by another route than Kubernetes or Talos (an exec into a pod, a
// copy to a peer, the audit file) runs only on the leader, and counts in flight while it runs, so that a step-down
// waits for it.
func TestFencedWrite(t *testing.T) {
	lease, _, clock, _ := heldLease(t)
	var during int64
	if err := lease.Fenced(func() error { during = lease.inFlight.Load(); return nil }); err != nil {
		t.Fatalf("the leader's write: %v", err)
	}
	if during != 1 || lease.inFlight.Load() != 0 {
		t.Errorf("in flight %d during the write and %d after, want 1 and 0", during, lease.inFlight.Load())
	}
	failed := errors.New("exec failed")
	if err := lease.Fenced(func() error { return failed }); !errors.Is(err, failed) {
		t.Errorf("a failed write: %v, want %v", err, failed)
	}

	clock.advance(RenewDeadline)
	ran := false
	if err := lease.Fenced(func() error { ran = true; return nil }); !errors.Is(err, ErrNotLeader) || ran {
		t.Errorf("a stale leader's write: %v, ran %t; want %v and not run", err, ran, ErrNotLeader)
	}
	if lease.inFlight.Load() != 0 {
		t.Errorf("a refused write stays in flight: %d", lease.inFlight.Load())
	}
}
