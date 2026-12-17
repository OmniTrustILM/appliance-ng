package diagnostics

import (
	"slices"

	"github.com/OmniTrustILM/appliance-ng/api/v1alpha1"
	"github.com/OmniTrustILM/appliance-ng/internal/release"
)

// Kind is what a node of the map is.
type Kind string

// Kinds of Node.
const (
	KindEdge      Kind = "edge"
	KindILM       Kind = "ilm"
	KindService   Kind = "service"
	KindOperator  Kind = "operator"
	KindConnector Kind = "connector"
)

// GroupILM is the Group of the rows of the ilm box: the programs that make up ILM.
const GroupILM = "ilm"

// Ids of the fixed nodes and of the rows of the ilm box.
const (
	NodeTraefik    = "traefik"
	NodeILM        = "ilm"
	NodePostgreSQL = "postgresql"
	NodeRabbitMQ   = "rabbitmq"
	NodeKeycloak   = "keycloak"
	NodeOperator   = "ilm-operator"
	RowCore        = "ilm-core"
	RowAuth        = "ilm-auth"
	RowScheduler   = "ilm-scheduler"
	RowAPIGateway  = "ilm-api-gateway"
	RowFrontend    = "ilm-frontend"
	RowOPA         = "ilm-opa"
	RowPgBouncer   = "ilm-pgbouncer"
)

// hsmNodePrefix starts the id of the node of an HSM profile's connector, which is also its Deployment's name.
const hsmNodePrefix = "hsm-"

// Node is a component on the map, or a row of the ilm box when Group is GroupILM.
type Node struct {
	ID, DisplayName string
	Kind            Kind
	// External is a service the platform uses but does not run.
	External bool
	Group    string
}

// Edge points from a component to one it needs.
type Edge struct {
	From, To string
}

// Graph is the map of the components the Appliance installs.
type Graph struct {
	Nodes []Node
	Edges []Edge
}

// row is a row of the ilm box.
func row(id, displayName string) Node {
	return Node{ID: id, DisplayName: displayName, Kind: KindILM, Group: GroupILM}
}

// Build returns the map of the components a installs with the connector catalogue of rel: the fixed nodes, then the
// chosen connectors in the Appliance's order, then the HSM connectors, then the rows of the ilm box.
func Build(a *v1alpha1.Appliance, rel *release.Manifest) Graph {
	ps := a.Spec.Platform
	if ps == nil {
		ps = &v1alpha1.PlatformSpec{}
	}
	externalDB, externalIdentity := ps.Database != nil, ps.Identity != nil

	g := Graph{
		Nodes: []Node{
			{ID: NodeTraefik, DisplayName: "Traefik", Kind: KindEdge},
			{ID: NodeILM, DisplayName: "ILM", Kind: KindILM},
			{ID: NodePostgreSQL, DisplayName: "PostgreSQL", Kind: KindService, External: externalDB},
			{ID: NodeRabbitMQ, DisplayName: "RabbitMQ", Kind: KindService, External: ps.Messaging != nil},
			{ID: NodeKeycloak, DisplayName: "Keycloak", Kind: KindService, External: externalIdentity},
			{ID: NodeOperator, DisplayName: "ILM operator", Kind: KindOperator},
		},
		Edges: []Edge{
			{NodeTraefik, NodeILM}, {NodeTraefik, NodeKeycloak},
			{NodeILM, NodePostgreSQL}, {NodeILM, NodeRabbitMQ}, {NodeILM, NodeKeycloak},
		},
	}
	if !externalIdentity {
		g.Edges = append(g.Edges, Edge{NodeKeycloak, NodePostgreSQL})
	}

	for _, component := range ps.Components {
		node := Node{ID: component.Name, DisplayName: component.Name, Kind: KindConnector}
		g.Edges = append(g.Edges, Edge{node.ID, NodeILM})
		if i := slices.IndexFunc(rel.Connectors, func(c release.Connector) bool { return c.Name == component.Name }); i >= 0 {
			node.DisplayName = rel.Connectors[i].DisplayName
			if rel.Connectors[i].Database != "" {
				g.Edges = append(g.Edges, Edge{node.ID, NodePostgreSQL})
			}
		}
		g.Nodes = append(g.Nodes, node)
	}
	for _, p := range a.Spec.Hsm {
		id := hsmNodePrefix + p.Name
		g.Nodes = append(g.Nodes, Node{ID: id, DisplayName: "HSM " + p.Name, Kind: KindConnector})
		g.Edges = append(g.Edges, Edge{id, NodeILM})
	}

	g.Nodes = append(g.Nodes,
		row(RowCore, "core"),
		row(RowAuth, "auth"),
		row(RowScheduler, "scheduler"),
		row(RowAPIGateway, "API gateway"),
		row(RowFrontend, "administrator frontend"),
		row(RowOPA, "OPA policies"),
	)
	if !externalDB {
		g.Nodes = append(g.Nodes, row(RowPgBouncer, "PgBouncer"))
	}
	return g
}

// Node returns the component id names; the ilm box is none.
func (g Graph) Node(id string) (Node, bool) {
	if id == NodeILM {
		return Node{}, false
	}
	i := slices.IndexFunc(g.Nodes, func(n Node) bool { return n.ID == id })
	if i < 0 {
		return Node{}, false
	}
	return g.Nodes[i], true
}

// Needs returns the ids of the nodes id needs, in the order of the edges. A row of the ilm box needs what the box
// needs.
func (g Graph) Needs(id string) []string {
	if n, ok := g.Node(id); ok && n.Group == GroupILM {
		id = NodeILM
	}
	var out []string
	for _, e := range g.Edges {
		if e.From == id {
			out = append(out, e.To)
		}
	}
	return out
}
