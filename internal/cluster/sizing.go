package cluster

import (
	"context"
	"time"

	otilm "github.com/OmniTrustILM/operator/api/v1alpha1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/OmniTrustILM/appliance-ng/api/v1alpha1"
	"github.com/OmniTrustILM/appliance-ng/internal/platform"
)

// ReasonPlatformNotSized is a third voting node whose sizing the Platform did not apply in time; the reconcile goes on.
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

// SizingOf is the platform sizing of the voting nodes in a's spec.
func SizingOf(a *v1alpha1.Appliance) platform.Sizing {
	return Sizing(votingCount(a))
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
// operator made it available.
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
	return nil
}
