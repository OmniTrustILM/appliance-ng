package addons

import (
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
// leave a lost node early, the CloudNativePG operator runs on two voting nodes, or the one there is, zot's certificate
// covers each voting node's address and CoreDNS is spread over them again when their number changes.
func ClusterPatches(voting []netip.Addr) []Patch {
	patches := make([]Patch, 0, len(singleReplica)+3)
	for _, d := range singleReplica {
		patches = append(patches, Patch{Kind: "Deployment", Namespace: d.namespace, Name: d.name, Apply: tolerateUnreachable})
	}
	return append(patches,
		Patch{Kind: "Deployment", Namespace: "cnpg-system", Name: "cnpg-controller-manager", Apply: onVotingNodes(min(2, max(1, len(voting))))},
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

// onVotingNodes returns the patch that runs a Deployment with replicas replicas, each on another voting node. Only the
// replicas of one revision repel each other, and a rollout replaces one replica at a time without a surge, so that it
// never waits for a node.
func onVotingNodes(replicas int) func(obj map[string]any) error {
	return func(obj map[string]any) error { return spreadOverVotingNodes(obj, replicas) }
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
