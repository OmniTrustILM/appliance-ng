package cluster

import (
	"context"
	"fmt"
	"log/slog"
	"net/netip"
	"slices"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/OmniTrustILM/appliance-ng/api/v1alpha1"
	"github.com/OmniTrustILM/appliance-ng/internal/audit"
	"github.com/OmniTrustILM/appliance-ng/internal/cbom"
	"github.com/OmniTrustILM/appliance-ng/internal/certs"
	"github.com/OmniTrustILM/appliance-ng/internal/hsm"
	"github.com/OmniTrustILM/appliance-ng/internal/kube"
	"github.com/OmniTrustILM/appliance-ng/internal/peer"
	"github.com/OmniTrustILM/appliance-ng/internal/platform"
	"github.com/OmniTrustILM/appliance-ng/internal/recovery"
	"github.com/OmniTrustILM/appliance-ng/internal/talos"
)

// Reasons a node action is refused or fails.
const (
	// ReasonActing is an action on a node that runs.
	ReasonActing        = "nodeAction"
	ReasonUnknownNode   = "unknownNode"
	ReasonUnknownAction = "unknownAction"
	// ReasonTalosUnavailable is a Talos API that could not be reached to read the etcd members.
	ReasonTalosUnavailable = "talosUnavailable"
	// ReasonDatabaseOnNode is a removal or replacement of the node that holds the only database instance, which a drain
	// cannot move and a replacement would lose.
	ReasonDatabaseOnNode = "databaseOnNode"
	// ReasonCBOMStoreOnNode is a removal or replacement of the node that holds the running on-appliance CBOM store's
	// volume, which stays bound to it and which the appliance cannot move.
	ReasonCBOMStoreOnNode = "cbomStoreOnNode"
	// ReasonHsmKeyDataOnNode is a removal or replacement of the node that holds the key data volume of an nShield HSM
	// profile, which stays bound to it and whose key blobs backups do not include.
	ReasonHsmKeyDataOnNode = "hsmKeyDataOnNode"
	// ReasonNodeUp is a replacement of a node that is ready, which is removed instead, or the removal of a ready
	// Kubernetes node that is no node of the cluster.
	ReasonNodeUp = "nodeUp"
	// ReasonSwitchoverFailed is a database primary that did not move to a replica on another node in time.
	ReasonSwitchoverFailed = "switchoverFailed"
	// ReasonDrainTimedOut is a node whose pods were not all evicted within DrainTimeout, such as one a disruption
	// budget keeps; the node stays cordoned.
	ReasonDrainTimedOut = "drainTimedOut"
	// ReasonResetFailed is a node that could not be reset; it stays a Kubernetes node and an entry of the spec.
	ReasonResetFailed = "resetFailed"
	// ReasonCopiesFailed is a node whose platform copies could not be moved away.
	ReasonCopiesFailed = "copiesFailed"
	// ReasonReplacing is an action started after a voting node was replaced and before its replacement joined: the
	// platform keeps the replaced node's sizing until then.
	ReasonReplacing = "replacementPending"
)

// AuditNodeAction is the audit action of a node action that ended or failed.
const AuditNodeAction = "node-action"

// DrainTimeout bounds the switchover of the database primary and the eviction of a node's pods.
const DrainTimeout = 10 * time.Minute

// PlatformCopies are the platform's copies of data on the voting nodes.
type PlatformCopies interface {
	// RemoveCopies deletes the copies on the node with host name node, which the platform's operators make again on
	// another voting node.
	RemoveCopies(ctx context.Context, node string) error
	// Shrink lowers the platform to fewer than three voting nodes, those with host names staying, as the voting node
	// with host name node leaves.
	Shrink(ctx context.Context, node string, staying []string) error
}

// ActionDeps is what Actions need. Left unset, ClosePeer does nothing, and Now, Poll and the time-outs take time.Now
// and the defaults.
type ActionDeps struct {
	// Client reads and writes the Appliance, the nodes, the pods and the database cluster, past the cache.
	Client    client.Client
	Admission Admission
	// Nodes returns the Talos API of every node, fenced by the leadership.
	Nodes  func(ctx context.Context) (talos.Cluster, error)
	Copies PlatformCopies
	// Announce refreshes the announcement of the virtual address for the voting nodes' links.
	Announce func(ctx context.Context) error
	// ClosePeer closes the kept-alive connections between this manager and the manager at addr.
	ClosePeer func(addr netip.Addr)
	Audit     AuditWriter
	// Self is the name of the Kubernetes node this manager runs on.
	Self string
	// HandsOver reports whether this manager gives up its leadership, as its node is in maintenance, another voting
	// node's manager can lead and no voting node lacks the leader's files; nil never does.
	HandsOver func(ctx context.Context) bool
	// CouldHandOver reports whether this manager could give up its leadership, whatever the copies of its files; nil
	// never could.
	CouldHandOver func(ctx context.Context) bool
	// HandOverAnyway makes HandsOver leave the copies of the leader's files out while the node is in maintenance.
	HandOverAnyway func()
	Log            *slog.Logger
	Now            func() time.Time
	Poll           time.Duration
	DrainTimeout   time.Duration
	ReadyTimeout   time.Duration
	// HandOverTimeout bounds the wait for the copies of the leader's files before it hands over anyway.
	HandOverTimeout time.Duration
}

func (d *ActionDeps) defaults() {
	if d.ClosePeer == nil {
		d.ClosePeer = func(netip.Addr) {
			// Without kept-alive peer connections there is nothing to close.
		}
	}
	if d.Now == nil {
		d.Now = time.Now
	}
	if d.Poll == 0 {
		d.Poll = defaultPoll
	}
	if d.DrainTimeout == 0 {
		d.DrainTimeout = DrainTimeout
	}
	if d.ReadyTimeout == 0 {
		d.ReadyTimeout = ReadyTimeout
	}
	if d.HandOverTimeout == 0 {
		d.HandOverTimeout = CopiesTimeout
	}
}

// Actions runs the actions on nodes and on the whole cluster, one at a time, each holding the shared admission of the
// long operations from its start to its end. Its progress is in status.cluster.action, from which the next leader
// resumes it.
type Actions struct {
	job
	deps ActionDeps
}

// NewActions returns Actions on deps.
func NewActions(deps ActionDeps) *Actions {
	deps.defaults()
	return &Actions{job: newJob(), deps: deps}
}

// nodeActions are the actions Start takes.
var nodeActions = []string{
	v1alpha1.NodeActionDrain, v1alpha1.NodeActionUndrain, v1alpha1.NodeActionReboot, v1alpha1.NodeActionShutdown,
	v1alpha1.NodeActionRemove, v1alpha1.NodeActionReplace, v1alpha1.NodeActionShutdownCluster,
}

// Start runs action on the node with host name node, or on the whole cluster, started by user, in the background. It
// refuses with an *Error before setup is complete, while another long operation, address change, addition of nodes or
// action runs, while a replaced voting node's replacement has not joined, for a node the cluster does not have, and for
// an action that would take the etcd members below their majority.
func (j *Actions) Start(ctx context.Context, action, node, user string) error {
	if !j.begin() {
		return &Error{Reason: ReasonActing}
	}
	release, err := j.deps.Admission.Hold()
	if err != nil {
		j.end()
		return &Error{Reason: ReasonBusy, err: err}
	}
	act, err := j.admit(ctx, action, node, user)
	if err != nil {
		release()
		j.end()
		return err
	}
	j.deps.Log.Info("node action started", "action", act.Action, "node", act.Node)
	j.background(ctx, func(ctx context.Context) { j.run(ctx, act, release) })
	return nil
}

// admit refuses an action that may not start now and records it in the status.
func (j *Actions) admit(ctx context.Context, action, name, user string) (*v1alpha1.NodeAction, error) {
	if !slices.Contains(nodeActions, action) {
		return nil, &Error{Reason: ReasonUnknownAction}
	}
	a, err := appliance(ctx, j.deps.Client)
	if err != nil {
		return nil, err
	}
	if err := idle(a); err != nil {
		return nil, err
	}
	if err := j.awaitReplacement(ctx, a, action, name); err != nil {
		return nil, err
	}
	act := &v1alpha1.NodeAction{Action: action, StartedAt: metav1.NewTime(j.deps.Now()), StartedBy: user}
	if action != v1alpha1.NodeActionShutdownCluster {
		if err := j.target(ctx, a, act, name); err != nil {
			return nil, err
		}
	}
	act.Step = j.steps(act)[0].name
	if step := failedLeaving(a, act); step != "" {
		act.Step = step
	}
	return act, j.record(ctx, act)
}

// failedLeaving returns the step at which the latest action, a removal of act's node too, failed after the platform
// was sized without the node, empty for another. A retry goes on from there: the node is drained and the platform
// keeps the sizing without it.
func failedLeaving(a *v1alpha1.Appliance, act *v1alpha1.NodeAction) string {
	if a.Status.Cluster == nil || act.Action != v1alpha1.NodeActionRemove || act.Stray {
		return ""
	}
	last := a.Status.Cluster.Action
	if last == nil || last.Failure == "" || last.Action != act.Action || last.Node != act.Node || !slices.Contains(leavingSteps, last.Step) {
		return ""
	}
	return last.Step
}

// awaitReplacement refuses an action while a replaced voting node's replacement has not joined. The removal or
// replacement of an etcd member or Kubernetes node that is no node of the cluster goes on: it clears the replacement's
// own join when that stalled.
func (j *Actions) awaitReplacement(ctx context.Context, a *v1alpha1.Appliance, action, name string) error {
	if !replaced(a) {
		return nil
	}
	if action == v1alpha1.NodeActionRemove || action == v1alpha1.NodeActionReplace {
		live, err := kubeNodes(ctx, j.deps.Client)
		if err != nil || entryNamed(a, live, name) == nil {
			return err
		}
	}
	return &Error{Reason: ReasonReplacing, Node: a.Status.Cluster.Replacing}
}

// target sets the node named name in act, an entry of a or a stray etcd member or Kubernetes node without one, and
// refuses an action that may not run on it. An undrain reads no etcd member.
func (j *Actions) target(ctx context.Context, a *v1alpha1.Appliance, act *v1alpha1.NodeAction, name string) error {
	live, err := kubeNodes(ctx, j.deps.Client)
	if err != nil {
		return err
	}
	entry := entryNamed(a, live, name)
	removes := act.Action == v1alpha1.NodeActionRemove || act.Action == v1alpha1.NodeActionReplace
	if entry == nil && !removes {
		return &Error{Reason: ReasonUnknownNode, Node: name}
	}
	if entry != nil {
		setEntry(a, act, entry)
		if act.Action == v1alpha1.NodeActionUndrain {
			return nil
		}
	}
	members, err := j.members(ctx)
	if err != nil {
		return &Error{Reason: ReasonTalosUnavailable, Node: name, err: err}
	}
	if entry == nil {
		if err := strayTarget(a, live, members, act, name); err != nil {
			return err
		}
	}
	if err := checkTarget(a, live, members, act); err != nil {
		return err
	}
	if err := j.checkDatabase(ctx, live, act); err != nil {
		return err
	}
	if err := j.checkStore(ctx, a, live, act); err != nil {
		return err
	}
	return j.checkKeyData(ctx, a, live, act)
}

// entryNamed returns the entry of a that name names: its host name, the host name's first label, or a Kubernetes node
// of the entry. Nil when none does.
func entryNamed(a *v1alpha1.Appliance, live []corev1.Node, name string) *v1alpha1.ClusterNode {
	if entry := a.Spec.NodeNamed(name); entry != nil {
		return entry
	}
	for i := range a.Spec.Cluster.Nodes {
		if firstLabel(a.Spec.Cluster.Nodes[i].HostName) == name {
			return &a.Spec.Cluster.Nodes[i]
		}
	}
	if i := slices.IndexFunc(live, func(n corev1.Node) bool { return n.Name == name }); i >= 0 {
		return peer.NodeEntry(a, &live[i])
	}
	return nil
}

// setEntry sets the node of entry in act. A voting node is drained before a reboot or shutdown unless it is in
// maintenance or the only voting node, which has nowhere to drain the platform to.
func setEntry(a *v1alpha1.Appliance, act *v1alpha1.NodeAction, entry *v1alpha1.ClusterNode) {
	act.Node, act.Address, act.Gateway, act.Tags = entry.HostName, entry.Address, entry.Gateway, entry.Tags
	act.Role = v1alpha1.NodeRoleWorker
	if entry.Voting() {
		act.Role = v1alpha1.NodeRoleVoting
	}
	act.Drains = entry.Voting() && !entry.Maintenance && !soleVoter(a, act)
}

// soleVoter reports whether act reboots or shuts down the only voting node, which goes as on a one-node cluster:
// without a drain and without the majority rule.
func soleVoter(a *v1alpha1.Appliance, act *v1alpha1.NodeAction) bool {
	powers := act.Action == v1alpha1.NodeActionReboot || act.Action == v1alpha1.NodeActionShutdown
	return powers && act.Role == v1alpha1.NodeRoleVoting && votingCount(a) == 1
}

// strayTarget sets in act the etcd member or Kubernetes node name that is no entry of the spec, which only a removal
// or a replacement takes. A name whose Kubernetes node or etcd member is that of an entry, as its first label matches,
// names no stray.
func strayTarget(a *v1alpha1.Appliance, live []corev1.Node, members []talos.EtcdMember, act *v1alpha1.NodeAction, name string) error {
	kn := peer.KubeNode(live, v1alpha1.ClusterNode{HostName: name})
	member := MemberOf(members, name)
	if (member == nil && kn == nil) || (kn != nil && peer.NodeEntry(a, kn) != nil) || (member != nil && memberOfEntry(a, member)) {
		return &Error{Reason: ReasonUnknownNode, Node: name}
	}
	act.Node, act.Stray, act.Role = name, true, v1alpha1.NodeRoleWorker
	if member != nil {
		act.Role = v1alpha1.NodeRoleVoting
	}
	return nil
}

// memberOfEntry reports whether m is the etcd member of an entry of a.
func memberOfEntry(a *v1alpha1.Appliance, m *talos.EtcdMember) bool {
	return slices.ContainsFunc(a.Spec.Cluster.Nodes, func(n v1alpha1.ClusterNode) bool { return sameHost(m.HostName, n.HostName) })
}

// checkTarget refuses the replacement of a node that is ready or whose etcd member is healthy, the removal of a stray
// Kubernetes node that is ready, which goes without reaching it, and an action that would take the etcd members below
// their majority. A healthy stray etcd member, which counts as down for the majority, may be removed.
func checkTarget(a *v1alpha1.Appliance, live []corev1.Node, members []talos.EtcdMember, act *v1alpha1.NodeAction) error {
	switch {
	case act.Action == v1alpha1.NodeActionReplace && nodeUp(live, members, act), act.Stray && kubeUp(live, act):
		return &Error{Reason: ReasonNodeUp, Node: act.Node}
	case soleVoter(a, act):
		return nil
	}
	return Majority(members, change(a, act))
}

// nodeUp reports whether act's node runs: its Kubernetes node is ready or its etcd member healthy.
func nodeUp(live []corev1.Node, members []talos.EtcdMember, act *v1alpha1.NodeAction) bool {
	m := MemberOf(members, act.Node)
	return kubeUp(live, act) || (m != nil && m.Healthy)
}

// kubeUp reports whether act's Kubernetes node is ready.
func kubeUp(live []corev1.Node, act *v1alpha1.NodeAction) bool {
	kn := peer.KubeNode(live, v1alpha1.ClusterNode{HostName: act.Node, Address: act.Address})
	return kn != nil && nodeReady(kn)
}

// checkDatabase refuses the removal or replacement of the node that holds the only database instance: a drain could
// not move it, and deleting its claim would leave an empty database. Fewer than three voting nodes run a single
// instance; at three a removal shrinks the platform first.
func (j *Actions) checkDatabase(ctx context.Context, live []corev1.Node, act *v1alpha1.NodeAction) error {
	if act.Action != v1alpha1.NodeActionRemove && act.Action != v1alpha1.NodeActionReplace {
		return nil
	}
	names := targetNames(live, act)
	instances, err := j.databaseInstances(ctx)
	if err != nil || len(instances) != 1 {
		return err
	}
	// An instance recreated after its node went waits, unscheduled, for its claim bound to that node.
	claim := &corev1.PersistentVolumeClaim{}
	err = j.deps.Client.Get(ctx, client.ObjectKey{Namespace: platform.Namespace, Name: instances[0].Name}, claim)
	if client.IgnoreNotFound(err) != nil {
		return fmt.Errorf("read the claim of database instance %s: %w", instances[0].Name, err)
	}
	if slices.Contains(names, instances[0].Spec.NodeName) || slices.Contains(names, claim.Annotations[SelectedNodeAnnotation]) {
		return &Error{Reason: ReasonDatabaseOnNode, Node: act.Node}
	}
	return nil
}

// checkStore refuses the removal or replacement of the node the volume of the running on-appliance CBOM store is bound
// to: the volume stays bound to the node, and the store's objects would be lost with it.
func (j *Actions) checkStore(ctx context.Context, a *v1alpha1.Appliance, live []corev1.Node, act *v1alpha1.NodeAction) error {
	if act.Action != v1alpha1.NodeActionRemove && act.Action != v1alpha1.NodeActionReplace {
		return nil
	}
	runs, err := cbom.StoreRuns(ctx, j.deps.Client, a.Spec.Platform)
	if err != nil || !runs {
		return err
	}
	claim := &corev1.PersistentVolumeClaim{}
	err = j.deps.Client.Get(ctx, client.ObjectKey{Namespace: cbom.Namespace, Name: cbom.StoreClaim}, claim)
	if err != nil {
		return client.IgnoreNotFound(err)
	}
	node := claim.Annotations[SelectedNodeAnnotation]
	if claim.Status.Phase == corev1.ClaimBound && node != "" && slices.Contains(targetNames(live, act), node) {
		return &Error{Reason: ReasonCBOMStoreOnNode, Node: act.Node}
	}
	return nil
}

// checkKeyData refuses the removal or replacement of the node the key data claim of an nShield HSM profile is bound to:
// the claim stays bound to the node, and its key blobs, which backups do not include, would be lost with it. Once the
// profile is removed its claim no longer holds the node.
func (j *Actions) checkKeyData(ctx context.Context, a *v1alpha1.Appliance, live []corev1.Node, act *v1alpha1.NodeAction) error {
	if act.Action != v1alpha1.NodeActionRemove && act.Action != v1alpha1.NodeActionReplace {
		return nil
	}
	names := targetNames(live, act)
	for _, p := range a.Spec.Hsm {
		if p.Vendor != v1alpha1.HsmVendorNShield {
			continue
		}
		claim := &corev1.PersistentVolumeClaim{}
		err := j.deps.Client.Get(ctx, client.ObjectKey{Namespace: hsm.Namespace, Name: hsm.KeyDataName(p.Name)}, claim)
		if client.IgnoreNotFound(err) != nil {
			return fmt.Errorf("read the key data claim of hsm profile %s: %w", p.Name, err)
		}
		node := claim.Annotations[SelectedNodeAnnotation]
		if claim.Status.Phase == corev1.ClaimBound && node != "" && slices.Contains(names, node) {
			return &Error{Reason: ReasonHsmKeyDataOnNode, Node: act.Node}
		}
	}
	return nil
}

// targetNames are the names a pod or claim may give act's node: its host name, the host name's first label and its
// Kubernetes node's name. A dead node's Kubernetes node may be gone; its pods and claims still name it.
func targetNames(live []corev1.Node, act *v1alpha1.NodeAction) []string {
	names := []string{act.Node, firstLabel(act.Node)}
	if kn := peer.KubeNode(live, v1alpha1.ClusterNode{HostName: act.Node, Address: act.Address}); kn != nil {
		names = append(names, kn.Name)
	}
	return names
}

// change is the change act makes to its node, with the other voting nodes of a in maintenance out of service.
func change(a *v1alpha1.Appliance, act *v1alpha1.NodeAction) NodeChange {
	c := NodeChange{Node: act.Node, Leaves: act.Action == v1alpha1.NodeActionRemove || act.Action == v1alpha1.NodeActionReplace}
	for _, n := range a.Spec.Cluster.Nodes {
		if !n.Voting() {
			continue
		}
		c.Voting = append(c.Voting, n.HostName)
		if n.Maintenance && n.HostName != act.Node {
			c.Out = append(c.Out, n.HostName)
		}
	}
	return c
}

// keepsMajority refuses to go on with act once the etcd members would be left below their majority, as another node
// went down since the action started.
func (j *Actions) keepsMajority(ctx context.Context, act *v1alpha1.NodeAction) error {
	a, err := appliance(ctx, j.deps.Client)
	if err != nil || soleVoter(a, act) {
		return err
	}
	members, err := j.members(ctx)
	if err != nil {
		return err
	}
	return Majority(members, change(a, act))
}

// Resume resumes the action a leader change cut off at the step its status records, taking the shared admission
// again. Without such an action, or while this manager runs one, it does nothing.
func (j *Actions) Resume(ctx context.Context) error {
	return j.resume(ctx, j.deps.Admission, func(ctx context.Context) (func(func()), error) {
		a, err := appliance(ctx, j.deps.Client)
		if err != nil || a.Status.Cluster == nil || !a.Status.Cluster.Action.Running() {
			return nil, client.IgnoreNotFound(err)
		}
		act := a.Status.Cluster.Action.DeepCopy()
		return func(release func()) {
			j.deps.Log.Info("node action resumed", "action", act.Action, "node", act.Node, "step", act.Step)
			j.background(ctx, func(ctx context.Context) { j.run(ctx, act, release) })
		}, nil
	})
}

// KeepResuming resumes an action left unfinished every poll interval until ctx ends, the end of this manager's
// leadership, which stops an action at its recorded step. It runs once.
func (j *Actions) KeepResuming(ctx context.Context) error {
	for {
		if err := j.Resume(ctx); err != nil {
			j.deps.Log.Warn("could not resume the node action", "reason", Reason(err), "error", err)
		}
		select {
		case <-ctx.Done():
			close(j.stopped)
			return nil
		case <-time.After(j.deps.Poll):
		}
	}
}

// actionStep is a step of a node action and what it does.
type actionStep struct {
	name string
	do   func(context.Context, *v1alpha1.NodeAction) error
}

// steps are the steps of act in the order they run.
func (j *Actions) steps(act *v1alpha1.NodeAction) []actionStep {
	drain := []actionStep{
		{v1alpha1.ActionStepSwitchover, j.switchover}, {v1alpha1.ActionStepCordon, j.cordon}, {v1alpha1.ActionStepEvict, j.evict},
	}
	replace := []actionStep{
		{v1alpha1.ActionStepEtcd, j.etcd}, {v1alpha1.ActionStepNode, j.node}, {v1alpha1.ActionStepCopies, j.copies},
		{v1alpha1.ActionStepEntry, j.entry},
	}
	uncordon := actionStep{v1alpha1.ActionStepUncordon, j.uncordon}
	switch act.Action {
	case v1alpha1.NodeActionDrain:
		return drain
	case v1alpha1.NodeActionUndrain:
		return []actionStep{uncordon}
	case v1alpha1.NodeActionReboot:
		return drained(act, drain, actionStep{v1alpha1.ActionStepReboot, j.reboot}, uncordon)
	case v1alpha1.NodeActionShutdown:
		return drained(act, drain, actionStep{v1alpha1.ActionStepShutdown, j.shutdown})
	case v1alpha1.NodeActionRemove:
		if act.Stray {
			return replace
		}
		return append(drain, actionStep{v1alpha1.ActionStepCopies, j.copies}, actionStep{v1alpha1.ActionStepEtcd, j.etcd},
			actionStep{v1alpha1.ActionStepReset, j.reset}, actionStep{v1alpha1.ActionStepNode, j.node},
			actionStep{v1alpha1.ActionStepEntry, j.entry})
	case v1alpha1.NodeActionReplace:
		return replace
	}
	return []actionStep{{v1alpha1.ActionStepWorkers, j.workers}, {v1alpha1.ActionStepVoting, j.voting}}
}

// ownNodeSteps are the steps that take a node down; on this manager's own node they run on the next leader.
var ownNodeSteps = []string{
	v1alpha1.ActionStepCopies, v1alpha1.ActionStepEtcd, v1alpha1.ActionStepReset, v1alpha1.ActionStepReboot,
	v1alpha1.ActionStepShutdown,
}

// awaitHandOver waits, before a step that takes this manager's own node down, until the leadership passes to another
// manager, which resumes the action; the end of the leadership ends ctx. A manager that keeps leading, as no other
// manager can lead, goes on.
func (j *Actions) awaitHandOver(ctx context.Context, act *v1alpha1.NodeAction) error {
	if j.deps.HandsOver == nil {
		return nil
	}
	kn, err := j.kubeNode(ctx, act)
	if err != nil || kn == nil || kn.Name != j.deps.Self {
		return err
	}
	if err := j.awaitCopies(ctx, act); err != nil || !j.deps.HandsOver(ctx) {
		return err
	}
	j.deps.Log.Info("the action takes this manager's node down; another manager leads and resumes it", "action", act.Action, "node", act.Node)
	for j.deps.HandsOver(ctx) {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(j.deps.Poll):
		}
	}
	return nil
}

// awaitCopies waits, while another manager could lead but a voting node lacks some of the leader's files, until the
// copies caught up and this manager hands over. Past HandOverTimeout it hands over anyway.
func (j *Actions) awaitCopies(ctx context.Context, act *v1alpha1.NodeAction) error {
	could := func() bool { return j.deps.CouldHandOver != nil && j.deps.CouldHandOver(ctx) }
	if j.deps.HandsOver(ctx) || !could() {
		return nil
	}
	j.deps.Log.Info("waiting for the copies of the leader's files before another manager leads", "action", act.Action, "node", act.Node)
	deadline := j.deps.Now().Add(j.deps.HandOverTimeout)
	for !j.deps.HandsOver(ctx) && could() {
		if !j.deps.Now().Before(deadline) {
			j.deps.Log.Warn("the copies of the leader's files are still behind; another manager leads anyway", "action", act.Action, "node", act.Node)
			if j.deps.HandOverAnyway != nil {
				j.deps.HandOverAnyway()
			}
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(j.deps.Poll):
		}
	}
	return nil
}

// drained returns step and the steps after it, after the drain of the node when act drains it first.
func drained(act *v1alpha1.NodeAction, drain []actionStep, step actionStep, after ...actionStep) []actionStep {
	if !act.Drains {
		return []actionStep{step}
	}
	return append(append(drain, step), after...)
}

// run runs the steps of act from its recorded one, recording each before it starts, and releases the admission at its
// end. A failing step ends the action with its reason; one cut off by the end of ctx is left for Resume.
func (j *Actions) run(ctx context.Context, act *v1alpha1.NodeAction, release func()) {
	defer j.end()
	defer release()
	steps := j.steps(act)
	start := max(slices.IndexFunc(steps, func(s actionStep) bool { return s.name == act.Step }), 0)
	for _, s := range steps[start:] {
		act.Step = s.name
		j.deps.Log.Info("node action step", "action", act.Action, "node", act.Node, "step", s.name)
		err := j.record(ctx, act)
		if err == nil && slices.Contains(ownNodeSteps, s.name) {
			err = j.awaitHandOver(ctx, act)
		}
		if err == nil {
			err = s.do(ctx, act)
		}
		if err != nil {
			j.stop(ctx, act, err)
			return
		}
	}
	act.Step = v1alpha1.ActionStepDone
	if err := j.record(ctx, act); err != nil {
		j.deps.Log.Warn("the node action ended, but its status could not be written; it resumes", "action", act.Action, "node", act.Node, "error", err)
		return
	}
	j.deps.Log.Info("node action done", "action", act.Action, "node", act.Node)
	j.auditAction(act, "")
}

// stop records the failure err of act, unless the end of ctx cut the step off.
func (j *Actions) stop(ctx context.Context, act *v1alpha1.NodeAction, err error) {
	if ctx.Err() != nil {
		j.deps.Log.Warn("node action interrupted; it resumes from its recorded step", "action", act.Action, "node", act.Node, "step", act.Step, "error", err)
		return
	}
	j.deps.Log.Error("node action failed", "action", act.Action, "node", act.Node, "step", act.Step, "reason", Reason(err), "error", err)
	act.Failure = Reason(err)
	if err := j.record(ctx, act); err != nil {
		j.deps.Log.Warn("could not record the failed node action", "error", err)
	}
	j.auditAction(act, act.Failure)
}

// auditAction records that act ended, or failed for reason.
func (j *Actions) auditAction(act *v1alpha1.NodeAction, reason string) {
	e := audit.Entry{
		Time: j.deps.Now().UTC(), User: audit.SystemUser, Action: AuditNodeAction, Result: "success",
		Details: map[string]string{"action": act.Action, "node": act.Node},
	}
	if reason != "" {
		e.Result, e.Details["step"], e.Details["reason"] = "failure", act.Step, reason
	}
	if err := j.deps.Audit.Write(e); err != nil {
		j.deps.Log.Error("could not record the node action in the audit log", "action", act.Action, "node", act.Node, "error", err)
	}
}

// record writes act to status.cluster.action.
func (j *Actions) record(ctx context.Context, act *v1alpha1.NodeAction) error {
	c := act.DeepCopy()
	return updateStatus(ctx, j.deps.Client, func(s *v1alpha1.ApplianceStatus) { clusterStatus(s).Action = c })
}

// kubeNode returns the Kubernetes node of act's node, nil when it has none.
func (j *Actions) kubeNode(ctx context.Context, act *v1alpha1.NodeAction) (*corev1.Node, error) {
	live, err := kubeNodes(ctx, j.deps.Client)
	if err != nil {
		return nil, err
	}
	return peer.KubeNode(live, v1alpha1.ClusterNode{HostName: act.Node, Address: act.Address}), nil
}

func (j *Actions) members(ctx context.Context) ([]talos.EtcdMember, error) {
	nodes, err := j.deps.Nodes(ctx)
	if err != nil {
		return nil, err
	}
	return nodes.EtcdMembers(ctx)
}

// request records that the step of act requests call on the cluster, then calls it, once: a resumed step does not
// call it again. A failed call fails with reason.
func (j *Actions) request(ctx context.Context, act *v1alpha1.NodeAction, reason string, call func(talos.Cluster) error) error {
	if act.RequestedAt != nil {
		return nil
	}
	now := metav1.NewTime(j.deps.Now())
	act.RequestedAt = &now
	if err := j.record(ctx, act); err != nil {
		return err
	}
	nodes, err := j.deps.Nodes(ctx)
	if err != nil {
		return err
	}
	if err := call(nodes); err != nil {
		return &Error{Reason: reason, Node: act.Node, err: err}
	}
	return nil
}

// reboot reboots the node, once, and waits until it booted again, is ready and, a voting node, its etcd member is
// healthy.
func (j *Actions) reboot(ctx context.Context, act *v1alpha1.NodeAction) error {
	kn, err := j.liveNode(ctx, act)
	if err != nil {
		return err
	}
	if act.RequestedAt == nil {
		if err := j.keepsMajority(ctx, act); err != nil {
			return err
		}
		act.BootID = kn.Status.NodeInfo.BootID
	}
	err = j.request(ctx, act, ReasonNodeUnreachable, func(c talos.Cluster) error { return c.Node(kn.Name).Reboot(ctx) })
	if err != nil {
		return err
	}
	err = poll(ctx, j.deps.Poll, j.deps.ReadyTimeout, func(ctx context.Context) bool {
		kn, err := j.kubeNode(ctx, act)
		return err == nil && kn != nil && kn.Status.NodeInfo.BootID != act.BootID && nodeReady(kn) && j.memberHealthy(ctx, act)
	})
	if err != nil {
		return &Error{Reason: ReasonNotReady, Node: act.Node, err: err}
	}
	return nil
}

// liveNode returns the Kubernetes node of act's node, which the Talos API reaches it by; a node without one is
// unreachable.
func (j *Actions) liveNode(ctx context.Context, act *v1alpha1.NodeAction) (*corev1.Node, error) {
	kn, err := j.kubeNode(ctx, act)
	if err == nil && kn == nil {
		err = &Error{Reason: ReasonNodeUnreachable, Node: act.Node, err: fmt.Errorf("node %s has no Kubernetes node", act.Node)}
	}
	return kn, err
}

// memberHealthy reports whether act's node is a worker or has a healthy voting etcd member.
func (j *Actions) memberHealthy(ctx context.Context, act *v1alpha1.NodeAction) bool {
	if act.Role != v1alpha1.NodeRoleVoting {
		return true
	}
	members, err := j.members(ctx)
	m := MemberOf(members, act.Node)
	return err == nil && m != nil && m.Healthy && !m.Learner
}

// shutdown shuts the node down, once.
func (j *Actions) shutdown(ctx context.Context, act *v1alpha1.NodeAction) error {
	if act.RequestedAt != nil {
		return nil
	}
	kn, err := j.liveNode(ctx, act)
	if err != nil {
		return err
	}
	if err := j.keepsMajority(ctx, act); err != nil {
		return err
	}
	return j.request(ctx, act, ReasonNodeUnreachable, func(c talos.Cluster) error { return c.Node(kn.Name).Shutdown(ctx) })
}

// copies shrinks the platform while a voting node that is removed still counts among the three voting nodes of the
// spec, then deletes its copies. A replacement does not shrink: the rebuilt copies wait for the node that replaces it.
func (j *Actions) copies(ctx context.Context, act *v1alpha1.NodeAction) error {
	if act.Role != v1alpha1.NodeRoleVoting {
		return nil
	}
	a, err := appliance(ctx, j.deps.Client)
	if err != nil {
		return err
	}
	entry := a.Spec.NodeNamed(act.Node)
	if act.Action == v1alpha1.NodeActionRemove && entry != nil && entry.Voting() && votingCount(a) == votingNodes {
		var staying []string
		for _, n := range a.Spec.Cluster.Nodes {
			if n.Voting() && n.HostName != act.Node {
				staying = append(staying, n.HostName)
			}
		}
		if err := j.deps.Copies.Shrink(ctx, act.Node, staying); err != nil {
			return &Error{Reason: ReasonCopiesFailed, Node: act.Node, err: err}
		}
	}
	if err := j.deps.Copies.RemoveCopies(ctx, act.Node); err != nil {
		return &Error{Reason: ReasonCopiesFailed, Node: act.Node, err: err}
	}
	return nil
}

// etcd removes the node's etcd member unless it has none, refusing once that would take the members below their
// majority.
func (j *Actions) etcd(ctx context.Context, act *v1alpha1.NodeAction) error {
	members, err := j.members(ctx)
	if err != nil {
		return err
	}
	m := MemberOf(members, act.Node)
	if m == nil {
		return nil
	}
	if err := j.keepsMajority(ctx, act); err != nil {
		return err
	}
	nodes, err := j.deps.Nodes(ctx)
	if err != nil {
		return err
	}
	if err := nodes.RemoveEtcdMember(ctx, m.ID); err != nil {
		return fmt.Errorf("remove the etcd member of %s: %w", act.Node, err)
	}
	j.deps.Log.Info("etcd member removed", "node", act.Node)
	return nil
}

// reset wipes the node and returns it to maintenance mode, once: a resumed step requests it again only while the node
// still runs ready in the boot it was requested in, as the request was cut off before it reached the node.
func (j *Actions) reset(ctx context.Context, act *v1alpha1.NodeAction) error {
	if act.RequestedAt != nil {
		running, err := j.sameBoot(ctx, act)
		if err != nil || !running {
			return err
		}
		act.RequestedAt = nil
	}
	kn, err := j.liveNode(ctx, act)
	if err != nil {
		return &Error{Reason: ReasonResetFailed, Node: act.Node, err: err}
	}
	act.BootID = kn.Status.NodeInfo.BootID
	return j.request(ctx, act, ReasonResetFailed, func(c talos.Cluster) error { return c.Reset(ctx, kn.Name) })
}

// sameBoot reports whether act's node runs ready with the boot ID recorded before its request.
func (j *Actions) sameBoot(ctx context.Context, act *v1alpha1.NodeAction) (bool, error) {
	kn, err := j.kubeNode(ctx, act)
	if err != nil || kn == nil {
		return false, err
	}
	return act.BootID != "" && kn.Status.NodeInfo.BootID == act.BootID && nodeReady(kn), nil
}

// node deletes the node's Kubernetes node, then its peer certificate, which is requested for a voting node with a
// Kubernetes node, and closes the connections to its manager.
func (j *Actions) node(ctx context.Context, act *v1alpha1.NodeAction) error {
	kn, err := j.kubeNode(ctx, act)
	if err != nil {
		return err
	}
	if kn != nil {
		if err := j.deps.Client.Delete(ctx, kn); client.IgnoreNotFound(err) != nil {
			return fmt.Errorf("delete node %s: %w", kn.Name, err)
		}
		j.deps.Log.Info("Kubernetes node deleted", "node", act.Node, "kubeNode", kn.Name)
	}
	// The certificate is named for the Kubernetes node, which Talos registers under the host name's first label.
	names := []string{act.Node, firstLabel(act.Node)}
	if kn != nil {
		names = append(names, kn.Name)
	}
	slices.Sort(names)
	for _, name := range slices.Compact(names) {
		if err := certs.RemovePeer(ctx, j.deps.Client, peer.SecretName(name)); err != nil {
			return err
		}
	}
	if addr, ok := certs.ParseAddress(act.Address); ok {
		j.deps.ClosePeer(addr)
	} else if addr, ok := internalAddr(kn); ok {
		j.deps.ClosePeer(addr)
	}
	return nil
}

// internalAddr is the internal address of kn, which may be nil.
func internalAddr(kn *corev1.Node) (netip.Addr, bool) {
	if kn == nil {
		return netip.Addr{}, false
	}
	return certs.InternalAddress(kn)
}

// entry removes the node from the cluster nodes of the spec; a voting node leaves the announcement of the virtual
// address. What the node leaves behind is recorded first.
func (j *Actions) entry(ctx context.Context, act *v1alpha1.NodeAction) error {
	if err := j.leaving(ctx, act); err != nil {
		return err
	}
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		a, err := appliance(ctx, j.deps.Client)
		if err != nil || a.Spec.NodeNamed(act.Node) == nil {
			return err
		}
		a.Spec.Cluster.Nodes = slices.DeleteFunc(a.Spec.Cluster.Nodes, func(n v1alpha1.ClusterNode) bool { return n.HostName == act.Node })
		return j.deps.Client.Update(ctx, a, client.FieldOwner(kube.ManagerFieldManager))
	})
	if err != nil {
		return fmt.Errorf("remove node %s from the spec: %w", act.Node, err)
	}
	if act.Role != v1alpha1.NodeRoleVoting || act.Stray {
		return nil
	}
	if err := j.deps.Announce(ctx); err != nil {
		return fmt.Errorf("refresh the announcement of the cluster address: %w", err)
	}
	return nil
}

// leaving records, before the node leaves the spec, a replaced voting node as awaiting its replacement, and the first
// node's host name among those the backups are named after, which pruning still matches once another node is first.
// The node leaves the nodes the recovery kit covers and its recorded signing key goes: a node that takes its place,
// even under its name, has a disk passphrase of its own and is installed with a key of its own.
func (j *Actions) leaving(ctx context.Context, act *v1alpha1.NodeAction) error {
	a, err := appliance(ctx, j.deps.Client)
	if err != nil {
		return err
	}
	first := a.Spec.HostName() == act.Node
	replacing := act.Action == v1alpha1.NodeActionReplace && act.Role == v1alpha1.NodeRoleVoting && !act.Stray
	if !first && !replacing && !recovery.Covers(a.Status.RecoveryKit, act.Node) && signingKey(a.Status.Cluster, act.Node) == nil {
		return nil
	}
	return updateStatus(ctx, j.deps.Client, func(s *v1alpha1.ApplianceStatus) {
		recovery.ForgetNode(s.RecoveryKit, act.Node)
		if key := signingKey(s.Cluster, act.Node); key != nil {
			*key = ""
		}
		if replacing {
			clusterStatus(s).Replacing = act.Node
		}
		if first {
			addBackupHostName(s, act.Node)
		}
	})
}

// addBackupHostName records host among the host names the backups are named after.
func addBackupHostName(s *v1alpha1.ApplianceStatus, host string) {
	if s.Backup == nil {
		s.Backup = &v1alpha1.BackupStatus{}
	}
	if !slices.Contains(s.Backup.HostNames, host) {
		s.Backup.HostNames = append(s.Backup.HostNames, host)
	}
}

// workers shuts the workers of the spec down; one that is down already is left, and one that is ready and could not be
// shut down fails the step.
func (j *Actions) workers(ctx context.Context, _ *v1alpha1.NodeAction) error {
	kns, err := j.kubeNodesOf(ctx, false)
	if err != nil {
		return err
	}
	nodes, err := j.deps.Nodes(ctx)
	if err != nil {
		return err
	}
	return j.shutDown(ctx, nodes, kns)
}

// voting shuts the voting nodes down, this manager's own node last, once. The request is recorded first: once the
// voting nodes go, the status may not be written, and the cluster must not shut down again when it starts.
func (j *Actions) voting(ctx context.Context, act *v1alpha1.NodeAction) error {
	if act.RequestedAt != nil {
		return nil
	}
	kns, err := j.kubeNodesOf(ctx, true)
	if err != nil {
		return err
	}
	if i := slices.IndexFunc(kns, func(kn corev1.Node) bool { return kn.Name == j.deps.Self }); i >= 0 {
		self := kns[i]
		kns = append(slices.Delete(kns, i, i+1), self)
	}
	return j.request(ctx, act, ReasonNodeUnreachable, func(c talos.Cluster) error {
		// Once this manager's own node goes, the failure cannot be recorded.
		if err := j.shutDown(ctx, c, kns); err != nil {
			j.deps.Log.Warn("a voting node could not be shut down", "error", err)
		}
		return nil
	})
}

// shutDown shuts the Kubernetes nodes kns down in their order, logging those that could not be reached. It fails with
// the first of those that was ready.
func (j *Actions) shutDown(ctx context.Context, nodes talos.Cluster, kns []corev1.Node) error {
	var failed error
	for i := range kns {
		err := nodes.Node(kns[i].Name).Shutdown(ctx)
		if err == nil {
			continue
		}
		j.deps.Log.Warn("could not shut the node down; it may be down already", "node", kns[i].Name, "error", err)
		if failed == nil && nodeReady(&kns[i]) {
			failed = &Error{Reason: ReasonNodeUnreachable, Node: kns[i].Name, err: err}
		}
	}
	return failed
}

// kubeNodesOf returns the Kubernetes nodes of the voting nodes of the spec, or of its workers, in the spec's order.
func (j *Actions) kubeNodesOf(ctx context.Context, voting bool) ([]corev1.Node, error) {
	a, err := appliance(ctx, j.deps.Client)
	if err != nil {
		return nil, err
	}
	live, err := kubeNodes(ctx, j.deps.Client)
	if err != nil {
		return nil, err
	}
	var kns []corev1.Node
	for _, n := range a.Spec.Cluster.Nodes {
		if kn := peer.KubeNode(live, n); kn != nil && n.Voting() == voting {
			kns = append(kns, *kn)
		}
	}
	return kns, nil
}

// signingKey is the signing key recorded for the node with host name node in st, nil while none is.
func signingKey(st *v1alpha1.ClusterStatus, node string) *string {
	if st == nil {
		return nil
	}
	i := slices.IndexFunc(st.Nodes, func(n v1alpha1.NodeStatus) bool { return n.HostName == node && n.SigningKeyFingerprint != "" })
	if i < 0 {
		return nil
	}
	return &st.Nodes[i].SigningKeyFingerprint
}
