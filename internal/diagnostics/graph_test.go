package diagnostics

import (
	"os"
	"slices"
	"testing"

	"sigs.k8s.io/yaml"

	"github.com/OmniTrustILM/appliance-ng/api/v1alpha1"
	"github.com/OmniTrustILM/appliance-ng/internal/release"
)

var catalogue = &release.Manifest{Connectors: []release.Connector{
	{Name: "x509-compliance-provider", DisplayName: "X.509 Compliance Provider"},
	{Name: "common-credential-provider", DisplayName: "Common Credential Provider", Database: release.DatabaseJDBC},
}}

func appliance(ps *v1alpha1.PlatformSpec, hsm ...v1alpha1.HsmProfile) *v1alpha1.Appliance {
	a := &v1alpha1.Appliance{}
	a.Spec.Platform = ps
	a.Spec.Hsm = hsm
	return a
}

func chosen(names ...string) []v1alpha1.ComponentSpec {
	components := make([]v1alpha1.ComponentSpec, len(names))
	for i, n := range names {
		components[i] = v1alpha1.ComponentSpec{Name: n}
	}
	return components
}

func ids(g Graph) []string {
	out := make([]string, len(g.Nodes))
	for i, n := range g.Nodes {
		out[i] = n.ID
	}
	return out
}

func TestBuildManagedPlatform(t *testing.T) {
	g := Build(appliance(&v1alpha1.PlatformSpec{
		Components: chosen("x509-compliance-provider", "common-credential-provider"),
	}), catalogue)

	wantIDs := []string{"traefik", "ilm", "postgresql", "rabbitmq", "keycloak", "ilm-operator",
		"x509-compliance-provider", "common-credential-provider",
		"ilm-core", "ilm-auth", "ilm-scheduler", "ilm-api-gateway", "ilm-frontend", "ilm-opa", "ilm-pgbouncer"}
	if got := ids(g); !slices.Equal(got, wantIDs) {
		t.Errorf("nodes = %v, want %v", got, wantIDs)
	}
	wantEdges := []Edge{
		{"traefik", "ilm"}, {"traefik", "keycloak"},
		{"ilm", "postgresql"}, {"ilm", "rabbitmq"}, {"ilm", "keycloak"},
		{"keycloak", "postgresql"},
		{"x509-compliance-provider", "ilm"},
		{"common-credential-provider", "ilm"}, {"common-credential-provider", "postgresql"},
	}
	if !slices.Equal(g.Edges, wantEdges) {
		t.Errorf("edges = %v, want %v", g.Edges, wantEdges)
	}
	for _, n := range g.Nodes {
		if n.External {
			t.Errorf("node %s is external on a managed platform", n.ID)
		}
	}

	connector, ok := g.Node("common-credential-provider")
	if want := (Node{ID: "common-credential-provider", DisplayName: "Common Credential Provider", Kind: KindConnector}); !ok || connector != want {
		t.Errorf("Node(common-credential-provider) = %+v, %v, want %+v", connector, ok, want)
	}
	row, ok := g.Node("ilm-core")
	if !ok || row.Kind != KindILM || row.Group != GroupILM {
		t.Errorf("Node(ilm-core) = %+v, %v, want a row of the ilm group", row, ok)
	}
	if _, ok := g.Node("ilm"); ok {
		t.Error("Node(ilm) is found, want the box to be no component")
	}
	if _, ok := g.Node("unknown"); ok {
		t.Error("Node(unknown) is found")
	}

	if got, want := g.Needs("common-credential-provider"), []string{"ilm", "postgresql"}; !slices.Equal(got, want) {
		t.Errorf("Needs(common-credential-provider) = %v, want %v", got, want)
	}
	if got, want := g.Needs("ilm-core"), []string{"postgresql", "rabbitmq", "keycloak"}; !slices.Equal(got, want) {
		t.Errorf("Needs(ilm-core) = %v, want what the ilm box needs, %v", got, want)
	}
	if got := g.Needs("ilm-operator"); len(got) != 0 {
		t.Errorf("Needs(ilm-operator) = %v, want none", got)
	}
}

func TestBuildWithoutPlatformSpec(t *testing.T) {
	g := Build(appliance(nil), catalogue)
	want := []string{"traefik", "ilm", "postgresql", "rabbitmq", "keycloak", "ilm-operator",
		"ilm-core", "ilm-auth", "ilm-scheduler", "ilm-api-gateway", "ilm-frontend", "ilm-opa", "ilm-pgbouncer"}
	if got := ids(g); !slices.Equal(got, want) {
		t.Errorf("nodes = %v, want %v", got, want)
	}
}

func TestBuildUnknownComponentKeepsItsName(t *testing.T) {
	g := Build(appliance(&v1alpha1.PlatformSpec{Components: chosen("gone-connector")}), catalogue)
	n, ok := g.Node("gone-connector")
	if !ok || n.DisplayName != "gone-connector" || n.Kind != KindConnector {
		t.Errorf("Node(gone-connector) = %+v, %v, want a connector named after the component", n, ok)
	}
}

func TestBuildExternalServices(t *testing.T) {
	g := Build(appliance(&v1alpha1.PlatformSpec{
		Components: chosen("common-credential-provider"),
		Database:   &v1alpha1.ExternalDatabase{Host: "db.example.com"},
		Messaging:  &v1alpha1.ExternalMessaging{Host: "mq.example.com"},
		Identity:   &v1alpha1.ExternalIdentity{},
	}), catalogue)

	for _, id := range []string{"postgresql", "rabbitmq", "keycloak"} {
		if n, ok := g.Node(id); !ok || !n.External {
			t.Errorf("Node(%s) = %+v, %v, want external", id, n, ok)
		}
	}
	for _, id := range []string{"traefik", "ilm-operator", "ilm-core", "common-credential-provider"} {
		if n, _ := g.Node(id); n.External {
			t.Errorf("Node(%s) is external", id)
		}
	}
	if slices.Contains(g.Edges, Edge{"keycloak", "postgresql"}) {
		t.Error("edge keycloak → postgresql is kept with an external Keycloak")
	}
	if !slices.Contains(g.Edges, Edge{"common-credential-provider", "postgresql"}) {
		t.Error("edge common-credential-provider → postgresql is missing with an external database")
	}
	if _, ok := g.Node("ilm-pgbouncer"); ok {
		t.Error("ilm-pgbouncer is shown with an external database")
	}
}

func TestBuildExternalDatabaseOnly(t *testing.T) {
	g := Build(appliance(&v1alpha1.PlatformSpec{Database: &v1alpha1.ExternalDatabase{Host: "db.example.com"}}), catalogue)
	if !slices.Contains(g.Edges, Edge{"keycloak", "postgresql"}) {
		t.Error("edge keycloak → postgresql is missing with the managed Keycloak")
	}
	if n, _ := g.Node("keycloak"); n.External {
		t.Error("keycloak is external with only an external database")
	}
}

func TestBuildHSMConnectors(t *testing.T) {
	g := Build(appliance(&v1alpha1.PlatformSpec{Components: chosen("x509-compliance-provider")},
		v1alpha1.HsmProfile{Name: "yubi-1"}, v1alpha1.HsmProfile{Name: "luna"}), catalogue)

	want := []string{"traefik", "ilm", "postgresql", "rabbitmq", "keycloak", "ilm-operator",
		"x509-compliance-provider", "hsm-yubi-1", "hsm-luna",
		"ilm-core", "ilm-auth", "ilm-scheduler", "ilm-api-gateway", "ilm-frontend", "ilm-opa", "ilm-pgbouncer"}
	if got := ids(g); !slices.Equal(got, want) {
		t.Errorf("nodes = %v, want %v", got, want)
	}
	n, ok := g.Node("hsm-yubi-1")
	if want := (Node{ID: "hsm-yubi-1", DisplayName: "HSM yubi-1", Kind: KindConnector}); !ok || n != want {
		t.Errorf("Node(hsm-yubi-1) = %+v, %v, want %+v", n, ok, want)
	}
	if got := g.Needs("hsm-yubi-1"); !slices.Equal(got, []string{"ilm"}) {
		t.Errorf("Needs(hsm-yubi-1) = %v, want [ilm]", got)
	}
	if got := WorkloadsOf("hsm-yubi-1"); len(got) != 1 || got[0].Namespace != "ilm-hsm" || got[0].Name != "hsm-yubi-1" {
		t.Errorf("WorkloadsOf(hsm-yubi-1) = %+v, want Deployment hsm-yubi-1 in ilm-hsm", got)
	}
}

// fixtureWorkload is a workload of the rendered platform: its pod-template labels, none for a custom resource.
type fixtureWorkload struct {
	Resource  string            `json:"resource"`
	Namespace string            `json:"namespace"`
	Name      string            `json:"name"`
	Labels    map[string]string `json:"labels"`
}

func loadWorkloads(t *testing.T) []fixtureWorkload {
	t.Helper()
	data, err := os.ReadFile("testdata/workloads.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var out []fixtureWorkload
	if err := yaml.UnmarshalStrict(data, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

// matches reports whether w names f and selects f's pods.
func (f fixtureWorkload) matches(w Workload) bool {
	if f.Resource != w.Resource || f.Namespace != w.Namespace || f.Name != w.Name {
		return false
	}
	for k, v := range w.Selector {
		if f.Labels != nil && f.Labels[k] != v {
			return false
		}
	}
	return true
}

func TestEveryInClusterNodeHasAWorkload(t *testing.T) {
	fixture := loadWorkloads(t)
	g := Build(appliance(&v1alpha1.PlatformSpec{Components: chosen("x509-compliance-provider", "common-credential-provider")},
		v1alpha1.HsmProfile{Name: "yubi-1"}), catalogue)

	for _, n := range g.Nodes {
		if n.ID == "ilm" {
			if got := WorkloadsOf(n.ID); len(got) != 0 {
				t.Errorf("WorkloadsOf(ilm) = %+v, want none", got)
			}
			continue
		}
		workloads := WorkloadsOf(n.ID)
		if len(workloads) == 0 {
			t.Errorf("node %s has no workload", n.ID)
		}
		for _, w := range workloads {
			if len(w.Selector) == 0 {
				t.Errorf("workload %+v of %s selects no pods", w, n.ID)
			}
			if !slices.ContainsFunc(fixture, func(f fixtureWorkload) bool { return f.matches(w) }) {
				t.Errorf("workload %+v of %s is not in the rendered platform", w, n.ID)
			}
		}
	}
}
