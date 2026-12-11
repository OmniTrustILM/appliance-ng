package update

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	"github.com/OmniTrustILM/appliance-ng/api/v1alpha1"
	"github.com/OmniTrustILM/appliance-ng/internal/bundle"
	"github.com/OmniTrustILM/appliance-ng/internal/cluster"
	"github.com/OmniTrustILM/appliance-ng/internal/kube"
	"github.com/OmniTrustILM/appliance-ng/internal/peer"
	"github.com/OmniTrustILM/appliance-ng/internal/platform"
	"github.com/OmniTrustILM/appliance-ng/internal/release"
	"github.com/OmniTrustILM/appliance-ng/internal/secureboot"
	"github.com/OmniTrustILM/appliance-ng/internal/talos"
)

// Steps of a node in the system update of a cluster, each recorded in status.update.nodes before it starts, and the
// steps of an updated node that a failed health gate rolls back.
const (
	NodeStepDrain      = "drain"
	NodeStepInstall    = "install"
	NodeStepReboot     = "reboot"
	NodeStepGate       = "gate"
	NodeStepUndrain    = "undrain"
	NodeStepRollback   = "rollback"
	NodeStepRolledBack = "rolledBack"
)

// Reasons the system update of a cluster is refused or fails.
const (
	// ClusterNotReady is a cluster with a node that is not ready, a voting node whose etcd member is unhealthy, or
	// another voting node out of service: the update does not start, and does not move on to the next node, then.
	ClusterNotReady = "clusterNotReady"
	// NodeDrainFailed is a node whose drain failed: its pods could not be evicted or the database primary not moved.
	NodeDrainFailed = "nodeDrainFailed"
	// UnsignedImage is a node whose installer image is not signed by the key the release names, or could not be
	// checked: nothing was drained or installed on the node.
	UnsignedImage = "unsignedImage"
	// PCRKeyMismatch is a node whose volumes may be sealed to its TPM, under a PCR signing key the release does not
	// sign with: the node could not unlock its STATE volume after the update, so nothing was drained or installed on it.
	PCRKeyMismatch = "pcrKeyMismatch"
	// RollbackMajorityAtRisk is a rollback that stopped before a node whose reboot would leave the etcd members below
	// their majority.
	RollbackMajorityAtRisk = "rollbackMajorityAtRisk"
	// RollbackClusterNotReady is a rollback that stopped before draining a node because a database instance or
	// messaging member did not get ready again in time.
	RollbackClusterNotReady = "rollbackClusterNotReady"
	// RollbackDrainFailed is a rollback that stopped at a node whose drain failed.
	RollbackDrainFailed = "rollbackDrainFailed"
)

// applianceNamespaces are the namespaces of the appliance's DaemonSets, whose pods the health gate of a node waits for.
var applianceNamespaces = []string{metav1.NamespaceSystem, kube.SystemNamespace, "traefik"}

// NodeHealthTimeout is the default of JobDeps.NodeHealthTimeout: a node's whole gate passes about two minutes after
// its reboot.
const NodeHealthTimeout = 10 * time.Minute

// nodeOrder is the order of the steps of a node.
var nodeOrder = []string{NodeStepDrain, NodeStepInstall, NodeStepReboot, NodeStepGate, NodeStepUndrain}

// nodeSteps run each step of the i-th node; each can run again after a restart.
var nodeSteps = map[string]func(j *Jobs, ctx context.Context, jb *job, i int) error{
	NodeStepDrain:   (*Jobs).drainNode,
	NodeStepInstall: (*Jobs).installNode,
	NodeStepReboot:  (*Jobs).rebootNode,
	NodeStepGate:    (*Jobs).gateNode,
	NodeStepUndrain: (*Jobs).undrainNode,
}

// ClusterNodes is the Talos API of every node of a cluster.
type ClusterNodes interface {
	// Node is the Talos API of the node with the Kubernetes node name name.
	Node(name string) TalosNode
	// EtcdMembers lists the etcd members, each with its health.
	EtcdMembers(ctx context.Context) ([]talos.EtcdMember, error)
}

// TalosCluster is the Talos API of every node of c.
func TalosCluster(c talos.Cluster) ClusterNodes {
	return talosCluster{Cluster: c}
}

type talosCluster struct{ talos.Cluster }

func (c talosCluster) Node(name string) TalosNode { return c.Cluster.Node(name) }

// Drainer takes a node of a cluster out of service for its update and returns it to service after. With stay, the
// single database instance of a cluster and the pods whose disruption budget refuses their eviction stay on the node
// and stop with its reboot.
type Drainer interface {
	Drain(ctx context.Context, node v1alpha1.ClusterNode, stay bool) error
	Undrain(ctx context.Context, node v1alpha1.ClusterNode) error
}

// nodeAccess is a node of a cluster as the update reaches it.
type nodeAccess struct {
	a     *v1alpha1.Appliance
	live  []corev1.Node
	entry v1alpha1.ClusterNode
	kube  *corev1.Node
	talos TalosNode
}

// rolling tells whether st is the system update of a cluster, which updates its nodes one at a time: one that
// recorded its nodes, or, before it recorded a boot, one of an appliance with several nodes.
func (j *Jobs) rolling(ctx context.Context, st v1alpha1.UpdateStatus) (bool, error) {
	if len(st.Nodes) > 0 || st.BootID != "" {
		return len(st.Nodes) > 0, nil
	}
	var a *v1alpha1.Appliance
	err := j.retry(ctx, func() (err error) {
		a, err = j.appliance(ctx)
		return err
	})
	if err != nil {
		return false, err
	}
	return len(a.Spec.Cluster.Nodes) > 1, nil
}

// rollingBack tells whether st rolls back a node of a cluster.
func rollingBack(st v1alpha1.UpdateStatus) bool {
	return slices.ContainsFunc(st.Nodes, func(n v1alpha1.NodeUpdate) bool { return n.Step == NodeStepRollback })
}

// rollingTalos updates Talos on the nodes of a cluster one at a time, in the order startRolling records: each is
// drained, installed, rebooted into the new Talos, checked and returned to service before the next.
func (j *Jobs) rollingTalos(ctx context.Context, jb *job) error {
	if len(jb.status.Nodes) == 0 {
		if err := j.startRolling(ctx, jb); err != nil {
			return err
		}
	}
	for i := range jb.status.Nodes {
		if err := j.updateNode(ctx, jb, i); err != nil {
			return err
		}
	}
	return nil
}

// startRolling waits until every voting node runs the new manager, so that no manager of the running release leads
// again, and records the nodes in the order they are updated. Managers that do not roll out by the hand-over deadline
// hand the update back.
func (j *Jobs) startRolling(ctx context.Context, jb *job) error {
	limit := j.deps.HandOverTimeout
	if d := jb.status.Deadline; d != nil {
		limit = d.Sub(j.deps.Now())
	}
	err := j.poll(ctx, StepTalos, limit, j.managersRolledOut)
	switch {
	case Reason(err) == Timeout && ctx.Err() == nil:
		return j.handBack(ctx, jb, ManagerDidNotStart, errors.New("the new manager did not roll out to every voting node"))
	case err != nil:
		return err
	}
	a, live, err := j.clusterState(ctx)
	if err != nil {
		return fmt.Errorf("%w: %w", errInterrupted, err)
	}
	jb.status.Nodes, jb.status.Deadline = rollingOrder(a, live, j.deps.Self), nil
	j.deps.Log.Info("updating the nodes one at a time", "to", jb.status.To, "nodes", len(jb.status.Nodes))
	return j.record(ctx, jb.status)
}

// managersRolledOut tells whether the manager's DaemonSet runs its current version, ready, on every node it runs on.
func (j *Jobs) managersRolledOut(ctx context.Context) (bool, error) {
	d := &appsv1.DaemonSet{}
	if err := j.deps.Client.Get(ctx, client.ObjectKey{Namespace: kube.SystemNamespace, Name: managerDaemonSet}, d); err != nil {
		return false, err
	}
	s := d.Status
	return s.ObservedGeneration >= d.Generation && s.UpdatedNumberScheduled == s.DesiredNumberScheduled &&
		s.NumberAvailable == s.DesiredNumberScheduled, nil
}

// rollingOrder is the order in which the nodes of a are updated: the workers, then the voting nodes, the one of the
// Kubernetes node self, this manager's, last.
func rollingOrder(a *v1alpha1.Appliance, live []corev1.Node, self string) []v1alpha1.NodeUpdate {
	var workers, voting, last []v1alpha1.NodeUpdate
	for _, n := range a.Spec.Cluster.Nodes {
		u := v1alpha1.NodeUpdate{Name: n.HostName, Maintenance: n.Maintenance}
		kn := peer.KubeNode(live, n)
		switch {
		case !n.Voting():
			workers = append(workers, u)
		case kn != nil && kn.Name == self:
			last = append(last, u)
		default:
			voting = append(voting, u)
		}
	}
	return slices.Concat(workers, voting, last)
}

// updateNode runs the steps of the i-th node from its recorded one, recording each before it starts, until the node is
// done.
func (j *Jobs) updateNode(ctx context.Context, jb *job, i int) error {
	for !jb.status.Nodes[i].Done {
		n := &jb.status.Nodes[i]
		if n.Step == "" {
			n.Step = NodeStepDrain
			if err := j.record(ctx, jb.status); err != nil {
				return err
			}
		}
		run, ok := nodeSteps[n.Step]
		if !ok {
			return &Error{Reason: Failed, step: StepTalos, err: fmt.Errorf("unknown step %s of node %s", n.Step, n.Name)}
		}
		j.deps.Log.Info("node update step started", "node", n.Name, "step", n.Step, "to", jb.status.To)
		if err := run(j, ctx, jb, i); err != nil {
			return err
		}
		n.Done = n.Step == nodeOrder[len(nodeOrder)-1]
		if !n.Done {
			n.Step = nodeOrder[slices.Index(nodeOrder, n.Step)+1]
		}
		if err := j.record(ctx, jb.status); err != nil {
			return err
		}
	}
	return nil
}

// drainNode takes the i-th node out of service once the cluster is ready for it, waiting for that until the node's
// deadline. A drain that fails undoes the update.
func (j *Jobs) drainNode(ctx context.Context, jb *job, i int) error {
	n := &jb.status.Nodes[i]
	if n.Deadline == nil {
		if err := j.checkNodeInstaller(ctx, jb, i); err != nil {
			return err
		}
		n.Deadline = j.nodeDeadline()
		if err := j.record(ctx, jb.status); err != nil {
			return err
		}
	}
	name := n.Name
	a, live, err := j.clusterState(ctx)
	if err == nil {
		err = j.clusterReady(ctx, a, live, name)
	}
	if err != nil {
		return j.notReady(*n, err)
	}
	entry := a.Spec.NodeNamed(name)
	if entry == nil {
		return &Error{Reason: Failed, step: StepTalos, err: fmt.Errorf("node %s left the cluster", name)}
	}
	err = j.drain(ctx, a, *entry)
	switch {
	case drainFailed(ctx, err):
		return j.nodeFailed(ctx, jb, i, NodeDrainFailed, err)
	case err != nil:
		return fmt.Errorf("%w: %w", errInterrupted, err)
	}
	// The install takes its own deadline.
	n.Deadline = nil
	return nil
}

// checkInstaller refuses the update of the node with host name node, empty on a single node, before the node is
// drained or anything else on it changes, when the installer image of the bundle md, stored in dir, is not signed by the
// key the node was installed or joined with, which its firmware enrolled and no update changes. A node whose key is not
// recorded, as one installed by a release that recorded none, is refused: no other key is known to be enrolled. A
// manager whose own release names no key, as a test build signed with a key only the bundle names, checks against the
// key the bundle's release names instead. Only a node that positively reports Secure Boot disabled is not checked: it boots what is installed on it.
// Any other node, one that enforces it or whose state is unknown or unrecorded, cannot be told to boot an unsigned
// image, so a release that names no key is refused for it; the refusal is cheap to repeat once the state is read
// again. An image that cannot be read is refused as well. The errors are *Error, but for a failure to read the
// Appliance, which wraps errInterrupted and is tried again.
func (j *Jobs) checkInstaller(ctx context.Context, md *bundle.Metadata, dir, node string) error {
	pin, err := secureBootPin(dir)
	if err != nil {
		return &Error{Reason: InvalidBundle, step: StepTalos, err: err}
	}
	a, err := j.appliance(ctx)
	if err != nil {
		return fmt.Errorf("%w: %w", errInterrupted, err)
	}
	status := nodeStatus(a, node)
	state := cmp.Or(status.SecureBoot, secureboot.Unknown)
	switch {
	case state == secureboot.Disabled:
		// A node sealed to its TPM unlocks its volumes with Secure Boot disabled as well.
		return checkPCRKey(status, pin)
	case pin == nil:
		return &Error{Reason: UnsignedImage, step: StepTalos, err: fmt.Errorf(
			"the release names no signing key and the node does not report Secure Boot disabled (%s)", state)}
	}
	key := status.SigningKeyFingerprint
	if key == "" {
		if j.ownSigningKey() != "" {
			return &Error{Reason: UnsignedImage, step: StepTalos, err: errors.New("the signing key installed on the node is not recorded")}
		}
		key = pin.SigningKeyFingerprint
	}
	installer, ok := builtImage(md, installerImage)
	if !ok {
		return &Error{Reason: ImagesMissing, step: StepTalos, err: errors.New("the bundle carries no installer")}
	}
	reg, err := j.deps.Registry(ctx)
	if err == nil {
		err = reg.CheckStaged(ctx, installer, []string{key}, j.deps.Dir)
	}
	if err != nil {
		// The cause is kept as text: whatever it wraps, this is a refusal, not a failure to try again.
		return &Error{Reason: UnsignedImage, step: StepTalos, err: errors.New(err.Error())}
	}
	j.deps.Log.Info("the installer image is signed by the expected key", "image", installer.Ref, "key", key)
	return checkPCRKey(status, pin)
}

// ownSigningKey is the fingerprint of the signing key the manager's own release names, empty when it names none.
func (j *Jobs) ownSigningKey() string {
	if r := j.deps.Release; r != nil && r.SecureBoot != nil {
		return r.SecureBoot.SigningKeyFingerprint
	}
	return ""
}

// checkPCRKey refuses the update of the node of status when its volumes are sealed to its TPM and the release, pin,
// names no PCR key or another than the node's: the node could not unlock its STATE volume, which has no passphrase,
// after the update. A node whose encryption, or the PCR key of its sealed volumes, the manager has not recorded yet,
// as right after an update from a release that recorded neither, interrupts the update, which resumes once they are.
func checkPCRKey(status v1alpha1.NodeStatus, pin *release.SecureBootPin) error {
	switch status.Encryption {
	case talos.EncryptionNodeKey, talos.EncryptionNone:
		return nil
	case "":
		return fmt.Errorf("%w: the encryption of the node is not recorded yet", errInterrupted)
	}
	if status.PCRKeyFingerprint == "" {
		return fmt.Errorf("%w: the PCR key of the node is not recorded yet", errInterrupted)
	}
	var want string
	if pin != nil {
		want = pin.PCRKeyFingerprint
	}
	if want != "" && status.PCRKeyFingerprint == want {
		return nil
	}
	return &Error{Reason: PCRKeyMismatch, step: StepTalos, err: fmt.Errorf(
		"the release signs its PCRs with key %q, the node's volumes may be sealed to key %q (encryption %q)",
		want, status.PCRKeyFingerprint, status.Encryption)}
}

// checkNodeInstaller is checkInstaller for the i-th node of a cluster, run when the node's update starts: a refusal
// fails the node's update, rolling back the nodes updated before it.
func (j *Jobs) checkNodeInstaller(ctx context.Context, jb *job, i int) error {
	md, dir, err := j.systemBundle(ctx, jb.status.To, StepTalos)
	if err == nil {
		err = j.checkInstaller(ctx, md, dir, jb.status.Nodes[i].Name)
	}
	if err != nil && !errors.Is(err, errInterrupted) {
		return j.refuseNode(ctx, jb, i, Reason(err), err)
	}
	return err
}

// refuseNode fails the update of the i-th node for reason before anything on the node changed, so that it is not
// drained or returned to service: the nodes updated before it are rolled back.
func (j *Jobs) refuseNode(ctx context.Context, jb *job, i int, reason string, cause error) error {
	j.deps.Log.Warn("the node's update is refused before it starts", "node", jb.status.Nodes[i].Name, "reason", reason, "error", cause)
	return j.rollBackNodes(ctx, jb, -1, reason)
}

// nodeStatus is the status the manager recorded for the node with host name name, or for the only node when name is
// empty; empty when it recorded none.
func nodeStatus(a *v1alpha1.Appliance, name string) v1alpha1.NodeStatus {
	if a.Status.Cluster == nil {
		return v1alpha1.NodeStatus{}
	}
	nodes := a.Status.Cluster.Nodes
	for _, n := range nodes {
		if n.HostName == name || name == "" && len(nodes) == 1 {
			return n
		}
	}
	return v1alpha1.NodeStatus{}
}

// secureBootPin is the Secure Boot keys the release manifest of the bundle stored in dir names, nil when it names
// none.
func secureBootPin(dir string) (*release.SecureBootPin, error) {
	data, err := os.ReadFile(filepath.Join(dir, releaseFile)) //nolint:gosec // built from the verified bundle's version
	if err != nil {
		return nil, fmt.Errorf("read the release manifest: %w", err)
	}
	var rel struct {
		SecureBoot *release.SecureBootPin `json:"secureBoot"`
	}
	if err := yaml.Unmarshal(data, &rel); err != nil {
		return nil, fmt.Errorf("read the release manifest: %w", err)
	}
	switch {
	case rel.SecureBoot == nil:
		return nil, nil
	case rel.SecureBoot.SigningKeyFingerprint == "":
		return nil, errors.New("the release manifest names no signing key fingerprint under secureBoot")
	}
	return rel.SecureBoot, nil
}

// drain takes node of a out of service. Below three voting nodes the database has a single instance, which stays
// and stops with the node's reboot, as the warning before the update says.
func (j *Jobs) drain(ctx context.Context, a *v1alpha1.Appliance, node v1alpha1.ClusterNode) error {
	return j.deps.Drains.Drain(ctx, node, cluster.SizingOf(a).Database < 2)
}

// drainFailed tells whether err is a drain that failed for a reason, not one cut off by the end of ctx, as when the
// leader gives up the lead at the cordon of its own node.
func drainFailed(ctx context.Context, err error) bool {
	var drain *cluster.Error
	return errors.As(err, &drain) && ctx.Err() == nil
}

// notReady waits, resumed later, for the cluster to be ready for the drain of the node n, which err says it is not,
// until the node's deadline. Past it the update fails with ClusterNotReady, which may run again, and nothing is rolled
// back: rolling other voting nodes back while one is down could leave the etcd members below their majority.
func (j *Jobs) notReady(n v1alpha1.NodeUpdate, err error) error {
	if !j.deps.Now().Before(n.Deadline.Time) {
		return &Error{Reason: ClusterNotReady, step: StepTalos, err: err}
	}
	j.deps.Log.Warn("the cluster is not ready for the next node; the update waits", "node", n.Name, "deadline", n.Deadline,
		"error", err)
	return fmt.Errorf("%w: %w", errInterrupted, err)
}

// nodeDeadline is the deadline of a node's wait that starts now.
func (j *Jobs) nodeDeadline() *metav1.Time {
	deadline := metav1.NewTime(j.deps.Now().Add(j.deps.NodeHealthTimeout))
	return &deadline
}

// clusterReady refuses with ClusterNotReady while a node of a, with live as its Kubernetes nodes, is not ready, a
// voting node's etcd member is not healthy or a database instance or messaging member is not ready, leaving out the
// pods of the node with host name node, whose drain may have begun. With three voting nodes or more it refuses too
// while taking that node out of service would leave the etcd members below their majority. Two voting nodes lose etcd
// while one reboots either way.
func (j *Jobs) clusterReady(ctx context.Context, a *v1alpha1.Appliance, live []corev1.Node, node string) error {
	members, err := j.members(ctx)
	if err != nil {
		return err
	}
	for _, n := range a.Spec.Cluster.Nodes {
		if !serving(live, members, n) {
			return &Error{Reason: ClusterNotReady, step: StepTalos, err: fmt.Errorf("node %s is not ready", n.HostName)}
		}
	}
	settled, err := j.pinnedPodsReady(ctx, a, live, node)
	switch {
	case err != nil:
		return err
	case !settled:
		return &Error{Reason: ClusterNotReady, step: StepTalos, err: errors.New("a database instance or messaging member is not ready")}
	}
	if err := keepsMajority(a, live, members, node); err != nil {
		return &Error{Reason: ClusterNotReady, step: StepTalos, err: err}
	}
	return nil
}

// pinnedPodsReady tells whether every database instance and messaging member the platform is sized for as a, of the data
// the appliance runs itself, exists and is ready, as after the previous node's undrain they are again: the messaging members have no disruption budget, so
// draining the next node before would take two of them down. Only those of the node of a with host name node, whose
// drain may have begun and keeps them pending, need not be ready: the pods of a node in maintenance are pending too
// and count. A member missing, as before its pod is recreated, is not ready.
func (j *Jobs) pinnedPodsReady(ctx context.Context, a *v1alpha1.Appliance, live []corev1.Node, node string) (bool, error) {
	var skip string
	if n := a.Spec.NodeNamed(node); n != nil {
		if kn := peer.KubeNode(live, *n); kn != nil {
			skip = kn.Name
		}
	}
	pods := &corev1.PodList{}
	if err := j.deps.Client.List(ctx, pods, client.InNamespace(platform.Namespace)); err != nil {
		return false, err
	}
	claims := &corev1.PersistentVolumeClaimList{}
	if err := j.deps.Client.List(ctx, claims, client.InNamespace(platform.Namespace)); err != nil {
		return false, err
	}
	for i := range pods.Items {
		p := &pods.Items[i]
		if unsettled(p) && (skip == "" || cluster.PinnedNode(p, claims.Items) != skip) {
			return false, nil
		}
	}
	return cluster.PinnedPodsSized(a, pods.Items), nil
}

// unsettled tells whether p is a database instance or messaging member that is not ready, or going away.
func unsettled(p *corev1.Pod) bool {
	return cluster.PinnedPod(p) && (p.DeletionTimestamp != nil || !podReady(p))
}

// keepsMajority refuses, with three voting nodes of a or more, taking the node with host name node out of service
// when that would leave the etcd members below their majority. Another voting node in maintenance counts out only
// while its Kubernetes node, among live, is not ready: maintenance moves pods, not etcd.
func keepsMajority(a *v1alpha1.Appliance, live []corev1.Node, members []talos.EtcdMember, node string) error {
	change := cluster.NodeChange{Node: node}
	for _, n := range a.Spec.Cluster.Nodes {
		if !n.Voting() {
			continue
		}
		change.Voting = append(change.Voting, n.HostName)
		if kn := peer.KubeNode(live, n); n.Maintenance && n.HostName != node && (kn == nil || !nodeReady(kn)) {
			change.Out = append(change.Out, n.HostName)
		}
	}
	if len(change.Voting) < 3 {
		return nil
	}
	return cluster.Majority(members, change)
}

// serving tells whether the node n, with live as the Kubernetes nodes and members as the etcd members, is ready and,
// a voting node, has a healthy voting etcd member.
func serving(live []corev1.Node, members []talos.EtcdMember, n v1alpha1.ClusterNode) bool {
	kn := peer.KubeNode(live, n)
	if kn == nil || !nodeReady(kn) {
		return false
	}
	if !n.Voting() {
		return true
	}
	m := cluster.MemberOf(members, n.HostName)
	return m != nil && m.Healthy && !m.Learner
}

// refuseCluster refuses the system update of a cluster of several nodes while it is not ready for its nodes to be
// updated.
func (j *Jobs) refuseCluster(ctx context.Context, a *v1alpha1.Appliance) error {
	if len(a.Spec.Cluster.Nodes) < 2 {
		return nil
	}
	live := &corev1.NodeList{}
	err := j.deps.Client.List(ctx, live)
	if err == nil {
		err = j.clusterReady(ctx, a, live.Items, "")
	}
	if err != nil {
		return &Error{Reason: ClusterNotReady, err: err}
	}
	return nil
}

// installNode records the i-th node's boot and installs the bundle's installer on it, as on a single node. The
// deadline of its health gate is taken from the end of the install. What may pass is tried again once resumed, until
// the node's deadline, past which the update is undone as at a failed gate; an install the node refuses undoes the
// update. A node that booted the new Talos since its recorded boot is not installed again, which would replace the
// Talos its rollback boots.
func (j *Jobs) installNode(ctx context.Context, jb *job, i int) error {
	n := &jb.status.Nodes[i]
	if n.Deadline == nil {
		n.Deadline = j.nodeDeadline()
		if err := j.record(ctx, jb.status); err != nil {
			return err
		}
	}
	md, _, err := j.systemBundle(ctx, jb.status.To, StepTalos)
	if err != nil {
		return j.beforeDeadline(ctx, jb, i, TalosNotRebooted, err)
	}
	installer, ok := builtImage(md, installerImage)
	if !ok {
		return &Error{Reason: ImagesMissing, step: StepTalos, err: errors.New("the bundle carries no installer")}
	}
	nd, err := j.reach(ctx, n.Name)
	if err != nil {
		return j.beforeDeadline(ctx, jb, i, TalosNotRebooted, err)
	}
	if done, err := j.installedBefore(ctx, jb, i, nd, md); done || err != nil {
		return err
	}
	err = j.installImages(ctx, nd.talos, md, installer.Ref+"@"+installer.Digest)
	switch {
	case errors.Is(err, errInterrupted) || err != nil && unavailable(err):
		return j.beforeDeadline(ctx, jb, i, TalosNotRebooted, err)
	case err != nil:
		return j.nodeFailed(ctx, jb, i, Reason(err), err)
	}
	n.Deadline = j.nodeDeadline()
	return nil
}

// installedBefore records the boot of the i-th node, reached as nd, before its install, and tells whether the node
// booted the new Talos of the bundle md since a boot recorded before, which needs no install: its gate is then
// waited for from now. A node that booted again on the old Talos is installed from its new boot; one whose Talos cannot
// be read keeps its recorded boot, and is not installed, until it can.
func (j *Jobs) installedBefore(ctx context.Context, jb *job, i int, nd nodeAccess, md *bundle.Metadata) (bool, error) {
	n := &jb.status.Nodes[i]
	boot := nd.kube.Status.NodeInfo.BootID
	if n.Boot == boot {
		return false, nil
	}
	if n.Boot != "" {
		isNew, err := j.runsNew(ctx, nd.talos, md)
		if err != nil {
			return false, j.beforeDeadline(ctx, jb, i, TalosNotRebooted, err)
		}
		if isNew {
			j.deps.Log.Info("the node booted the new Talos since its install; not installing it again", "node", n.Name)
			n.Deadline = j.nodeDeadline()
			return true, nil
		}
	}
	n.Boot = boot
	return false, j.record(ctx, jb.status)
}

// beforeDeadline leaves the step of the i-th node, which err keeps from going on, to be resumed until the node's
// deadline. Past it the update is undone as at a failed gate, a node that kept its boot failing for reason.
func (j *Jobs) beforeDeadline(ctx context.Context, jb *job, i int, reason string, err error) error {
	n := jb.status.Nodes[i]
	if n.Deadline != nil && j.deps.Now().Before(n.Deadline.Time) {
		j.deps.Log.Warn("the node's update step waits", "node", n.Name, "step", n.Step, "deadline", n.Deadline, "error", err)
		return fmt.Errorf("%w: %w", errInterrupted, err)
	}
	j.deps.Log.Warn("the node's update step did not go on by its deadline", "node", n.Name, "step", n.Step, "error", err)
	md, _, berr := j.systemBundle(ctx, jb.status.To, StepTalos)
	if berr != nil {
		return j.nodeFailed(ctx, jb, i, Reason(berr), berr)
	}
	return j.gateFailed(ctx, jb, i, md, reason)
}

// rebootNode power-cycles the i-th node into the new Talos unless it booted since its recorded boot, once the etcd
// members keep their majority without it. A refused reboot is issued again by the gate.
func (j *Jobs) rebootNode(ctx context.Context, jb *job, i int) error {
	n := jb.status.Nodes[i]
	nd, err := j.reach(ctx, n.Name)
	switch {
	case err != nil:
		return j.beforeDeadline(ctx, jb, i, TalosInstalledNotRebooted, err)
	case nd.kube.Status.NodeInfo.BootID != n.Boot:
		return nil
	}
	if err := j.majorityKept(ctx, nd); err != nil {
		return j.beforeDeadline(ctx, jb, i, TalosInstalledNotRebooted, err)
	}
	j.deps.Log.Info("rebooting the node into the new Talos", "node", n.Name, "to", jb.status.To)
	if err := nd.talos.RebootPowercycle(ctx); err != nil && !talos.Interrupted(err) {
		j.deps.Log.Warn("the node refused the reboot", "node", n.Name, "error", err)
	}
	return nil
}

// majorityKept refuses taking the node nd down now when that would leave the etcd members below their majority.
func (j *Jobs) majorityKept(ctx context.Context, nd nodeAccess) error {
	members, err := j.members(ctx)
	if err != nil {
		return err
	}
	return keepsMajority(nd.a, nd.live, members, nd.entry.HostName)
}

// gateNode waits, until the recorded deadline, for the i-th node to run the new Talos and serve; it is rebooted again
// every RebootRetry while it keeps its recorded boot. Past the deadline the Talos the node runs decides how the update
// is undone.
func (j *Jobs) gateNode(ctx context.Context, jb *job, i int) error {
	n := jb.status.Nodes[i]
	if n.Deadline == nil {
		return &Error{Reason: Failed, step: StepTalos, err: errors.New("no health check deadline recorded")}
	}
	md, _, err := j.systemBundle(ctx, jb.status.To, StepTalos)
	if err != nil {
		return fmt.Errorf("%w: %w", errInterrupted, err)
	}
	issued := j.deps.Now()
	err = j.poll(ctx, StepTalos, n.Deadline.Sub(j.deps.Now()), func(ctx context.Context) (bool, error) {
		return j.nodeHealthy(ctx, n, md, &issued)
	})
	if Reason(err) == Timeout && ctx.Err() == nil {
		return j.gateFailed(ctx, jb, i, md, TalosInstalledNotRebooted)
	}
	return err
}

// nodeHealthy tells whether the node n booted since its recorded boot into the Talos of the bundle md and serves,
// rebooting it again when it keeps that boot past RebootRetry since issued, as long as the etcd members keep their
// majority without it.
func (j *Jobs) nodeHealthy(ctx context.Context, n v1alpha1.NodeUpdate, md *bundle.Metadata, issued *time.Time) (bool, error) {
	nd, err := j.reach(ctx, n.Name)
	if err != nil {
		return false, err
	}
	if nd.kube.Status.NodeInfo.BootID == n.Boot {
		if err := j.majorityKept(ctx, nd); err == nil {
			j.rebootAgain(ctx, nd.talos, issued)
		}
		return false, nil
	}
	isNew, err := j.runsNew(ctx, nd.talos, md)
	if err != nil || !isNew {
		return false, err
	}
	return j.nodeServes(ctx, nd)
}

// nodeServes tells whether the node nd is ready with, a voting node, its etcd member healthy, the appliance's
// DaemonSet pods on it ready, the platform ready and, on a voting node, which runs the manager, the console answering
// on it.
func (j *Jobs) nodeServes(ctx context.Context, nd nodeAccess) (bool, error) {
	members, err := j.members(ctx)
	if err != nil || !serving(nd.live, members, nd.entry) {
		return false, err
	}
	ready, err := j.daemonSetPodsReady(ctx, nd.kube.Name)
	if err != nil || !ready || !meta.IsStatusConditionTrue(nd.a.Status.Conditions, v1alpha1.ConditionPlatformReady) {
		return false, err
	}
	if !nd.entry.Voting() {
		return true, nil
	}
	if err := j.deps.NodeConsole(ctx, nd.kube.Name); err != nil {
		return false, fmt.Errorf("the console does not answer on node %s: %w", nd.kube.Name, err)
	}
	return true, nil
}

// daemonSetPodsReady tells whether every pod on the Kubernetes node node of a DaemonSet of the appliance is ready. A
// pod counts only when its controller is such a DaemonSet, by UID, in the DaemonSet's namespace: a pod that merely
// names a DaemonSet as its owner does not.
func (j *Jobs) daemonSetPodsReady(ctx context.Context, node string) (bool, error) {
	owned, err := j.applianceDaemonSets(ctx)
	if err != nil {
		return false, err
	}
	pods := &corev1.PodList{}
	if err := j.deps.Client.List(ctx, pods, client.MatchingFields{"spec.nodeName": node}); err != nil {
		return false, err
	}
	for i := range pods.Items {
		p := &pods.Items[i]
		if owner := metav1.GetControllerOfNoCopy(p); owner != nil && owned[owner.UID] == p.Namespace && !podReady(p) {
			return false, nil
		}
	}
	return true, nil
}

// applianceDaemonSets are the namespaces, by UID, of the DaemonSets in the appliance's namespaces.
func (j *Jobs) applianceDaemonSets(ctx context.Context) (map[types.UID]string, error) {
	owned := map[types.UID]string{}
	for _, ns := range applianceNamespaces {
		list := &appsv1.DaemonSetList{}
		if err := j.deps.Client.List(ctx, list, client.InNamespace(ns)); err != nil {
			return nil, err
		}
		for _, d := range list.Items {
			owned[d.UID] = ns
		}
	}
	return owned, nil
}

// gateFailed undoes the update whose i-th node did not go on by its deadline, as the Talos it runs, read now,
// decides: a node on the new Talos is rolled back with the nodes updated before it, even while Kubernetes still shows
// its old boot; one on the old Talos is returned to service and only those are rolled back, failing for kept when it
// kept its recorded boot. A node whose Talos cannot be read is decided on a later try, as Kubernetes may still show
// its old boot.
func (j *Jobs) gateFailed(ctx context.Context, jb *job, i int, md *bundle.Metadata, kept string) error {
	n := jb.status.Nodes[i]
	nd, err := j.reach(ctx, n.Name)
	if err != nil {
		return fmt.Errorf("%w: %w", errInterrupted, err)
	}
	isNew, err := j.runsNew(ctx, nd.talos, md)
	switch {
	case err == nil && isNew:
		j.deps.Log.Warn("the node did not come back healthy on the new Talos; rolling the updated nodes back", "node", n.Name)
		return j.rollBackNodes(ctx, jb, i, HealthCheckFailed)
	case err != nil:
		j.deps.Log.Warn("cannot tell which Talos the node runs; deciding later", "node", n.Name, "error", err)
		return fmt.Errorf("%w: %w", errInterrupted, err)
	case nd.kube.Status.NodeInfo.BootID == n.Boot:
		return j.nodeFailed(ctx, jb, i, kept, errors.New("the node kept its boot"))
	}
	return j.nodeFailed(ctx, jb, i, TalosNotRebooted, errors.New("the node does not run the new Talos"))
}

// nodeFailed undoes the update whose i-th node failed for reason on the old Talos: the node is returned to service,
// unless it was in maintenance before, and the nodes updated before it are rolled back.
func (j *Jobs) nodeFailed(ctx context.Context, jb *job, i int, reason string, cause error) error {
	j.deps.Log.Warn("the node failed its update on the old Talos", "node", jb.status.Nodes[i].Name, "reason", reason, "error", cause)
	if err := j.undrainNode(ctx, jb, i); err != nil {
		return err
	}
	return j.rollBackNodes(ctx, jb, -1, reason)
}

// rollBackNodes marks the nodes done so far, and the failed-th, for their rollback, records the update rolling back
// to be handed back for reason, and rolls them back. With no node to roll back the update is handed back at once.
func (j *Jobs) rollBackNodes(ctx context.Context, jb *job, failed int, reason string) error {
	marked := false
	for k := range jb.status.Nodes {
		if n := &jb.status.Nodes[k]; n.Done || k == failed {
			n.Step, n.Boot, n.Deadline, n.Done, marked = NodeStepRollback, "", nil, false, true
		}
	}
	if !marked {
		return j.handBack(ctx, jb, reason, errors.New("no node runs the new Talos"))
	}
	jb.status.Step, jb.status.HandBack, jb.status.Deadline = StepRolledBack, reason, nil
	if err := j.record(ctx, jb.status); err != nil {
		return fmt.Errorf("%w: %w", errInterrupted, err)
	}
	return j.rollingRolledBack(ctx, jb)
}

// rollingRolledBack rolls back the nodes marked for it in reverse order of their update, each as it was updated:
// drained, rolled back and waited for until it serves on the old Talos, then returned to service. It then hands the
// update back to the previous manager.
func (j *Jobs) rollingRolledBack(ctx context.Context, jb *job) error {
	for k := len(jb.status.Nodes) - 1; k >= 0; k-- {
		if jb.status.Nodes[k].Step != NodeStepRollback {
			continue
		}
		if err := j.rollBackNode(ctx, jb, k); err != nil {
			return err
		}
	}
	return j.handedBack(ctx, jb)
}

// rollBackNode rolls the k-th node's Talos back, once, waits until it serves on the old Talos and returns it to
// service, unless it was in maintenance before the update. Past the deadline the Talos the node runs decides: the new
// one fails the update as a rollback that did not take.
func (j *Jobs) rollBackNode(ctx context.Context, jb *job, k int) error {
	n := &jb.status.Nodes[k]
	if n.Boot == "" {
		if err := j.startNodeRollback(ctx, jb, k); err != nil {
			return err
		}
	}
	md, _, err := j.systemBundle(ctx, jb.status.To, StepRolledBack)
	if err != nil {
		return fmt.Errorf("%w: %w", errInterrupted, err)
	}
	var limit time.Duration
	if d := n.Deadline; d != nil {
		limit = d.Sub(j.deps.Now())
	}
	w := &rollbackWait{issued: j.deps.Now()}
	err = j.poll(ctx, StepRolledBack, limit, func(ctx context.Context) (bool, error) { return j.nodeRolledBack(ctx, jb, k, md, w) })
	if Reason(err) == Timeout && ctx.Err() == nil {
		err = j.decideNodeRollback(ctx, *n, md)
	}
	if err == nil {
		err = j.undrainNode(ctx, jb, k)
	}
	if err != nil {
		return err
	}
	n.Step = NodeStepRolledBack
	return j.record(ctx, jb.status)
}

// startNodeRollback drains the k-th node, as long as the etcd members keep their majority without it, once the
// database instances and messaging members are ready again, records its boot with the deadline of its rollback and
// rolls its Talos back, which reboots it into the old Talos. A rollback call cut off may have been carried out: the
// boot decides then. A rollback that would leave the etcd members below their majority fails the update without a
// reboot.
func (j *Jobs) startNodeRollback(ctx context.Context, jb *job, k int) error {
	n := &jb.status.Nodes[k]
	if n.Deadline == nil {
		n.Deadline = j.nodeDeadline()
		if err := j.record(ctx, jb.status); err != nil {
			return err
		}
	}
	nd, err := j.reach(ctx, n.Name)
	if err != nil {
		return fmt.Errorf("%w: %w", errInterrupted, err)
	}
	if err := j.drainForRollback(ctx, nd, n.Deadline.Time); err != nil {
		return err
	}
	if err := j.rollbackKeepsMajority(ctx, nd); err != nil {
		return err
	}
	n.Boot, n.Deadline = nd.kube.Status.NodeInfo.BootID, j.nodeDeadline()
	if err := j.record(ctx, jb.status); err != nil {
		return err
	}
	j.deps.Log.Warn("rolling Talos back on the node", "node", n.Name)
	if err := nd.talos.Rollback(ctx); err != nil {
		if !talos.Interrupted(err) {
			return &Error{Reason: TalosRollbackFailed, step: StepRolledBack, err: err}
		}
		j.deps.Log.Warn("the Talos rollback call was cut off; waiting for the node to boot", "node", n.Name, "error", err)
	}
	return nil
}

// drainForRollback drains the node nd before its rollback once the etcd members keep their majority without it and,
// until deadline, every database instance and messaging member is ready again, as after the previous node's rollback
// they are: the messaging members have no disruption budget.
func (j *Jobs) drainForRollback(ctx context.Context, nd nodeAccess, deadline time.Time) error {
	if err := j.rollbackKeepsMajority(ctx, nd); err != nil {
		return err
	}
	err := j.poll(ctx, StepRolledBack, deadline.Sub(j.deps.Now()), func(ctx context.Context) (bool, error) {
		return j.pinnedPodsReady(ctx, nd.a, nd.live, nd.entry.HostName)
	})
	switch {
	case Reason(err) == Timeout && ctx.Err() == nil:
		return &Error{Reason: RollbackClusterNotReady, step: StepRolledBack,
			err: errors.New("a database instance or messaging member is not ready")}
	case err != nil:
		return fmt.Errorf("%w: %w", errInterrupted, err)
	}
	err = j.drain(ctx, nd.a, nd.entry)
	switch {
	case drainFailed(ctx, err):
		return &Error{Reason: RollbackDrainFailed, step: StepRolledBack, err: err}
	case err != nil:
		return fmt.Errorf("%w: %w", errInterrupted, err)
	}
	return nil
}

// rollbackKeepsMajority fails the rollback with RollbackMajorityAtRisk when taking the node nd down now would leave
// the etcd members below their majority; what cannot be read is read again once resumed.
func (j *Jobs) rollbackKeepsMajority(ctx context.Context, nd nodeAccess) error {
	err := j.majorityKept(ctx, nd)
	var majority *cluster.Error
	switch {
	case errors.As(err, &majority):
		return &Error{Reason: RollbackMajorityAtRisk, step: StepRolledBack, err: err}
	case err != nil:
		return fmt.Errorf("%w: %w", errInterrupted, err)
	}
	return nil
}

// rollbackWait is the wait for the rollback of a node: when the node was last power-cycled, and whether its rollback
// was issued again.
type rollbackWait struct {
	issued time.Time
	again  bool
}

// nodeRolledBack tells whether the k-th node booted since its recorded boot into the old Talos and serves: ready, with
// its etcd member healthy on a voting node. The Talos of the bundle md is a rollback that did not take, unless this
// manager did not roll the node back once more yet: the node may have booted it from a power cycle, by this manager or
// by one before it, while it kept its boot since the rollback, so that the rollback call never reached it. A node that
// keeps its boot, as when the rollback's kexec froze, is power-cycled every RebootRetry, as long as the etcd members
// keep their majority without it.
func (j *Jobs) nodeRolledBack(ctx context.Context, jb *job, k int, md *bundle.Metadata, w *rollbackWait) (bool, error) {
	n := jb.status.Nodes[k]
	nd, err := j.reach(ctx, n.Name)
	if err != nil {
		return false, err
	}
	if nd.kube.Status.NodeInfo.BootID == n.Boot {
		if err := j.majorityKept(ctx, nd); err == nil {
			j.rebootAgain(ctx, nd.talos, &w.issued)
		}
		return false, nil
	}
	old, err := j.bootedOld(ctx, nd.talos, md, StepRolledBack)
	if Reason(err) == TalosRollbackFailed && !w.again {
		return false, j.rollBackAgain(ctx, jb, k, nd, w)
	}
	if err != nil || !old {
		return false, err
	}
	members, err := j.members(ctx)
	return err == nil && serving(nd.live, members, nd.entry), err
}

// rollBackAgain rolls back once more the k-th node, reached as nd, that a power cycle booted into the new Talos: its
// rollback was never carried out, as when the call was cut off before it reached the node. It waits, as long as the etcd
// members would lose their majority without the node, for the node's deadline to decide.
func (j *Jobs) rollBackAgain(ctx context.Context, jb *job, k int, nd nodeAccess, w *rollbackWait) error {
	n := &jb.status.Nodes[k]
	if err := j.majorityKept(ctx, nd); err != nil {
		j.deps.Log.Warn("not rolling Talos back once more while the etcd members would lose their majority", "node", n.Name, "error", err)
		return nil
	}
	boot := n.Boot
	n.Boot = nd.kube.Status.NodeInfo.BootID
	if err := j.record(ctx, jb.status); err != nil {
		n.Boot = boot
		return err
	}
	w.again, w.issued = true, j.deps.Now()
	j.deps.Log.Warn("the node booted the new Talos again from a power cycle; rolling Talos back once more", "node", n.Name)
	if err := nd.talos.Rollback(ctx); err != nil && !talos.Interrupted(err) {
		return &Error{Reason: TalosRollbackFailed, step: StepRolledBack, err: err}
	}
	return nil
}

// decideNodeRollback ends the wait for the rollback of the node n at its deadline on the Talos it runs, read now: the
// old Talos goes on, the Talos of the bundle md fails the update as a rollback that did not take. What cannot be read
// is decided on a later try.
func (j *Jobs) decideNodeRollback(ctx context.Context, n v1alpha1.NodeUpdate, md *bundle.Metadata) error {
	nd, err := j.reach(ctx, n.Name)
	if err != nil {
		return fmt.Errorf("%w: %w", errInterrupted, err)
	}
	return j.rollbackTook(ctx, nd.talos, md, StepRolledBack)
}

// undrainNode returns the i-th node to service, unless it was in maintenance before the update.
func (j *Jobs) undrainNode(ctx context.Context, jb *job, i int) error {
	if n := jb.status.Nodes[i]; !n.Maintenance {
		if err := j.undrain(ctx, n.Name); err != nil {
			return fmt.Errorf("%w: %w", errInterrupted, err)
		}
	}
	return nil
}

// undrain returns the node with host name name to service.
func (j *Jobs) undrain(ctx context.Context, name string) error {
	a, err := j.appliance(ctx)
	if err != nil {
		return err
	}
	if entry := a.Spec.NodeNamed(name); entry != nil {
		return j.deps.Drains.Undrain(ctx, *entry)
	}
	return nil
}

// moveNodes moves Kubernetes to version as its version-skew policy requires, no kubelet newer than an API server:
// each control-plane component on every voting node, node by node in the order of their update, before the next
// component, then the kubelet on the voting nodes and last on the workers, with the images of kubernetesComponents,
// each waited for.
func (j *Jobs) moveNodes(ctx context.Context, jb *job, images []string, version string) error {
	for k, c := range kubernetesComponents {
		for _, voting := range []bool{true, false} {
			if c.app != "" && !voting {
				continue
			}
			if err := j.moveOnNodes(ctx, jb, c, images[k], version, voting); err != nil {
				return err
			}
		}
	}
	return nil
}

// moveOnNodes moves the component c to image at version on the voting nodes of the update, or on its workers.
func (j *Jobs) moveOnNodes(ctx context.Context, jb *job, c kubernetesComponent, image, version string, voting bool) error {
	for _, n := range jb.status.Nodes {
		nd, err := j.reach(ctx, n.Name)
		if err != nil {
			return fmt.Errorf("%w: %w", errInterrupted, err)
		}
		if nd.entry.Voting() != voting {
			continue
		}
		if err := j.moveComponent(ctx, nd.kube.Name, &nd.talos, c, image, version); err != nil {
			return err
		}
	}
	return nil
}

// reach reads the node with host name name: its entry, its Kubernetes node and its Talos API.
func (j *Jobs) reach(ctx context.Context, name string) (nodeAccess, error) {
	a, live, err := j.clusterState(ctx)
	if err != nil {
		return nodeAccess{}, err
	}
	entry := a.Spec.NodeNamed(name)
	if entry == nil {
		return nodeAccess{}, fmt.Errorf("node %s is not in the cluster", name)
	}
	kn := peer.KubeNode(live, *entry)
	if kn == nil {
		return nodeAccess{}, fmt.Errorf("node %s is not registered", name)
	}
	nodes, err := j.deps.Cluster(ctx)
	if err != nil {
		return nodeAccess{}, err
	}
	return nodeAccess{a: a, live: live, entry: *entry, kube: kn, talos: nodes.Node(kn.Name)}, nil
}

// clusterState reads the Appliance and the Kubernetes nodes.
func (j *Jobs) clusterState(ctx context.Context) (*v1alpha1.Appliance, []corev1.Node, error) {
	a, err := j.appliance(ctx)
	if err != nil {
		return nil, nil, err
	}
	live := &corev1.NodeList{}
	if err := j.deps.Client.List(ctx, live); err != nil {
		return nil, nil, err
	}
	return a, live.Items, nil
}

// members lists the etcd members with their health.
func (j *Jobs) members(ctx context.Context) ([]talos.EtcdMember, error) {
	nodes, err := j.deps.Cluster(ctx)
	if err != nil {
		return nil, err
	}
	return nodes.EtcdMembers(ctx)
}
