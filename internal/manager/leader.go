package manager

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	configdoc "github.com/siderolabs/talos/pkg/machinery/config/config"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	coordinationv1client "k8s.io/client-go/kubernetes/typed/coordination/v1"
	corev1client "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/leaderelection/resourcelock"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	crmanager "sigs.k8s.io/controller-runtime/pkg/manager"

	"github.com/OmniTrustILM/appliance-ng/internal/audit"
	"github.com/OmniTrustILM/appliance-ng/internal/peer"
	"github.com/OmniTrustILM/appliance-ng/internal/talos"
)

// The managers of the voting nodes elect their leader with a Lease. A leader that cannot renew steps down after
// RenewDeadline, before any other manager can take the Lease after LeaseDuration.
const (
	LeaseDuration = 15 * time.Second
	RenewDeadline = 10 * time.Second
	RetryPeriod   = 2 * time.Second
)

// ErrNotLeader refuses a write of a manager that does not hold a fresh lease.
var ErrNotLeader = errors.New("this manager does not lead")

// errYield refuses to take or keep the lead while this manager's node is in maintenance and another can lead.
var errYield = errors.New("this manager's node is in maintenance and another manager can lead")

// Lease is the manager's leader election lock. It records when this manager last renewed the Lease, so that every
// leader-only write can check that it still leads: a manager that was paused or cut off resumes believing it leads
// until its renew loop gives up, while another manager may already have taken over.
type Lease struct {
	resourcelock.Interface
	now func() time.Time
	// onLost is called once when a manager that led finds it no longer does.
	onLost func()

	mu sync.Mutex
	// renewed is when the last successful renewal was sent; zero while this manager does not hold the Lease.
	renewed time.Time
	// led is set while this manager holds the Lease and cleared when it releases it.
	led  bool
	lost bool
	// commit is held while a copy received from the leader is committed, and while this manager takes the lead.
	commit sync.Mutex
	// yield reports whether this manager, which holds the lead if leading, gives it up; nil never does.
	yield func(ctx context.Context, leading bool) bool
	// inFlight counts the fenced writes that passed Check and have not returned; a manager that steps down waits for
	// them, for at most drainWait, before it releases the Lease.
	inFlight  atomic.Int64
	drainWait time.Duration
}

// enter admits a fenced write: it counts it in flight before Check, so that a step-down that clears the lead either
// refuses it or waits for it. The returned function ends it.
func (l *Lease) enter() (func(), error) {
	l.inFlight.Add(1)
	if err := l.Check(); err != nil {
		l.inFlight.Add(-1)
		return nil, err
	}
	return func() { l.inFlight.Add(-1) }, nil
}

// Fenced runs write unless Check fails, and counts it in flight while it runs, so that a step-down either refuses it
// or waits for it. It fences the writes that leave the process by another route than the fenced Kubernetes
// configuration or Talos API: an exec into a pod, a copy to a peer, the audit file.
func (l *Lease) Fenced(write func() error) error {
	done, err := l.enter()
	if err != nil {
		return err
	}
	defer done()
	return write()
}

// awaitWrites waits until no fenced write is in flight, for at most drainWait: within the margin between the renew
// deadline and the lease, before another manager could take the Lease had it not been released.
func (l *Lease) awaitWrites(ctx context.Context) {
	deadline := time.Now().Add(l.drainWait)
	for l.inFlight.Load() > 0 && time.Now().Before(deadline) && ctx.Err() == nil {
		time.Sleep(10 * time.Millisecond)
	}
}

// YieldWhen makes this manager neither take nor keep the lead while yield reports true, asked with whether it holds
// the lead. It is set before the manager starts.
func (l *Lease) YieldWhen(yield func(ctx context.Context, leading bool) bool) {
	l.yield = yield
}

// NewLease returns the Lease of the manager on the node node, written with cfg. onLost is called once when the
// manager finds it no longer leads, before its renew loop does.
func NewLease(cfg *rest.Config, node string, onLost func()) (*Lease, error) {
	if node == "" {
		return nil, errors.New("the leader election needs the node name")
	}
	cfg = rest.AddUserAgent(rest.CopyConfig(cfg), "leader-election")
	// A hung request must not use up the renew deadline.
	cfg.Timeout = RenewDeadline / 2
	core, err := corev1client.NewForConfig(cfg)
	if err != nil {
		return nil, fmt.Errorf("create the leader election client: %w", err)
	}
	coordination, err := coordinationv1client.NewForConfig(cfg)
	if err != nil {
		return nil, fmt.Errorf("create the leader election client: %w", err)
	}
	lock, err := resourcelock.New(resourcelock.LeasesResourceLock, SystemNamespace, peer.LeaseName, core, coordination,
		resourcelock.ResourceLockConfig{Identity: peer.HolderIdentity(node)})
	if err != nil {
		return nil, fmt.Errorf("create the leader election lock: %w", err)
	}
	return newLease(lock, time.Now, onLost), nil
}

func newLease(lock resourcelock.Interface, now func() time.Time, onLost func()) *Lease {
	return &Lease{Interface: lock, now: now, onLost: onLost, drainWait: LeaseDuration - RenewDeadline}
}

// ElectionOptions returns o with the leader election on lease: the manager runs its leader-only runnables, every
// controller among them, only while it holds the Lease, and releases it when it stops.
func ElectionOptions(o ctrl.Options, lease *Lease) ctrl.Options {
	o.LeaderElection = true
	o.LeaderElectionID = peer.LeaseName
	o.LeaderElectionNamespace = SystemNamespace
	o.LeaderElectionResourceLockInterface = lease
	o.LeaderElectionReleaseOnCancel = true
	o.LeaseDuration = ptr.To(LeaseDuration)
	o.RenewDeadline = ptr.To(RenewDeadline)
	o.RetryPeriod = ptr.To(RetryPeriod)
	return o
}

// Get reads the Lease; once another manager holds it, this one no longer leads.
func (l *Lease) Get(ctx context.Context) (*resourcelock.LeaderElectionRecord, []byte, error) {
	record, raw, err := l.Interface.Get(ctx)
	if err == nil && record.HolderIdentity != l.Identity() {
		l.mu.Lock()
		l.renewed = time.Time{}
		l.mu.Unlock()
	}
	return record, raw, err
}

// Create takes the Lease when it does not exist yet.
func (l *Lease) Create(ctx context.Context, record resourcelock.LeaderElectionRecord) error {
	if l.yields(ctx, record) {
		return l.stepDown(ctx, record)
	}
	sent := l.now()
	err := l.Interface.Create(ctx, record)
	l.written(record, sent, err)
	return err
}

// Update takes, renews or releases the Lease.
func (l *Lease) Update(ctx context.Context, record resourcelock.LeaderElectionRecord) error {
	if l.yields(ctx, record) {
		return l.stepDown(ctx, record)
	}
	sent := l.now()
	err := l.Interface.Update(ctx, record)
	l.written(record, sent, err)
	return err
}

// yields reports whether record would take or renew the lead for this manager while it gives it up.
func (l *Lease) yields(ctx context.Context, record resourcelock.LeaderElectionRecord) bool {
	if l.yield == nil || record.HolderIdentity != l.Identity() {
		return false
	}
	l.mu.Lock()
	leading := l.led
	l.mu.Unlock()
	return l.yield(ctx, leading)
}

// stepDown refuses to take or renew the lead. A manager that leads stops writing at once, before it releases the
// Lease, so that another manager takes it without waiting for it to expire, and is told it lost the lead.
func (l *Lease) stepDown(ctx context.Context, record resourcelock.LeaderElectionRecord) error {
	l.mu.Lock()
	led := l.led
	lost := led && !l.lost
	l.renewed, l.led, l.lost = time.Time{}, false, l.lost || lost
	l.mu.Unlock()
	if !led {
		return errYield
	}
	l.awaitWrites(ctx)
	now := metav1.NewTime(l.now())
	released := resourcelock.LeaderElectionRecord{
		LeaderTransitions: record.LeaderTransitions, LeaseDurationSeconds: 1, AcquireTime: now, RenewTime: now,
	}
	err := l.Interface.Update(ctx, released)
	if lost && l.onLost != nil {
		l.onLost()
	}
	return errors.Join(errYield, err)
}

// written records the outcome of writing record, sent at sent. A failed write changes nothing: the renew deadline
// decides.
func (l *Lease) written(record resourcelock.LeaderElectionRecord, sent time.Time, err error) {
	if err != nil {
		return
	}
	if record.HolderIdentity == l.Identity() {
		if !l.fresh() {
			// Taking the lead waits for a copy being committed, which is refused once this manager leads.
			l.commit.Lock()
			defer l.commit.Unlock()
		}
		l.mu.Lock()
		defer l.mu.Unlock()
		l.renewed, l.led = sent, true
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.renewed, l.led = time.Time{}, false
}

// Following runs commit, the commit of a copy received from the leader, unless this manager leads, and keeps it from
// taking the lead until commit returns, so that no copy lands after this manager began to write as the leader.
func (l *Lease) Following(commit func() error) error {
	l.commit.Lock()
	defer l.commit.Unlock()
	if l.Leading() {
		return peer.ErrNotFollower
	}
	return commit()
}

// Check returns ErrNotLeader unless this manager holds the Lease and renewed it less than RenewDeadline ago. A
// manager that led and fails the check calls onLost.
func (l *Lease) Check() error {
	l.mu.Lock()
	fresh := l.freshLocked()
	lost := !fresh && l.led && !l.lost
	if lost {
		l.lost = true
	}
	l.mu.Unlock()
	if lost && l.onLost != nil {
		l.onLost()
	}
	if !fresh {
		return ErrNotLeader
	}
	return nil
}

// fresh reports whether this manager renewed the Lease less than RenewDeadline ago.
func (l *Lease) fresh() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.freshLocked()
}

func (l *Lease) freshLocked() bool {
	return !l.renewed.IsZero() && l.now().Sub(l.renewed) < RenewDeadline
}

// Leading reports whether Check passes.
func (l *Lease) Leading() bool {
	return l.Check() == nil
}

// Watch checks the lease every RetryPeriod until ctx ends, so that a manager that resumes after a pause finds it
// lost the lead even while it writes nothing.
func (l *Lease) Watch(ctx context.Context) error {
	ticker := time.NewTicker(RetryPeriod)
	defer ticker.Stop()
	for {
		_ = l.Check()
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

// Fence returns a copy of cfg whose requests other than reads fail with ErrNotLeader unless Check passes. Every
// Kubernetes client of the leader-only work is made from it; the Lease itself is written past it.
func (l *Lease) Fence(cfg *rest.Config) *rest.Config {
	fenced := rest.CopyConfig(cfg)
	fenced.Wrap(func(next http.RoundTripper) http.RoundTripper {
		return roundTripper(func(r *http.Request) (*http.Response, error) {
			switch r.Method {
			case http.MethodGet, http.MethodHead, http.MethodOptions:
			default:
				done, err := l.enter()
				if err != nil {
					if r.Body != nil {
						_ = r.Body.Close()
					}
					return nil, fmt.Errorf("%s %s: %w", r.Method, r.URL.Path, err)
				}
				defer done()
			}
			return next.RoundTrip(r)
		})
	})
	return fenced
}

type roundTripper func(*http.Request) (*http.Response, error)

func (f roundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// Talos returns access that fails with ErrNotLeader unless Check passes. The node it returns checks the lease again
// before every call that changes the node, since a caller may hold it across a long step.
func (l *Lease) Talos(access func(context.Context) (talos.Node, error)) func(context.Context) (talos.Node, error) {
	return func(ctx context.Context) (talos.Node, error) {
		if err := l.Check(); err != nil {
			return nil, err
		}
		node, err := access(ctx)
		if err != nil || node == nil {
			return node, err
		}
		return fencedNode{Node: node, lease: l}, nil
	}
}

// Cluster returns access to the Talos API of every node that fails with ErrNotLeader unless Check passes. Each node
// it returns is fenced as Talos fences the local node, and so are the cluster's own changes.
func (l *Lease) Cluster(access func(context.Context) (talos.Cluster, error)) func(context.Context) (talos.Cluster, error) {
	return func(ctx context.Context) (talos.Cluster, error) {
		if err := l.Check(); err != nil {
			return nil, err
		}
		c, err := access(ctx)
		if err != nil || c == nil {
			return c, err
		}
		return fencedCluster{Cluster: c, lease: l}, nil
	}
}

// fencedCluster is a Talos cluster whose nodes and calls that change the cluster fail with ErrNotLeader unless Check
// passes; reads pass.
type fencedCluster struct {
	talos.Cluster
	lease *Lease
}

func (c fencedCluster) Local() talos.Node { return fencedNode{Node: c.Cluster.Local(), lease: c.lease} }

func (c fencedCluster) Node(name string) talos.Node {
	return fencedNode{Node: c.Cluster.Node(name), lease: c.lease}
}

func (c fencedCluster) RemoveEtcdMember(ctx context.Context, id uint64) error {
	return fencedNode{lease: c.lease}.fenced(func() error { return c.Cluster.RemoveEtcdMember(ctx, id) })
}

func (c fencedCluster) Reset(ctx context.Context, node string) error {
	return fencedNode{lease: c.lease}.fenced(func() error { return c.Cluster.Reset(ctx, node) })
}

// fencedNode is a Talos node whose calls that change the node fail with ErrNotLeader unless Check passes; reads
// pass.
type fencedNode struct {
	talos.Node
	lease *Lease
}

func (n fencedNode) ApplyConfig(ctx context.Context, cfg []byte) error {
	return n.fenced(func() error { return n.Node.ApplyConfig(ctx, cfg) })
}

func (n fencedNode) Bootstrap(ctx context.Context) error {
	return n.fenced(func() error { return n.Node.Bootstrap(ctx) })
}

func (n fencedNode) RecordReset(ctx context.Context) error {
	return n.fenced(func() error { return n.Node.RecordReset(ctx) })
}

func (n fencedNode) ClearResetRecord(ctx context.Context) error {
	return n.fenced(func() error { return n.Node.ClearResetRecord(ctx) })
}

func (n fencedNode) MarkReady(ctx context.Context) error {
	return n.fenced(func() error { return n.Node.MarkReady(ctx) })
}

func (n fencedNode) ResetEphemeral(ctx context.Context) error {
	return n.fenced(func() error { return n.Node.ResetEphemeral(ctx) })
}

func (n fencedNode) PatchConfig(ctx context.Context, patch []byte) error {
	return n.fenced(func() error { return n.Node.PatchConfig(ctx, patch) })
}

func (n fencedNode) RemoveExtensionConfig(ctx context.Context, name, file string) error {
	return n.fenced(func() error { return n.Node.RemoveExtensionConfig(ctx, name, file) })
}

func (n fencedNode) ReplaceDocuments(ctx context.Context, docs []configdoc.Document, remove []string) error {
	return n.fenced(func() error { return n.Node.ReplaceDocuments(ctx, docs, remove) })
}

func (n fencedNode) Upgrade(ctx context.Context, image string) error {
	return n.fenced(func() error { return n.Node.Upgrade(ctx, image) })
}

func (n fencedNode) RebootPowercycle(ctx context.Context) error {
	return n.fenced(func() error { return n.Node.RebootPowercycle(ctx) })
}

func (n fencedNode) SetInstallerImage(ctx context.Context, image string) error {
	return n.fenced(func() error { return n.Node.SetInstallerImage(ctx, image) })
}

func (n fencedNode) PullSystemImage(ctx context.Context, image string) error {
	return n.fenced(func() error { return n.Node.PullSystemImage(ctx, image) })
}

func (n fencedNode) Rollback(ctx context.Context) error {
	return n.fenced(func() error { return n.Node.Rollback(ctx) })
}

func (n fencedNode) SetKubernetesImages(ctx context.Context, component, image string) error {
	return n.fenced(func() error { return n.Node.SetKubernetesImages(ctx, component, image) })
}

func (n fencedNode) Reboot(ctx context.Context) error {
	return n.fenced(func() error { return n.Node.Reboot(ctx) })
}

func (n fencedNode) Shutdown(ctx context.Context) error {
	return n.fenced(func() error { return n.Node.Shutdown(ctx) })
}

func (n fencedNode) fenced(call func() error) error {
	return n.lease.Fenced(call)
}

// FencedAudit is the audit log that only the leader writes.
type FencedAudit struct {
	*audit.Log
	Lease *Lease
	// Stdout receives every written entry as a log record marked log.type=audit, so that log forwarding ships the
	// audit once, from the leader; nil is slog's default logger.
	Stdout *slog.Logger
}

// Write appends e unless Check fails, and then logs it.
func (a FencedAudit) Write(e audit.Entry) error {
	if err := a.Lease.Fenced(func() error { return a.Log.Write(e) }); err != nil {
		return err
	}
	logger := a.Stdout
	if logger == nil {
		logger = slog.Default()
	}
	logger.Info("audit", "log.type", "audit", "audit", e)
	return nil
}

// electedRunnable is a runnable that runs on the leader only, or on every manager.
type electedRunnable struct {
	crmanager.RunnableFunc
	leader bool
}

func (r electedRunnable) NeedLeaderElection() bool { return r.leader }

// OnLeader returns fn as a runnable that runs only while the manager leads.
func OnLeader(fn func(context.Context) error) crmanager.Runnable {
	return electedRunnable{RunnableFunc: fn, leader: true}
}

// OnEveryNode returns fn as a runnable that runs on every manager, leading or not.
func OnEveryNode(fn func(context.Context) error) crmanager.Runnable {
	return electedRunnable{RunnableFunc: fn}
}
