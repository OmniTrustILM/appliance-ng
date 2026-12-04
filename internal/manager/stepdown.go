package manager

import (
	"context"
	"slices"
	"sync/atomic"
	"time"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/OmniTrustILM/appliance-ng/api/v1alpha1"
	"github.com/OmniTrustILM/appliance-ng/internal/peer"
)

// handOverReadTimeout bounds the reads of a HandOver, which runs on every renewal of the lead.
const handOverReadTimeout = 2 * time.Second

// HandOver decides whether the manager on a Kubernetes node gives up the lead.
type HandOver struct {
	reader client.Reader
	node   string
	// anyway leaves the copies of the leader's files out until the node leaves maintenance.
	anyway atomic.Bool
}

// NewHandOver returns the HandOver of the manager on the Kubernetes node node, read with reader.
func NewHandOver(reader client.Reader, node string) *HandOver {
	return &HandOver{reader: reader, node: node}
}

// HandsOver returns whether the manager gives up the lead: its node is in maintenance, the manager of another voting
// node in service runs ready, and no voting node in service lacks the leader's files unless Anyway was called. A failed
// or slow read keeps the lead.
func (h *HandOver) HandsOver(ctx context.Context) bool {
	return h.check(ctx, !h.anyway.Load())
}

// CouldHandOver returns whether the manager would give up the lead if no voting node lacked the leader's files.
func (h *HandOver) CouldHandOver(ctx context.Context) bool {
	return h.check(ctx, false)
}

// Anyway makes HandsOver leave the copies of the leader's files out while the node stays in maintenance.
func (h *HandOver) Anyway() {
	h.anyway.Store(true)
}

func (h *HandOver) check(ctx context.Context, copies bool) bool {
	ctx, cancel := context.WithTimeout(ctx, handOverReadTimeout)
	defer cancel()
	a := &v1alpha1.Appliance{}
	nodes := &corev1.NodeList{}
	if h.reader.Get(ctx, client.ObjectKey{Name: v1alpha1.ApplianceName}, a) != nil || h.reader.List(ctx, nodes) != nil {
		return false
	}
	entry := entryOf(a, nodes.Items, h.node)
	if entry == nil || !entry.Maintenance {
		h.anyway.Store(false)
		return false
	}
	if copies && copiesBehind(a, entry.HostName) {
		return false
	}
	pods := &corev1.PodList{}
	if h.reader.List(ctx, pods, client.InNamespace(SystemNamespace), client.MatchingLabels{"app.kubernetes.io/name": managerDaemonSet}) != nil {
		return false
	}
	return slices.ContainsFunc(pods.Items, func(p corev1.Pod) bool {
		entry := entryOf(a, nodes.Items, p.Spec.NodeName)
		return p.Spec.NodeName != h.node && podIsReady(&p) && entry != nil && entry.Voting() && !entry.Maintenance
	})
}

// copiesBehind reports whether a voting node in service other than the one with host name self lacks some of the
// leader's files, which only the leader sends.
func copiesBehind(a *v1alpha1.Appliance, self string) bool {
	if a.Status.Cluster == nil {
		return false
	}
	return slices.ContainsFunc(a.Status.Cluster.Nodes, func(s v1alpha1.NodeStatus) bool {
		entry := a.Spec.NodeNamed(s.HostName)
		return s.CopyBehind && s.HostName != self && entry != nil && entry.Voting() && !entry.Maintenance
	})
}

// entryOf returns the entry of a's cluster nodes of the Kubernetes node name, nil without one.
func entryOf(a *v1alpha1.Appliance, nodes []corev1.Node, name string) *v1alpha1.ClusterNode {
	i := slices.IndexFunc(nodes, func(n corev1.Node) bool { return n.Name == name })
	if i < 0 {
		return nil
	}
	return peer.NodeEntry(a, &nodes[i])
}

func podIsReady(p *corev1.Pod) bool {
	return p.DeletionTimestamp == nil && slices.ContainsFunc(p.Status.Conditions, func(c corev1.PodCondition) bool {
		return c.Type == corev1.PodReady && c.Status == corev1.ConditionTrue
	})
}
