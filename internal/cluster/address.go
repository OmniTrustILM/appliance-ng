// Package cluster runs the changes that span the nodes of the cluster: its shared address.
package cluster

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"slices"
	"sync"
	"time"

	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/OmniTrustILM/appliance-ng/api/v1alpha1"
	"github.com/OmniTrustILM/appliance-ng/internal/certs"
	"github.com/OmniTrustILM/appliance-ng/internal/kube"
	"github.com/OmniTrustILM/appliance-ng/internal/peer"
	"github.com/OmniTrustILM/appliance-ng/internal/talos"
)

// Reasons a change of the cluster address is refused or fails.
const (
	ReasonNotBootstrapped = "notBootstrapped"
	ReasonBusy            = "busy"
	ReasonAddressChanging = "addressChanging"
	// ReasonAddressTaken is a virtual or console address that is a node's own address, or a console address that is
	// the virtual one.
	ReasonAddressTaken = "addressTaken"
	// ReasonNotInSegment is a virtual address outside the segment of a voting node.
	ReasonNotInSegment = "notInSegment"
	// ReasonNoConsoleAddress is a virtual address without a console address.
	ReasonNoConsoleAddress = "noConsoleAddress"
	// ReasonUnreachable is a virtual address that was not announced or did not answer on the API server's port, or a
	// console address that did not on the console's.
	ReasonUnreachable = "addressUnreachable"
	// ReasonNotReady is an appliance whose add-ons or platform did not get ready after the API servers restarted.
	ReasonNotReady = "notReady"
	ReasonFailed   = "failed"
)

// Error is a refused or failed change of the cluster, with a fixed reason and the node it concerns, if any.
type Error struct {
	Reason string
	// Node is the host name or the setup address of the node the reason concerns.
	Node string
	// Release is the release to boot the node from, for ReasonReleaseMismatch.
	Release string
	// Arch is the cluster's CPU architecture, for ReasonArchMismatch.
	Arch string
	// Console marks a reason that concerns the console address.
	Console bool
	err     error
}

func (e *Error) Error() string {
	msg := e.Reason
	if e.Node != "" {
		msg += " (" + e.Node + ")"
	}
	if e.err == nil {
		return msg
	}
	return msg + ": " + e.err.Error()
}

func (e *Error) Unwrap() error { return e.err }

// Reason returns the reason of err, ReasonFailed for an error without one and "" for nil.
func Reason(err error) string {
	var e *Error
	switch {
	case err == nil:
		return ""
	case errors.As(err, &e):
		return e.Reason
	}
	return ReasonFailed
}

// Defaults of AddressDeps.
const (
	// ReachTimeout bounds the wait for the virtual and the console address to be announced and answer.
	ReachTimeout = 5 * time.Minute
	// ReadyTimeout bounds the wait for the add-ons and the platform after the API servers restarted; the operators
	// that lost their leader election restart with a back-off.
	ReadyTimeout = 15 * time.Minute
	defaultPoll  = 10 * time.Second
	dialTimeout  = 5 * time.Second
)

// Admission is the shared admission of the long operations.
type Admission interface {
	// Hold marks a long operation as running until release is called; it refuses at once while another one runs.
	Hold() (release func(), err error)
}

// AddressDeps is what Addresses need. Left unset, Dial, Now, Poll, ReachTimeout and ReadyTimeout take a TCP
// connection, time.Now and the defaults above.
type AddressDeps struct {
	// Client reads and writes the Appliance, the Cilium objects, the Services and the Leases, past the cache.
	Client    client.Client
	Admission Admission
	// Nodes returns the Talos API of every node.
	Nodes func(ctx context.Context) (talos.Cluster, error)
	// Dial checks that hostPort answers.
	Dial         func(ctx context.Context, hostPort string) error
	Log          *slog.Logger
	Now          func() time.Time
	Poll         time.Duration
	ReachTimeout time.Duration
	ReadyTimeout time.Duration
}

func (d *AddressDeps) defaults() {
	if d.Dial == nil {
		d.Dial = dial
	}
	if d.Now == nil {
		d.Now = time.Now
	}
	if d.Poll == 0 {
		d.Poll = defaultPoll
	}
	if d.ReachTimeout == 0 {
		d.ReachTimeout = ReachTimeout
	}
	if d.ReadyTimeout == 0 {
		d.ReadyTimeout = ReadyTimeout
	}
}

// dialAPIServer connects to the API server's port at address.
func dialAPIServer(ctx context.Context, address string) error {
	return dial(ctx, net.JoinHostPort(address, apiServerPort))
}

// dial connects to hostPort.
func dial(ctx context.Context, hostPort string) error {
	conn, err := (&net.Dialer{Timeout: dialTimeout}).DialContext(ctx, "tcp", hostPort)
	if err != nil {
		return err
	}
	return conn.Close()
}

// Addresses runs the changes of the cluster address, one at a time, each holding the shared admission of the long
// operations from its start to its end. Its progress is in status.cluster.addressChange, from which a restarted
// manager resumes it.
type Addresses struct {
	deps    AddressDeps
	mu      sync.Mutex
	running bool
	// stopped is closed once KeepResuming ends, at the end of this manager's leadership; a change stops at its
	// recorded step then.
	stopped chan struct{}
}

// NewAddresses returns Addresses on deps.
func NewAddresses(deps AddressDeps) *Addresses {
	deps.defaults()
	return &Addresses{deps: deps, stopped: make(chan struct{})}
}

func (j *Addresses) begin() bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.running {
		return false
	}
	j.running = true
	return true
}

func (j *Addresses) end() {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.running = false
}

func (j *Addresses) busy() bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.running
}

// Start records a change to address, started by user, and runs it in the background, which sets the cluster address
// of the spec and changes the cluster to it. It refuses with an *Error before setup is complete, while another long
// operation or address change runs, and for a virtual or console address that is a node's own or outside a voting
// node's segment.
func (j *Addresses) Start(ctx context.Context, address v1alpha1.ClusterAddress, user string) error {
	if !j.begin() {
		return &Error{Reason: ReasonAddressChanging}
	}
	release, err := j.deps.Admission.Hold()
	if err != nil {
		j.end()
		return &Error{Reason: ReasonBusy, err: err}
	}
	change, err := j.admit(ctx, address, user)
	if err != nil {
		release()
		j.end()
		return err
	}
	j.deps.Log.Info("cluster address change started", "virtual", address.Virtual, "console", address.Console, "external", address.External)
	j.start(ctx, change, release)
	return nil
}

// start runs change in the background in ctx without its end, which a request's end must not cut off, until the
// manager stops leading.
func (j *Addresses) start(ctx context.Context, change *v1alpha1.AddressChange, release func()) {
	jobCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	go func() {
		select {
		case <-j.stopped:
			cancel()
		case <-jobCtx.Done():
		}
	}()
	go func() {
		defer cancel()
		j.run(jobCtx, change, release)
	}()
}

// admit refuses a change to address that may not start now, and records it in the status; run sets the spec.
func (j *Addresses) admit(ctx context.Context, address v1alpha1.ClusterAddress, user string) (*v1alpha1.AddressChange, error) {
	a, err := j.appliance(ctx)
	if err != nil {
		return nil, err
	}
	switch {
	case a.Status.Setup != v1alpha1.SetupComplete:
		return nil, &Error{Reason: ReasonNotBootstrapped}
	case a.Status.Restore.Unsettled() || a.Status.Update.Unfinished():
		return nil, &Error{Reason: ReasonBusy}
	case a.Status.Cluster != nil && a.Status.Cluster.AddressChange.Running():
		return nil, &Error{Reason: ReasonAddressChanging}
	case a.Status.Cluster != nil && a.Status.Cluster.Join.Running():
		return nil, &Error{Reason: ReasonJoining}
	}
	if err := j.checkAddresses(ctx, a, address); err != nil {
		return nil, err
	}
	change := &v1alpha1.AddressChange{
		Address: address, Previous: a.Spec.Cluster.Address, Step: v1alpha1.AddressStepAnnounce,
		StartedAt: metav1.NewTime(j.deps.Now()), StartedBy: user,
	}
	return change, j.record(ctx, change)
}

// Resume resumes the change a restart cut off at the step its status records, taking the shared admission again.
// Without such a change, or while this manager runs one, it does nothing.
func (j *Addresses) Resume(ctx context.Context) error {
	if !j.begin() {
		return nil
	}
	a, err := j.appliance(ctx)
	if err != nil || a.Status.Cluster == nil || !a.Status.Cluster.AddressChange.Running() {
		j.end()
		return client.IgnoreNotFound(err)
	}
	release, err := j.deps.Admission.Hold()
	if err != nil {
		j.end()
		return &Error{Reason: ReasonBusy, err: err}
	}
	change := a.Status.Cluster.AddressChange.DeepCopy()
	j.deps.Log.Info("cluster address change resumed", "step", change.Step)
	j.start(ctx, change, release)
	return nil
}

// KeepResuming resumes a change left unfinished and reports the nodes that hold the virtual and the console address
// every poll interval until ctx ends, the end of this manager's leadership, which stops a change at its recorded
// step. It runs once.
func (j *Addresses) KeepResuming(ctx context.Context) error {
	for {
		if err := j.Resume(ctx); err != nil {
			j.deps.Log.Warn("could not resume the cluster address change", "reason", Reason(err), "error", err)
		}
		if err := j.observeHolder(ctx); err != nil {
			j.deps.Log.Warn("could not report the holders of the cluster address", "error", err)
		}
		select {
		case <-ctx.Done():
			close(j.stopped)
			return nil
		case <-time.After(j.deps.Poll):
		}
	}
}

// step is a step of a change and what it does on the latest Appliance for the address the change sets.
type step struct {
	name string
	do   func(context.Context, *v1alpha1.Appliance, v1alpha1.ClusterAddress) error
}

// steps are the steps of a change in the order they run.
func (j *Addresses) steps() []step {
	return []step{
		{v1alpha1.AddressStepAnnounce, j.announce},
		{v1alpha1.AddressStepReachable, j.reachable},
		{v1alpha1.AddressStepEndpoint, j.setEndpoint},
		{v1alpha1.AddressStepReady, j.ready},
	}
}

// run sets the cluster address of the spec to that of change, then runs the steps of change from its recorded one,
// recording each before it starts, and releases the admission at its end. Setting the spec here, after the change is
// recorded, lets a change cut off before the spec was set resume. A step cut off by the end of ctx is left for Resume;
// a failing step ends the change with its reason.
func (j *Addresses) run(ctx context.Context, change *v1alpha1.AddressChange, release func()) {
	defer j.end()
	defer release()
	if err := j.setAddress(ctx, change.Address); err != nil {
		j.stop(ctx, change, err)
		return
	}
	steps := j.steps()
	start := slices.IndexFunc(steps, func(s step) bool { return s.name == change.Step })
	for i := max(start, 0); start >= 0 && i < len(steps); i++ {
		change.Step = steps[i].name
		err := j.record(ctx, change)
		if err == nil {
			err = j.runStep(ctx, steps[i].do, change.Address)
		}
		if err != nil {
			j.stop(ctx, change, err)
			return
		}
	}
	change.Step = v1alpha1.AddressStepDone
	if err := j.record(ctx, change); err != nil {
		j.deps.Log.Warn("the cluster address change ended, but its status could not be written; it resumes", "error", err)
		return
	}
	j.deps.Log.Info("cluster address changed", "virtual", change.Address.Virtual, "console", change.Address.Console, "external", change.Address.External)
}

// setAddress sets the cluster address of the spec to address unless it is set already.
func (j *Addresses) setAddress(ctx context.Context, address v1alpha1.ClusterAddress) error {
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		a, err := j.appliance(ctx)
		if err != nil || a.Spec.Cluster.Address == address {
			return err
		}
		a.Spec.Cluster.Address = address
		return j.deps.Client.Update(ctx, a, client.FieldOwner(kube.ManagerFieldManager))
	})
	if err != nil {
		return fmt.Errorf("set the cluster address: %w", err)
	}
	return nil
}

// runStep runs do on the latest Appliance.
func (j *Addresses) runStep(ctx context.Context, do func(context.Context, *v1alpha1.Appliance, v1alpha1.ClusterAddress) error, address v1alpha1.ClusterAddress) error {
	a, err := j.appliance(ctx)
	if err != nil {
		return err
	}
	return do(ctx, a, address)
}

// stop records the failure err of change, unless the end of ctx cut the step off. A change failing before its
// endpoint step, which the nodes never applied, first sets the spec back to the previous cluster address; a
// restart before the failure is recorded resumes the change.
func (j *Addresses) stop(ctx context.Context, change *v1alpha1.AddressChange, err error) {
	if ctx.Err() != nil {
		j.deps.Log.Warn("cluster address change interrupted; it resumes from its recorded step", "step", change.Step, "error", err)
		return
	}
	j.deps.Log.Error("cluster address change failed", "step", change.Step, "reason", Reason(err), "error", err)
	if change.Step == v1alpha1.AddressStepAnnounce || change.Step == v1alpha1.AddressStepReachable {
		if err := j.setAddress(ctx, change.Previous); err != nil {
			j.deps.Log.Warn("could not restore the previous cluster address", "error", err)
		}
	}
	change.Failure = Reason(err)
	if err := j.record(ctx, change); err != nil {
		j.deps.Log.Warn("could not record the failed cluster address change", "error", err)
	}
}

// announced is an address, the namespace of the Service whose announcement Lease names its holder, and the port it
// answers on.
type announced struct {
	address, namespace, port string
}

// reachable waits until a virtual address is announced and answers on the API server's port, and its console address
// on the console's.
func (j *Addresses) reachable(ctx context.Context, a *v1alpha1.Appliance, address v1alpha1.ClusterAddress) error {
	if address.Virtual == "" {
		return nil
	}
	targets := []announced{
		{address.Virtual, apiServerNamespace, apiServerPort}, {address.Console, consoleService.namespace, consolePort},
	}
	var last error
	err := j.poll(ctx, j.deps.ReachTimeout, func(ctx context.Context) bool {
		last = nil
		for _, t := range targets {
			if last = j.answers(ctx, a, t); last != nil {
				return false
			}
		}
		return true
	})
	if err != nil {
		return &Error{Reason: ReasonUnreachable, err: errors.Join(err, last)}
	}
	return j.observeHolder(ctx)
}

// answers checks that a node announces t and that t answers on its port.
func (j *Addresses) answers(ctx context.Context, a *v1alpha1.Appliance, t announced) error {
	holder, err := j.leaseHolder(ctx, a, t.namespace)
	if err == nil && holder == "" {
		err = fmt.Errorf("no node announces %s", t.address)
	}
	if err == nil {
		err = j.deps.Dial(ctx, net.JoinHostPort(t.address, t.port))
	}
	return err
}

// ready marks the add-ons and the platform for the Appliance reconciler to report again and waits until they are
// ready.
func (j *Addresses) ready(ctx context.Context, a *v1alpha1.Appliance, _ v1alpha1.ClusterAddress) error {
	types := []string{v1alpha1.ConditionAddonsReady}
	if a.Spec.Platform != nil {
		types = append(types, v1alpha1.ConditionPlatformReady)
	}
	err := j.updateStatus(ctx, func(s *v1alpha1.ApplianceStatus) {
		for _, t := range types {
			meta.SetStatusCondition(&s.Conditions, metav1.Condition{
				Type: t, Status: metav1.ConditionUnknown, Reason: "Rechecking", Message: "the API servers restarted",
			})
		}
	})
	if err != nil {
		return err
	}
	err = j.poll(ctx, j.deps.ReadyTimeout, func(ctx context.Context) bool {
		a, err := j.appliance(ctx)
		return err == nil && !slices.ContainsFunc(types, func(t string) bool { return !meta.IsStatusConditionTrue(a.Status.Conditions, t) })
	})
	if err != nil {
		return &Error{Reason: ReasonNotReady, err: err}
	}
	return nil
}

func (j *Addresses) poll(ctx context.Context, timeout time.Duration, done func(context.Context) bool) error {
	return poll(ctx, j.deps.Poll, timeout, done)
}

// poll calls done every interval until it reports true, for at most timeout.
func poll(ctx context.Context, every, timeout time.Duration, done func(context.Context) bool) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	for !done(ctx) {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(every):
		}
	}
	return nil
}

// leaseValid reports whether lease is held and renewed within its duration at now.
func leaseValid(lease *coordinationv1.Lease, now time.Time) bool {
	s := lease.Spec
	if s.HolderIdentity == nil || *s.HolderIdentity == "" || s.RenewTime == nil || s.LeaseDurationSeconds == nil {
		return false
	}
	return now.Before(s.RenewTime.Add(time.Duration(*s.LeaseDurationSeconds) * time.Second))
}

// holders returns the host names of the nodes that announce the virtual and the console address of a, each "" while
// none does or a has no such address.
func (j *Addresses) holders(ctx context.Context, a *v1alpha1.Appliance) (virtual, console string, err error) {
	if a.Spec.Cluster.Address.Virtual == "" {
		return "", "", nil
	}
	if virtual, err = j.leaseHolder(ctx, a, apiServerNamespace); err != nil || a.Spec.Cluster.Address.Console == "" {
		return virtual, "", err
	}
	console, err = j.leaseHolder(ctx, a, consoleService.namespace)
	return virtual, console, err
}

// leaseHolder returns the host name of the node that holds the announcement Lease of the Service in namespace, or ""
// while none does.
func (j *Addresses) leaseHolder(ctx context.Context, a *v1alpha1.Appliance, namespace string) (string, error) {
	lease := &coordinationv1.Lease{}
	err := j.deps.Client.Get(ctx, client.ObjectKey{Namespace: apiServerNamespace, Name: announcementLease(namespace)}, lease)
	switch {
	case apierrors.IsNotFound(err):
		return "", nil
	case err != nil:
		return "", fmt.Errorf("read the announcement lease: %w", err)
	case !leaseValid(lease, j.deps.Now()):
		return "", nil
	}
	nodes := &corev1.NodeList{}
	if err := j.deps.Client.List(ctx, nodes); err != nil {
		return "", fmt.Errorf("list the nodes: %w", err)
	}
	name := *lease.Spec.HolderIdentity
	for _, entry := range a.Spec.Cluster.Nodes {
		if kn := peer.KubeNode(nodes.Items, entry); kn != nil && kn.Name == name {
			return entry.HostName, nil
		}
	}
	return name, nil
}

// observeHolder reports the nodes that hold the virtual and the console address in status.cluster.addressHolder and
// consoleAddressHolder.
func (j *Addresses) observeHolder(ctx context.Context) error {
	a, err := j.appliance(ctx)
	if err != nil {
		return client.IgnoreNotFound(err)
	}
	holder, console, err := j.holders(ctx, a)
	if err != nil {
		return err
	}
	st := a.Status.Cluster
	if st != nil && st.AddressHolder == holder && st.ConsoleAddressHolder == console || st == nil && holder == "" && console == "" {
		return nil
	}
	return j.updateStatus(ctx, func(s *v1alpha1.ApplianceStatus) {
		clusterStatus(s).AddressHolder = holder
		clusterStatus(s).ConsoleAddressHolder = console
	})
}

// record writes change to status.cluster.addressChange.
func (j *Addresses) record(ctx context.Context, change *v1alpha1.AddressChange) error {
	c := change.DeepCopy()
	return j.updateStatus(ctx, func(s *v1alpha1.ApplianceStatus) { clusterStatus(s).AddressChange = c })
}

// clusterStatus returns the cluster status of s, set first when it is unset.
func clusterStatus(s *v1alpha1.ApplianceStatus) *v1alpha1.ClusterStatus {
	if s.Cluster == nil {
		s.Cluster = &v1alpha1.ClusterStatus{}
	}
	return s.Cluster
}

func (j *Addresses) updateStatus(ctx context.Context, change func(*v1alpha1.ApplianceStatus)) error {
	return updateStatus(ctx, j.deps.Client, change)
}

// updateStatus applies change to the status of the latest Appliance read with c, trying again on a conflict, so that
// the other writers of the status keep theirs.
func updateStatus(ctx context.Context, c client.Client, change func(*v1alpha1.ApplianceStatus)) error {
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		a, err := appliance(ctx, c)
		if err != nil {
			return err
		}
		change(&a.Status)
		return c.Status().Update(ctx, a, client.FieldOwner(kube.ManagerFieldManager))
	})
	if err != nil {
		return fmt.Errorf("update the cluster status: %w", err)
	}
	return nil
}

func (j *Addresses) appliance(ctx context.Context) (*v1alpha1.Appliance, error) {
	return appliance(ctx, j.deps.Client)
}

func appliance(ctx context.Context, c client.Reader) (*v1alpha1.Appliance, error) {
	a := &v1alpha1.Appliance{}
	if err := c.Get(ctx, client.ObjectKey{Name: v1alpha1.ApplianceName}, a); err != nil {
		return nil, fmt.Errorf("read the Appliance: %w", err)
	}
	return a, nil
}

// takenAddresses returns the static addresses of a's cluster nodes and the internal addresses of the live Kubernetes
// nodes, which include those of nodes on DHCP.
func takenAddresses(a *v1alpha1.Appliance, live []corev1.Node) []netip.Addr {
	taken := nodeAddresses(a)
	for i := range live {
		if addr, ok := certs.InternalAddress(&live[i]); ok {
			taken = append(taken, addr)
		}
	}
	return taken
}

// nodeAddresses returns the addresses of the entries of a's cluster nodes that have a static one.
func nodeAddresses(a *v1alpha1.Appliance) []netip.Addr {
	var addrs []netip.Addr
	for _, n := range a.Spec.Cluster.Nodes {
		if p, err := netip.ParsePrefix(n.Address); err == nil {
			addrs = append(addrs, p.Addr())
		}
	}
	return addrs
}
