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

// handOverCopyTimeout bounds the copy of the leader's files a HandOver runs before it gives up the lead, within the
// renew deadline.
const handOverCopyTimeout = 5 * time.Second

// HandOver decides whether the manager on a Kubernetes node gives up the lead.
type HandOver struct {
	reader client.Reader
	node   string
	// anyway leaves the copies of the leader's files out until the node leaves maintenance.
	anyway atomic.Bool
	// copyNow copies the leader's files to the other voting nodes now and returns, by host name, which are behind.
	copyNow func(ctx context.Context) (map[string]bool, error)
}

// NewHandOver returns the HandOver of the manager on the Kubernetes node node, read with reader.
func NewHandOver(reader client.Reader, node string) *HandOver {
	return &HandOver{reader: reader, node: node}
}

// HandsOver returns whether the manager gives up the lead: its node is in maintenance, the manager of another voting
// node in service runs ready, and no voting node in service lacks the leader's files unless Anyway was called. A failed
// or slow read keeps the lead.
func (h *HandOver) HandsOver(ctx context.Context) bool {
	return h.check(ctx, !h.anyway.Load(), true)
}

// CouldHandOver returns whether the manager would give up the lead if no voting node lacked the leader's files.
func (h *HandOver) CouldHandOver(ctx context.Context) bool {
	return h.check(ctx, false, false)
}

// Yields returns whether the manager neither takes nor keeps the lead: HandsOver while it leads; before, the same on
// the last round of copies, as only the leader can copy its files now.
func (h *HandOver) Yields(ctx context.Context, leading bool) bool {
	return h.check(ctx, !h.anyway.Load(), leading)
}

// CopyWith makes HandsOver copy the leader's files with copyNow, which returns by host name the voting nodes still
// behind, and give up the lead only once none in service is, so that what the leader wrote since the last round of
// copies is not lost with its node. It is set before the manager starts.
func (h *HandOver) CopyWith(copyNow func(ctx context.Context) (map[string]bool, error)) {
	h.copyNow = copyNow
}

// Anyway makes HandsOver leave the copies of the leader's files out while the node stays in maintenance.
func (h *HandOver) Anyway() {
	h.anyway.Store(true)
}

// check returns whether the manager gives up the lead, minding the copies of the leader's files if copies, with a copy
// run now if copyNow.
func (h *HandOver) check(ctx context.Context, copies, copyNow bool) bool {
	reads, cancel := context.WithTimeout(ctx, handOverReadTimeout)
	defer cancel()
	a := &v1alpha1.Appliance{}
	nodes := &corev1.NodeList{}
	if h.reader.Get(reads, client.ObjectKey{Name: v1alpha1.ApplianceName}, a) != nil || h.reader.List(reads, nodes) != nil {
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
	if h.reader.List(reads, pods, client.InNamespace(SystemNamespace), client.MatchingLabels{"app.kubernetes.io/name": managerDaemonSet}) != nil {
		return false
	}
	ready := slices.ContainsFunc(pods.Items, func(p corev1.Pod) bool {
		entry := entryOf(a, nodes.Items, p.Spec.NodeName)
		return p.Spec.NodeName != h.node && podIsReady(&p) && entry != nil && entry.Voting() && !entry.Maintenance
	})
	return ready && (!copies || !copyNow || h.copiedNow(ctx, a, entry.HostName))
}

// copiedNow reports whether a copy of the leader's files run now, within handOverCopyTimeout, left no voting node in
// service other than the one with host name self behind; a copy that could not run did not.
func (h *HandOver) copiedNow(ctx context.Context, a *v1alpha1.Appliance, self string) bool {
	if h.copyNow == nil {
		return true
	}
	ctx, cancel := context.WithTimeout(ctx, handOverCopyTimeout)
	defer cancel()
	behind, err := h.copyNow(ctx)
	return err == nil && !behindInService(a, behind, self)
}

// copiesBehind reports whether a voting node in service other than the one with host name self lacks some of the
// leader's files, which only the leader sends, at the last round of copies.
func copiesBehind(a *v1alpha1.Appliance, self string) bool {
	if a.Status.Cluster == nil {
		return false
	}
	behind := make(map[string]bool, len(a.Status.Cluster.Nodes))
	for _, s := range a.Status.Cluster.Nodes {
		behind[s.HostName] = s.CopyBehind
	}
	return behindInService(a, behind, self)
}

// behindInService reports whether a voting node in service other than the one with host name self is behind, by host
// name.
func behindInService(a *v1alpha1.Appliance, behind map[string]bool, self string) bool {
	for host, late := range behind {
		entry := a.Spec.NodeNamed(host)
		if late && host != self && entry != nil && entry.Voting() && !entry.Maintenance {
			return true
		}
	}
	return false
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
