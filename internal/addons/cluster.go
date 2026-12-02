package addons

import (
	"fmt"
	"net/netip"
	"slices"
	"strconv"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// VotingNodesAnnotation is the annotation of CoreDNS's pod template with the number of voting nodes, so that a change
// of it rolls CoreDNS out and spreads it over the nodes again.
const VotingNodesAnnotation = "appliance.otilm.com/voting-nodes"

const (
	controlPlaneLabel = "node-role.kubernetes.io/control-plane"
	hostnameLabel     = "kubernetes.io/hostname"
	// unreachableSeconds is how long a single-replica add-on stays on a node that stopped reporting, instead of the
	// default 300 s.
	unreachableSeconds = 60
)

// certManager names cert-manager's namespace and the Deployments of its parts.
const certManager = "cert-manager"

// singleReplica are the Deployments of the add-ons that run one replica and are not on ILM's request path.
var singleReplica = []struct{ namespace, name string }{
	{certManager, certManager},
	{certManager, certManager + "-cainjector"},
	{certManager, certManager + "-webhook"},
	{"rabbitmq-system", "rabbitmq-cluster-operator"},
	{"rabbitmq-system", "messaging-topology-operator"},
	{"keycloak", "keycloak-operator"},
	{"ilm-operator-system", "ilm-operator-controller-manager"},
}

// ClusterPatches returns the patches that place the add-ons on the voting nodes at voting: the single-replica add-ons
// leave a lost node early, the CloudNativePG operator runs on two voting nodes, or the one there is, and drops a
// connection to a lost API server early, zot's certificate covers each voting node's address and CoreDNS is spread
// over them again when their number changes.
func ClusterPatches(voting []netip.Addr) []Patch {
	patches := make([]Patch, 0, len(singleReplica)+3)
	for _, d := range singleReplica {
		patches = append(patches, Patch{Kind: "Deployment", Namespace: d.namespace, Name: d.name, Apply: tolerateUnreachable})
	}
	return append(patches,
		Patch{Kind: "Deployment", Namespace: "cnpg-system", Name: "cnpg-controller-manager", Apply: cnpgOperator(min(2, max(1, len(voting))))},
		Patch{Kind: "Certificate", Namespace: "appliance-system", Name: "zot-tls", Apply: zotAddresses(voting)},
		Patch{Kind: "Deployment", Namespace: "kube-system", Name: "coredns", Apply: votingCount(len(voting))},
	)
}

// tolerateUnreachable adds to the pod template of a Deployment the toleration of an unreachable node for
// unreachableSeconds.
func tolerateUnreachable(obj map[string]any) error {
	tolerations, _, err := unstructured.NestedSlice(obj, "spec", "template", "spec", "tolerations")
	if err != nil {
		return err
	}
	tolerations = append(tolerations, map[string]any{
		"key": "node.kubernetes.io/unreachable", "operator": "Exists", "effect": "NoExecute",
		"tolerationSeconds": int64(unreachableSeconds),
	})
	return unstructured.SetNestedSlice(obj, tolerations, "spec", "template", "spec", "tolerations")
}

// http2Timeouts make client-go check an idle HTTP/2 connection to the API server after 10 s and drop it when its ping
// is not answered in 5 s, instead of 30 s and 15 s: a connection to a lost node's API server is not cut otherwise.
func http2Timeouts() []any {
	return []any{
		map[string]any{"name": "HTTP2_READ_IDLE_TIMEOUT_SECONDS", "value": "10"},
		map[string]any{"name": "HTTP2_PING_TIMEOUT_SECONDS", "value": "5"},
	}
}

// cnpgOperator returns the patch that runs the CloudNativePG operator with replicas replicas, each on another voting
// node, with the http2Timeouts. Only the replicas of one revision repel each other, and a rollout replaces one
// replica at a time without a surge, so that it never waits for a node.
func cnpgOperator(replicas int) func(obj map[string]any) error {
	return func(obj map[string]any) error {
		if err := spreadOverVotingNodes(obj, replicas); err != nil {
			return err
		}
		return addEnv(obj, http2Timeouts())
	}
}

// addEnv adds env to each container of the Deployment obj.
func addEnv(obj map[string]any, env []any) error {
	containers, _, err := unstructured.NestedSlice(obj, "spec", "template", "spec", "containers")
	if err != nil {
		return err
	}
	for i, c := range containers {
		container, ok := c.(map[string]any)
		if !ok {
			return fmt.Errorf("container %d is not an object", i)
		}
		vars, _, err := unstructured.NestedSlice(container, "env")
		if err != nil {
			return err
		}
		container["env"] = append(vars, env...)
	}
	return unstructured.SetNestedSlice(obj, containers, "spec", "template", "spec", "containers")
}

// spreadOverVotingNodes runs the Deployment obj with replicas replicas, each on another voting node.
func spreadOverVotingNodes(obj map[string]any, replicas int) error {
	labels, _, err := unstructured.NestedMap(obj, "spec", "selector", "matchLabels")
	if err != nil {
		return err
	}
	affinity := map[string]any{
		"nodeAffinity": map[string]any{
			"requiredDuringSchedulingIgnoredDuringExecution": map[string]any{
				"nodeSelectorTerms": []any{map[string]any{
					"matchExpressions": []any{map[string]any{"key": controlPlaneLabel, "operator": "Exists"}},
				}},
			},
		},
		"podAntiAffinity": map[string]any{
			"requiredDuringSchedulingIgnoredDuringExecution": []any{map[string]any{
				"topologyKey":    hostnameLabel,
				"labelSelector":  map[string]any{"matchLabels": labels},
				"matchLabelKeys": []any{"pod-template-hash"},
			}},
		},
	}
	strategy := map[string]any{
		"type": "RollingUpdate", "rollingUpdate": map[string]any{"maxSurge": int64(0), "maxUnavailable": int64(1)},
	}
	for _, f := range []struct {
		value any
		path  []string
	}{
		{int64(replicas), []string{"spec", "replicas"}},
		{strategy, []string{"spec", "strategy"}},
		{affinity, []string{"spec", "template", "spec", "affinity"}},
	} {
		if err := unstructured.SetNestedField(obj, f.value, f.path...); err != nil {
			return err
		}
	}
	return nil
}

// zotAddresses returns the patch that adds the voting nodes' addresses to the IP addresses of zot's Certificate.
func zotAddresses(voting []netip.Addr) func(obj map[string]any) error {
	return func(obj map[string]any) error {
		ips, _, err := unstructured.NestedStringSlice(obj, "spec", "ipAddresses")
		if err != nil {
			return err
		}
		sorted := slices.SortedFunc(slices.Values(voting), netip.Addr.Compare)
		for _, addr := range slices.Compact(sorted) {
			if !slices.Contains(ips, addr.String()) {
				ips = append(ips, addr.String())
			}
		}
		return unstructured.SetNestedStringSlice(obj, ips, "spec", "ipAddresses")
	}
}

// votingCount returns the patch that annotates a pod template with the number of voting nodes n.
func votingCount(n int) func(obj map[string]any) error {
	return func(obj map[string]any) error {
		return unstructured.SetNestedField(obj, strconv.Itoa(n), "spec", "template", "metadata", "annotations",
			VotingNodesAnnotation)
	}
}
