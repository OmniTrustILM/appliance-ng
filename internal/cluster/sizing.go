package cluster

import (
	"context"
	"slices"
	"time"

	otilm "github.com/OmniTrustILM/operator/api/v1alpha1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/OmniTrustILM/appliance-ng/api/v1alpha1"
	"github.com/OmniTrustILM/appliance-ng/internal/platform"
)

// ReasonPlatformNotSized is a third voting node whose sizing the Platform did not apply in time, or whose broker member
// did not join ILM's quorum queues; the reconcile goes on.
const ReasonPlatformNotSized = "platformNotSized"

// SizingTimeout bounds the wait for the Platform sized for three voting nodes; new copies stream the whole database.
const SizingTimeout = 30 * time.Minute

// Sizing is the platform sizing of a cluster with voting voting nodes: from three on, the high-availability profile,
// three copies of PostgreSQL, RabbitMQ and the pooler and two of Keycloak, PostgreSQL committing synchronously to one
// standby; below, a single copy of each.
func Sizing(voting int) platform.Sizing {
	if voting < votingNodes {
		return platform.Sizing{Database: 1, Messaging: 1, Keycloak: 1, Pooler: 1}
	}
	return platform.Sizing{HighAvailability: true, Database: 3, Messaging: 3, Keycloak: 2, Pooler: 3}
}

// SizingOf is the platform sizing of the voting nodes in a's spec, without the one a removal takes away once it reached
// its copies step: the removal shrinks the platform while the node's entry is still in the spec, and the
// counts it lowered must hold until the entry leaves. A voting node a replace took out of the spec still counts until
// a voting node joins in its place: a replace never shrinks, and the copies it rebuilt wait for the replacement.
func SizingOf(a *v1alpha1.Appliance) platform.Sizing {
	return Sizing(sizingVoting(a))
}

// sizingVoting is the number of voting nodes the platform is sized for.
func sizingVoting(a *v1alpha1.Appliance) int {
	voting := votingCount(a)
	if leaving(a) {
		voting--
	}
	if replaced(a) {
		voting++
	}
	return voting
}

// replaced reports whether a replaced voting node awaits its replacement: no voting node joined since and its host is
// not in a's spec.
func replaced(a *v1alpha1.Appliance) bool {
	s := a.Status.Cluster
	return s != nil && s.Replacing != "" && a.Spec.NodeNamed(s.Replacing) == nil
}

// leavingSteps are the steps of a removal from which its node no longer counts for the platform's sizing.
var leavingSteps = []string{
	v1alpha1.ActionStepCopies, v1alpha1.ActionStepEtcd, v1alpha1.ActionStepReset, v1alpha1.ActionStepNode,
	v1alpha1.ActionStepEntry,
}

// leaving reports whether the latest action is a removal that takes a voting node of a's spec away and reached its
// copies step, running or failed there: the counts the shrink lowered hold, and a retry of the removal goes on from
// the failed step.
func leaving(a *v1alpha1.Appliance) bool {
	if a.Status.Cluster == nil {
		return false
	}
	act := a.Status.Cluster.Action
	if act == nil || act.Action != v1alpha1.NodeActionRemove || !slices.Contains(leavingSteps, act.Step) {
		return false
	}
	entry := a.Spec.NodeNamed(act.Node)
	return entry != nil && entry.Voting()
}

// votingCount is the number of voting nodes in a's spec.
func votingCount(a *v1alpha1.Appliance) int {
	count := 0
	for _, n := range a.Spec.Cluster.Nodes {
		if n.Voting() {
			count++
		}
	}
	return count
}

// sizing waits, once the cluster has three voting nodes, until the Platform reconcile applied their sizing and the
// operator made it available, then grows ILM's quorum queues onto the node's broker member.
func (j *Joins) sizing(ctx context.Context, _ *v1alpha1.NodeJoin, n *v1alpha1.JoiningNode) error {
	a, err := appliance(ctx, j.deps.Client)
	if err != nil {
		return err
	}
	if votingCount(a) < votingNodes {
		return nil
	}
	want := SizingOf(a)
	err = poll(ctx, j.deps.Poll, j.deps.SizingTimeout, func(ctx context.Context) bool {
		p := &otilm.Platform{}
		key := client.ObjectKey{Namespace: platform.Namespace, Name: platform.Name}
		return j.deps.Client.Get(ctx, key, p) == nil && platform.Applied(p, want)
	})
	if err != nil {
		return &Error{Reason: ReasonPlatformNotSized, Node: n.HostName, err: err}
	}
	j.deps.Log.Info("platform sized for the voting nodes", "node", n.HostName)
	if j.deps.Queues == nil {
		return nil
	}
	if err := j.deps.Queues(ctx, n.HostName); err != nil {
		return &Error{Reason: ReasonPlatformNotSized, Node: n.HostName, err: err}
	}
	return nil
}
