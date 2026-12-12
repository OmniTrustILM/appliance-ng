package manager

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/OmniTrustILM/appliance-ng/api/v1alpha1"
	"github.com/OmniTrustILM/appliance-ng/internal/certs"
	"github.com/OmniTrustILM/appliance-ng/internal/cluster"
	"github.com/OmniTrustILM/appliance-ng/internal/peer"
	"github.com/OmniTrustILM/appliance-ng/internal/platform"
	"github.com/OmniTrustILM/appliance-ng/internal/secureboot"
	"github.com/OmniTrustILM/appliance-ng/internal/talos"
)

// clusterStatusPeriod is how often the leader observes the nodes.
const clusterStatusPeriod = 30 * time.Second

// volumeTimeout bounds the reads of one node's data volume, Secure Boot state and volume encryption, so that a node
// that is down does not hold up the others.
const volumeTimeout = 10 * time.Second

// ClusterObserver records the nodes of the cluster in status.cluster: each node's role, readiness, etcd health,
// versions, CPUs, memory, data volume and tags, the node of the leading manager and of the database primary, and the
// ClusterHealthy condition. The other writers of status.cluster keep their fields.
type ClusterObserver struct {
	Client client.Client
	// Nodes returns the Talos API of every node, or an error while there is none.
	Nodes func(context.Context) (talos.Cluster, error)
	// Leader returns the Kubernetes node name of the leading manager.
	Leader func(context.Context) (string, error)
	// SigningKey is the fingerprint of the Secure Boot signing key of the manager's release, empty when it names none.
	SigningKey string
	// Version is the version of the manager's release.
	Version string
	Period  time.Duration
}

// Run observes the cluster now and after every period until ctx ends.
func (o *ClusterObserver) Run(ctx context.Context) error {
	period := cmp.Or(o.Period, clusterStatusPeriod)
	for {
		if err := o.Observe(ctx); err != nil {
			log.FromContext(ctx).Info("could not record the state of the cluster", "error", err)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(period):
		}
	}
}

// clusterObservation is what one pass reads of the cluster.
type clusterObservation struct {
	kube []corev1.Node
	// members are the etcd members; membersKnown is false while they cannot be listed.
	members      []talos.EtcdMember
	membersKnown bool
	volumes      map[string]*v1alpha1.VolumeStatus
	// secureBoot is each node's Secure Boot state by host name; a node not in it could not be read.
	secureBoot map[string]string
	// encryption is how each node's volumes are protected by host name; a node not in it could not be read.
	encryption map[string]string
	// pcrKey is the fingerprint of each node's PCR signing key by host name; a node not in it could not be read or
	// reports none.
	pcrKey map[string]string
	// signingKey is the fingerprint of the signing key of the manager's release, of version, recorded for a node that
	// has none recorded and runs that release: the appliance installed or joined it with that release, or updated it
	// to that release, which its firmware booted.
	signingKey, version string
	leader, primary     string
}

// Observe records the state of the cluster once.
func (o *ClusterObserver) Observe(ctx context.Context) error {
	a := &v1alpha1.Appliance{}
	if err := o.Client.Get(ctx, client.ObjectKey{Name: v1alpha1.ApplianceName}, a); err != nil {
		return client.IgnoreNotFound(err)
	}
	obs := clusterObservation{volumes: map[string]*v1alpha1.VolumeStatus{}, secureBoot: map[string]string{}, encryption: map[string]string{},
		pcrKey: map[string]string{}, signingKey: o.SigningKey, version: o.Version}
	list := &corev1.NodeList{}
	if err := o.Client.List(ctx, list); err != nil {
		return fmt.Errorf("list the nodes: %w", err)
	}
	obs.kube = list.Items
	o.readTalos(ctx, a, &obs)
	obs.leader = o.leader(ctx, a, obs.kube)
	primary, err := databasePrimary(ctx, o.Client, a, obs.kube)
	if err != nil {
		return err
	}
	obs.primary = primary
	return o.record(ctx, obs)
}

// readTalos reads the etcd members and every node's data volume, Secure Boot state and volume encryption; what cannot be read stays unknown.
func (o *ClusterObserver) readTalos(ctx context.Context, a *v1alpha1.Appliance, obs *clusterObservation) {
	nodes, err := o.Nodes(ctx)
	if err != nil {
		log.FromContext(ctx).Info("could not reach the Talos API of the nodes", "error", err)
		return
	}
	if obs.members, err = nodes.EtcdMembers(ctx); err == nil {
		obs.membersKnown = true
	} else {
		log.FromContext(ctx).Info("could not list the etcd members", "error", err)
	}
	for _, n := range a.Spec.Cluster.Nodes {
		// Talos reaches a node by its Kubernetes node name.
		kn := peer.KubeNode(obs.kube, n)
		if kn == nil {
			continue
		}
		o.readNode(ctx, nodes.Node(kn.Name), n.HostName, obs)
	}
}

// readNode reads one node's data volume, Secure Boot state and volume encryption within volumeTimeout, so that a node that is down does
// not hold up the others.
func (o *ClusterObserver) readNode(ctx context.Context, node talos.Node, host string, obs *clusterObservation) {
	ctx, cancel := context.WithTimeout(ctx, volumeTimeout)
	defer cancel()
	if size, free, err := node.DataVolume(ctx); err == nil {
		obs.volumes[host] = volumeStatus(size, free)
	}
	state, err := secureboot.State(ctx, node)
	if err != nil {
		log.FromContext(ctx).Info("could not read the Secure Boot state of the node", "node", host, "error", err)
	}
	obs.secureBoot[host] = secureboot.Label(state, err)
	if err == nil && state.KeyFingerprint != "" {
		obs.pcrKey[host] = state.KeyFingerprint
	}
	docs, err := node.Documents(ctx, talos.VolumeKinds...)
	if err != nil {
		// The error can quote configuration values.
		log.FromContext(ctx).Info("could not read the volume encryption of the node", "node", host, "reason", talos.ReadErrorCategory(err))
		return
	}
	mode, err := talos.VolumeEncryption(docs)
	if err != nil {
		log.FromContext(ctx).Info("could not read the volume encryption of the node", "node", host, "error", err)
		return
	}
	obs.encryption[host] = mode
}

// leader returns the host name of the node of the leading manager, "" while it is not known.
func (o *ClusterObserver) leader(ctx context.Context, a *v1alpha1.Appliance, kube []corev1.Node) string {
	read := o.Leader
	if read == nil {
		read = func(ctx context.Context) (string, error) { return peer.Leader(ctx, o.Client) }
	}
	name, err := read(ctx)
	if err != nil {
		return ""
	}
	return hostOf(a, kube, name)
}

// databasePrimary returns the host name of the node of the database primary, "" while there is none.
func databasePrimary(ctx context.Context, c client.Reader, a *v1alpha1.Appliance, kube []corev1.Node) (string, error) {
	pods := &corev1.PodList{}
	err := c.List(ctx, pods, client.InNamespace(platform.Namespace),
		client.MatchingLabels{"cnpg.io/cluster": platform.Name + "-db", "cnpg.io/instanceRole": "primary"})
	if err != nil {
		return "", fmt.Errorf("list the database primary: %w", err)
	}
	for _, p := range pods.Items {
		if p.DeletionTimestamp == nil && p.Spec.NodeName != "" {
			return hostOf(a, kube, p.Spec.NodeName), nil
		}
	}
	return "", nil
}

// hostOf returns the host name of the entry of the Kubernetes node name, else name itself.
func hostOf(a *v1alpha1.Appliance, kube []corev1.Node, name string) string {
	if i := slices.IndexFunc(kube, func(n corev1.Node) bool { return n.Name == name }); i >= 0 {
		if entry := peer.NodeEntry(a, &kube[i]); entry != nil {
			return entry.HostName
		}
	}
	return name
}

// record merges obs into the status of the latest Appliance, trying again on a conflict.
func (o *ClusterObserver) record(ctx context.Context, obs clusterObservation) error {
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		a := &v1alpha1.Appliance{}
		if err := o.Client.Get(ctx, client.ObjectKey{Name: v1alpha1.ApplianceName}, a); err != nil {
			return err
		}
		before := a.Status.DeepCopy()
		applyClusterObservation(a, obs)
		if equality.Semantic.DeepEqual(before, &a.Status) {
			return nil
		}
		return o.Client.Status().Update(ctx, a, client.FieldOwner(fieldManager))
	})
	if err != nil {
		return fmt.Errorf("record the state of the cluster: %w", err)
	}
	return nil
}

// applyClusterObservation sets the nodes of a's spec, in its order, the leader, the database primary and
// ClusterHealthy in a's status. Entries of other nodes stay while Kubernetes has their node, such as a node that
// joins.
func applyClusterObservation(a *v1alpha1.Appliance, obs clusterObservation) {
	if a.Status.Cluster == nil {
		a.Status.Cluster = &v1alpha1.ClusterStatus{}
	}
	st := a.Status.Cluster
	nodes := make([]v1alpha1.NodeStatus, 0, len(a.Spec.Cluster.Nodes))
	for _, entry := range a.Spec.Cluster.Nodes {
		n := v1alpha1.NodeStatus{HostName: entry.HostName}
		if i := slices.IndexFunc(st.Nodes, func(s v1alpha1.NodeStatus) bool { return s.HostName == entry.HostName }); i >= 0 {
			n = st.Nodes[i]
		}
		observeNode(&n, entry, obs, a.Status.Update)
		nodes = append(nodes, n)
	}
	for _, n := range st.Nodes {
		inSpec := a.Spec.NodeNamed(n.HostName) != nil
		if !inSpec && peer.KubeNode(obs.kube, v1alpha1.ClusterNode{HostName: n.HostName}) != nil {
			nodes = append(nodes, n)
		}
	}
	st.Nodes, st.Leader, st.DatabasePrimary = nodes, obs.leader, obs.primary
	st.SignedRelease = obs.signingKey != ""
	status, reason, message := clusterHealth(a.Spec.Cluster.Nodes, nodes)
	setCondition(a, v1alpha1.ConditionClusterHealthy, status, reason, message)
}

// observeNode sets the fields of n the observer owns from entry and obs; a version, CPU count or memory that cannot
// be read keeps the last known one, and a recorded signing key is kept. A node that update, the last update, may not
// have moved to the manager's release yet gets no signing key: it may run another release, signed by another key.
func observeNode(n *v1alpha1.NodeStatus, entry v1alpha1.ClusterNode, obs clusterObservation, update *v1alpha1.UpdateStatus) {
	n.Role, n.Tags, n.DataVolume = v1alpha1.NodeRoleWorker, entry.Tags, obs.volumes[entry.HostName]
	n.SecureBoot = cmp.Or(obs.secureBoot[entry.HostName], secureboot.Unknown)
	n.Encryption, n.PCRKeyFingerprint = obs.encryption[entry.HostName], obs.pcrKey[entry.HostName]
	if !update.Pending(entry.HostName, obs.version) {
		n.SigningKeyFingerprint = cmp.Or(n.SigningKeyFingerprint, obs.signingKey)
	}
	if entry.Voting() {
		n.Role = v1alpha1.NodeRoleVoting
	}
	if addr, ok := certs.ParseAddress(entry.Address); ok {
		n.Address = addr.String()
	}
	if obs.membersKnown {
		m := cluster.MemberOf(obs.members, entry.HostName)
		n.EtcdHealthy = entry.Voting() && m != nil && m.Healthy && !m.Learner
	}
	kn := peer.KubeNode(obs.kube, entry)
	n.Ready = kn != nil && nodeIsReady(kn)
	if kn == nil {
		return
	}
	if addr, ok := certs.InternalAddress(kn); ok {
		n.Address = addr.String()
	}
	info := kn.Status.NodeInfo
	keepKnown(&n.Talos, talosVersion(info.OSImage))
	keepKnown(&n.Kubernetes, info.KubeletVersion)
	if cpus := kn.Status.Capacity.Cpu().Value(); cpus > 0 {
		n.CPUs = int32(min(cpus, 1<<31-1)) //nolint:gosec
	}
	if memory := kn.Status.Capacity.Memory().Value(); memory > 0 {
		n.MemoryBytes = memory
	}
}

// talosVersion is the version in a Talos node's OS image, such as v1.14.5 in "Talos (v1.14.5)".
func talosVersion(osImage string) string {
	_, rest, found := strings.Cut(osImage, "(")
	version, _, closed := strings.Cut(rest, ")")
	if !found || !closed {
		return ""
	}
	return version
}

func nodeIsReady(n *corev1.Node) bool {
	return slices.ContainsFunc(n.Status.Conditions, func(c corev1.NodeCondition) bool {
		return c.Type == corev1.NodeReady && c.Status == corev1.ConditionTrue
	})
}

// healthCheck is one way a cluster is not healthy: the nodes for which fails is true.
type healthCheck struct {
	reason, text string
	fails        func(v1alpha1.ClusterNode, v1alpha1.NodeStatus) bool
}

var healthChecks = []healthCheck{
	{v1alpha1.ReasonNodeDown, "not ready", func(_ v1alpha1.ClusterNode, n v1alpha1.NodeStatus) bool { return !n.Ready }},
	{v1alpha1.ReasonEtcdUnhealthy, "etcd member not healthy", func(e v1alpha1.ClusterNode, n v1alpha1.NodeStatus) bool {
		return e.Voting() && !n.EtcdHealthy
	}},
	{v1alpha1.ReasonCopyBehind, "copies behind", func(_ v1alpha1.ClusterNode, n v1alpha1.NodeStatus) bool { return n.CopyBehind }},
	{v1alpha1.ReasonConfigPending, "configuration pending", func(_ v1alpha1.ClusterNode, n v1alpha1.NodeStatus) bool { return n.ConfigPending }},
}

// twoVotingNodes is the message part of a cluster that stops when either of its two voting nodes is lost.
const twoVotingNodes = "the cluster has two voting nodes, and losing either stops it; add a third"

// clusterHealth returns ClusterHealthy for the spec's entries and their status: False with the reason of the first
// problem and a message naming every problem, else True.
func clusterHealth(entries []v1alpha1.ClusterNode, nodes []v1alpha1.NodeStatus) (metav1.ConditionStatus, string, string) {
	var reasons, parts []string
	for _, check := range healthChecks {
		var hosts []string
		for i, e := range entries {
			if check.fails(e, nodes[i]) {
				hosts = append(hosts, e.HostName)
			}
		}
		if len(hosts) > 0 {
			reasons = append(reasons, check.reason)
			parts = append(parts, check.text+": "+strings.Join(hosts, ", "))
		}
	}
	voting := 0
	for _, e := range entries {
		if e.Voting() {
			voting++
		}
	}
	if voting == 2 {
		reasons, parts = append(reasons, v1alpha1.ReasonTwoVotingNodes), append(parts, twoVotingNodes)
	}
	if len(reasons) == 0 {
		return metav1.ConditionTrue, reasonReady, "every node is ready and in step"
	}
	return metav1.ConditionFalse, reasons[0], strings.Join(parts, "; ")
}
