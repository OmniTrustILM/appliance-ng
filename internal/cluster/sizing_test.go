package cluster

import (
	"reflect"
	"slices"
	"testing"

	"github.com/OmniTrustILM/appliance-ng/api/v1alpha1"
	"github.com/OmniTrustILM/appliance-ng/internal/platform"
	"github.com/OmniTrustILM/appliance-ng/internal/release"
)

func TestSizingThreeVotingNodes(t *testing.T) {
	want := platform.Sizing{HighAvailability: true, Database: 3, Messaging: 3, Keycloak: 2, Pooler: 3}
	if got := Sizing(3); got != want {
		t.Errorf("Sizing(3) = %+v, want %+v", got, want)
	}
}

func TestSizingOneOrTwo(t *testing.T) {
	want := platform.Sizing{Database: 1, Messaging: 1, Keycloak: 1, Pooler: 1}
	for _, voting := range []int{0, 1, 2} {
		if got := Sizing(voting); got != want {
			t.Errorf("Sizing(%d) = %+v, want %+v", voting, got, want)
		}
	}
}

func TestSizingOfCountsTheVotingNodes(t *testing.T) {
	a := newAppliance(v1alpha1.SetupComplete)
	a.Spec.Cluster.Nodes = []v1alpha1.ClusterNode{
		{HostName: "ilm"}, {HostName: "ilm2", Role: v1alpha1.NodeRoleVoting}, {HostName: "ilm3", Role: v1alpha1.NodeRoleWorker},
	}
	if got := SizingOf(a); got != Sizing(2) {
		t.Errorf("two voting nodes and a worker: %+v, want %+v", got, Sizing(2))
	}
	a.Spec.Cluster.Nodes[2].Role = v1alpha1.NodeRoleVoting
	if got := SizingOf(a); got != Sizing(3) {
		t.Errorf("three voting nodes: %+v, want %+v", got, Sizing(3))
	}
}

// TestPlacementFromFirstNode: the placement is rendered on one node already, so growing to three changes only counts.
func TestPlacementFromFirstNode(t *testing.T) {
	m, err := release.Load("../../release.yaml")
	if err != nil {
		t.Fatal(err)
	}
	a := &v1alpha1.Appliance{Spec: v1alpha1.ApplianceSpec{
		Cluster:  v1alpha1.ClusterSpec{Nodes: []v1alpha1.ClusterNode{{HostName: "ilm.appliance.internal"}}},
		TLS:      v1alpha1.TLSSpec{Source: v1alpha1.TLSSourceBuiltin},
		Platform: &v1alpha1.PlatformSpec{},
	}}
	one, _, err := platform.Render(a, m, platform.SecretNames{}, nodeIP, Sizing(1))
	if err != nil {
		t.Fatal(err)
	}
	three, _, err := platform.Render(a, m, platform.SecretNames{}, nodeIP, Sizing(3))
	if err != nil {
		t.Fatal(err)
	}
	if one.Spec.Database.Managed.Overrides == nil || one.Spec.Messaging.Managed.Overrides == nil ||
		one.Spec.Keycloak.Managed.Overrides == nil || one.Spec.Database.PgBouncer.Affinity == nil ||
		one.Spec.Database.PgBouncer.Strategy == nil {
		t.Fatalf("one node renders no placement: %+v", one.Spec)
	}
	if one.Spec.HighAvailability != nil {
		t.Errorf("one node: high availability %+v, want none", one.Spec.HighAvailability)
	}
	if three.Spec.HighAvailability == nil || !three.Spec.HighAvailability.Enabled {
		t.Errorf("three nodes: high availability %+v, want enabled", three.Spec.HighAvailability)
	}

	// Growing changes the profile, the counts and the database's replication, nothing else.
	one.Spec.HighAvailability = three.Spec.HighAvailability
	one.Spec.Database.Managed.Overrides = three.Spec.Database.Managed.Overrides
	one.Spec.Database.Managed.Instances = three.Spec.Database.Managed.Instances
	one.Spec.Messaging.Managed.Replicas = three.Spec.Messaging.Managed.Replicas
	one.Spec.Keycloak.Managed.Instances = three.Spec.Keycloak.Managed.Instances
	one.Spec.Database.PgBouncer.Instances = three.Spec.Database.PgBouncer.Instances
	if !reflect.DeepEqual(one.Spec, three.Spec) {
		t.Errorf("growth changes more than counts and replication\n one: %+v\nthree: %+v", one.Spec, three.Spec)
	}
}

// TestSizingOfAReplace: a voting node a replace took out of the spec keeps counting until its host is back, so the
// copies the replace rebuilt wait for the replacement instead of the platform shrinking.
func TestSizingOfAReplace(t *testing.T) {
	without := func(host string) []v1alpha1.ClusterNode {
		nodes := actionAppliance().Spec.Cluster.Nodes
		return slices.DeleteFunc(nodes, func(n v1alpha1.ClusterNode) bool { return n.HostName == host })
	}
	stray := &v1alpha1.NodeAction{Action: v1alpha1.NodeActionRemove, Node: "ilm5", Role: v1alpha1.NodeRoleVoting, Stray: true, Step: v1alpha1.ActionStepDone}
	for _, tc := range []struct {
		name      string
		nodes     []v1alpha1.ClusterNode
		replacing string
		act       *v1alpha1.NodeAction
		voting    int
	}{
		{"replace pending", without("ilm3.example.com"), "ilm3.example.com", nil, 3},
		{"replace pending, stray removed since", without("ilm3.example.com"), "ilm3.example.com", stray, 3},
		{"replace pending, host rejoined", actionAppliance().Spec.Cluster.Nodes, "ilm3.example.com", nil, 3},
		{"no replace pending", without("ilm3.example.com"), "", nil, 2},
		{"remove done", without("ilm3.example.com"), "", &v1alpha1.NodeAction{Action: v1alpha1.NodeActionRemove, Node: "ilm3.example.com", Role: v1alpha1.NodeRoleVoting, Step: v1alpha1.ActionStepDone}, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := actionAppliance()
			a.Spec.Cluster.Nodes = tc.nodes
			a.Status.Cluster.Replacing = tc.replacing
			a.Status.Cluster.Action = tc.act
			if got := sizingVoting(a); got != tc.voting {
				t.Errorf("sizingVoting = %d, want %d", got, tc.voting)
			}
			if got := SizingOf(a); got != Sizing(tc.voting) {
				t.Errorf("SizingOf = %+v, want %+v", got, Sizing(tc.voting))
			}
		})
	}
}
