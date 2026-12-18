package diagnostics

import (
	"strings"

	"github.com/OmniTrustILM/appliance-ng/internal/hsm"
	"github.com/OmniTrustILM/appliance-ng/internal/platform"
)

// Resources of Workload.Resource.
const (
	ResourceDeployments  = "deployments"
	ResourceStatefulSets = "statefulsets"
	ResourceDaemonSets   = "daemonsets"
	ResourceCNPGClusters = "clusters.postgresql.cnpg.io"
)

// Workload is an object that runs the pods of a component: its namespace, its resource, its name and the labels of
// its pods.
type Workload struct {
	Namespace, Resource, Name string
	Selector                  map[string]string
}

// Labels the ILM operator selects the pods of a component of the Platform and of a Connector by.
const (
	nameLabel      = "app.kubernetes.io/name"
	instanceLabel  = "app.kubernetes.io/instance"
	componentLabel = "app.kubernetes.io/component"
	connectorLabel = "otilm.com/connector"
)

// ilmProgram is the Deployment the ILM operator renders for the program name of the Platform.
func ilmProgram(name string) []Workload {
	return []Workload{{Namespace: platform.Namespace, Resource: ResourceDeployments, Name: name,
		Selector: map[string]string{nameLabel: name, instanceLabel: platform.Name}}}
}

// platformWorkloads are the workloads of the in-cluster platform nodes and of the rows of the ilm box.
var platformWorkloads = map[string][]Workload{
	NodeTraefik: {{Namespace: "traefik", Resource: ResourceDaemonSets, Name: "traefik",
		Selector: map[string]string{nameLabel: "traefik", instanceLabel: "traefik-traefik"}}},
	NodePostgreSQL: {{Namespace: platform.Namespace, Resource: ResourceCNPGClusters, Name: platform.DatabaseCluster,
		Selector: map[string]string{"cnpg.io/cluster": platform.DatabaseCluster, "cnpg.io/podRole": "instance"}}},
	NodeRabbitMQ: {{Namespace: platform.Namespace, Resource: ResourceStatefulSets, Name: platform.Name + "-messaging-server",
		Selector: map[string]string{nameLabel: platform.Name + "-messaging"}}},
	NodeKeycloak: {{Namespace: platform.Namespace, Resource: ResourceStatefulSets, Name: platform.Name + "-keycloak",
		Selector: map[string]string{"app": "keycloak", instanceLabel: platform.Name + "-keycloak"}}},
	NodeOperator: {{Namespace: platform.OperatorNamespace, Resource: ResourceDeployments, Name: platform.OperatorDeployment,
		Selector: map[string]string{nameLabel: "ilm-operator", "control-plane": "controller-manager"}}},
	RowCore:       ilmProgram("core"),
	RowAuth:       ilmProgram("auth"),
	RowScheduler:  ilmProgram("scheduler"),
	RowAPIGateway: ilmProgram("api-gateway"),
	RowFrontend:   ilmProgram("fe-administrator"),
	RowOPA:        ilmProgram("auth-opa-policies"),
	RowPgBouncer: {{Namespace: platform.Namespace, Resource: ResourceDeployments, Name: platform.DatabaseCluster + "-pooler",
		Selector: map[string]string{"cnpg.io/poolerName": platform.DatabaseCluster + "-pooler"}}},
}

// WorkloadsOf returns the workloads of the node id of the graph: none for the ilm box, the Deployment of an HSM
// connector in the HSM namespace, and that of a catalogue connector in the platform namespace for any id that names no
// platform node. An external service has no workloads; the caller checks Node.External.
func WorkloadsOf(id string) []Workload {
	if id == NodeILM {
		return nil
	}
	if w, ok := platformWorkloads[id]; ok {
		return w
	}
	namespace := platform.Namespace
	if strings.HasPrefix(id, hsmNodePrefix) {
		namespace = hsm.Namespace
	}
	return []Workload{{Namespace: namespace, Resource: ResourceDeployments, Name: id,
		Selector: map[string]string{nameLabel: id, componentLabel: "connector", connectorLabel: id}}}
}
