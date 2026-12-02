package cluster

import (
	"context"
	"fmt"
	"net/url"
	"slices"

	configdoc "github.com/siderolabs/talos/pkg/machinery/config/config"
	"github.com/siderolabs/talos/pkg/machinery/config/types/k8s"
	"github.com/siderolabs/talos/pkg/machinery/config/types/meta"
	"github.com/siderolabs/talos/pkg/machinery/config/types/network"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/OmniTrustILM/appliance-ng/api/v1alpha1"
	"github.com/OmniTrustILM/appliance-ng/internal/machineconfig"
	"github.com/OmniTrustILM/appliance-ng/internal/peer"
	"github.com/OmniTrustILM/appliance-ng/internal/talos"
)

// configHash is the annotation of a static pod's mirror pod that changes when Talos renders the pod again.
const configHash = "kubernetes.io/config.hash"

// endpointKinds are the kinds of the documents an address change edits.
var endpointKinds = []string{k8s.KubeClusterConfig, k8s.KubeAPIServerConfig, network.StaticHostKind}

// setEndpoint gives every node that runs the cluster endpoint at the address, the address among its API server's
// certificate names and, for an external name with an address, a hosts entry for it, in one apply per node. The
// apply restarts a voting node's API server; the next voting node is changed once it serves again, so that the
// others keep serving meanwhile, and the change ends once the last one does. A voting node that runs the endpoint
// already is waited for too, as a resumed change may have applied it just before.
func (j *Addresses) setEndpoint(ctx context.Context, a *v1alpha1.Appliance, address v1alpha1.ClusterAddress) error {
	nodes, err := j.deps.Nodes(ctx)
	if err != nil {
		return fmt.Errorf("reach the Talos API: %w", err)
	}
	list := &corev1.NodeList{}
	if err := j.deps.Client.List(ctx, list); err != nil {
		return fmt.Errorf("list the nodes: %w", err)
	}
	pass := endpointPass{j: j, nodes: nodes, own: ownAddresses(a, list.Items), address: address}
	for _, entry := range a.Spec.Cluster.Nodes {
		if kn := peer.KubeNode(list.Items, entry); kn != nil {
			if err := pass.node(ctx, kn.Name, entry.Voting()); err != nil {
				return err
			}
		}
	}
	if pass.last != nil {
		return j.waitAPIServer(ctx, *pass.last)
	}
	return nil
}

// endpointPass is a pass of setEndpoint over the nodes.
type endpointPass struct {
	j       *Addresses
	nodes   talos.Cluster
	own     []string
	address v1alpha1.ClusterAddress
	// last is the API server of the voting node passed last, until it serves.
	last *apiServer
}

// apiServer is the API server of a node, the config hash of its mirror pod before a change and whether the change
// restarts it.
type apiServer struct {
	node, hash string
	restart    bool
}

// node changes the node named name, a voting node when voting, once the API server of the voting node passed last
// serves.
func (p *endpointPass) node(ctx context.Context, name string, voting bool) error {
	if p.last != nil && voting {
		if err := p.j.waitAPIServer(ctx, *p.last); err != nil {
			return err
		}
		p.last = nil
	}
	before, err := p.j.apiServerHash(ctx, name)
	if err != nil {
		return err
	}
	restart, err := p.j.applyEndpoint(ctx, p.nodes.Node(name), p.own, p.address)
	if err != nil {
		return fmt.Errorf("change the endpoint of node %s: %w", name, err)
	}
	if voting {
		p.last = &apiServer{node: name, hash: before, restart: restart}
	}
	return nil
}

// ownAddresses returns the addresses of the nodes of a, static or among nodes: an endpoint at one of them is a
// node's own, which stays among the certificate names.
func ownAddresses(a *v1alpha1.Appliance, nodes []corev1.Node) []string {
	var own []string
	for _, addr := range nodeAddresses(a) {
		own = append(own, addr.String())
	}
	for _, n := range nodes {
		for _, addr := range n.Status.Addresses {
			if addr.Type == corev1.NodeInternalIP {
				own = append(own, addr.Address)
			}
		}
	}
	return own
}

// applyEndpoint changes the documents of tn for address and reports whether that restarts its API server: a change
// of the hosts entries alone does not.
func (j *Addresses) applyEndpoint(ctx context.Context, tn talos.Node, own []string, address v1alpha1.ClusterAddress) (bool, error) {
	running, err := tn.Documents(ctx, endpointKinds...)
	if err != nil {
		return false, err
	}
	replace, remove, err := addressDocuments(running, own, address)
	if err != nil || len(replace) == 0 && len(remove) == 0 {
		return false, err
	}
	if err := tn.ReplaceDocuments(ctx, replace, remove); err != nil {
		return false, err
	}
	j.deps.Log.Info("cluster endpoint applied", "endpoint", machineconfig.Endpoint(address.Host()), "removed", remove)
	return slices.ContainsFunc(replace, func(d configdoc.Document) bool { return d.Kind() != network.StaticHostKind }), nil
}

// addressDocuments returns the documents of running to replace or add, and the IDs of those to remove, for the
// cluster to be reached at address. The previous endpoint's host leaves the certificate names and the hosts
// entries unless it is one of the nodes' own addresses, own.
func addressDocuments(running []configdoc.Document, own []string, address v1alpha1.ClusterAddress) ([]configdoc.Document, []string, error) {
	host := address.Host()
	endpoint, err := url.Parse(machineconfig.Endpoint(host))
	if err != nil {
		return nil, nil, fmt.Errorf("the endpoint of %s: %w", host, err)
	}
	stale := staleHost(running, own, host)
	desired := staticHost(address)
	var replace []configdoc.Document
	var remove []string
	for _, doc := range running {
		var changed configdoc.Document
		switch d := doc.(type) {
		case *k8s.KubeClusterConfigV1Alpha1:
			changed = withEndpoint(d, endpoint)
		case *k8s.KubeAPIServerConfigV1Alpha1:
			changed = withSAN(d, stale, host)
		case *network.StaticHostConfigV1Alpha1:
			if desired != nil && d.MetaName == desired.MetaName && slices.Equal(d.Hostnames, desired.Hostnames) {
				desired = nil
			} else if slices.Contains(d.Hostnames, host) || stale != "" && slices.Contains(d.Hostnames, stale) {
				remove = append(remove, talos.DocumentID(d))
			}
		}
		if changed != nil {
			replace = append(replace, changed)
		}
	}
	if desired != nil {
		replace = append(replace, desired)
	}
	return replace, remove, nil
}

// staleHost returns the host of the endpoint among running when it is neither host nor one of own, "" otherwise.
func staleHost(running []configdoc.Document, own []string, host string) string {
	for _, doc := range running {
		if c, ok := doc.(*k8s.KubeClusterConfigV1Alpha1); ok && c.ClusterEndpoint() != nil {
			if previous := c.ClusterEndpoint().Hostname(); previous != host && !slices.Contains(own, previous) {
				return previous
			}
		}
	}
	return ""
}

// staticHost returns the hosts entry of an external name with an address, nil for any other address.
func staticHost(address v1alpha1.ClusterAddress) *network.StaticHostConfigV1Alpha1 {
	if address.External == "" || address.ExternalAddress == "" {
		return nil
	}
	doc := network.NewStaticHostConfigV1Alpha1(address.ExternalAddress)
	doc.Hostnames = []string{address.External}
	return doc
}

// withEndpoint returns a copy of c with endpoint, or nil when c has it.
func withEndpoint(c *k8s.KubeClusterConfigV1Alpha1, endpoint *url.URL) configdoc.Document {
	if current := c.ClusterEndpoint(); current != nil && current.Host == endpoint.Host {
		return nil
	}
	out := c.DeepCopy()
	out.ClusterEndpointConfig = meta.URL{URL: endpoint}
	return out
}

// withSAN returns a copy of c whose extra certificate names hold host and not stale, or nil when they do.
func withSAN(c *k8s.KubeAPIServerConfigV1Alpha1, stale, host string) configdoc.Document {
	sans := slices.DeleteFunc(slices.Clone(c.PodCertExtraSANs), func(s string) bool { return s == stale })
	if !slices.Contains(sans, host) {
		sans = append(sans, host)
	}
	if slices.Equal(sans, c.PodCertExtraSANs) {
		return nil
	}
	out := c.DeepCopy()
	out.PodCertExtraSANs = sans
	return out
}

// apiServerHash returns the config hash of the mirror pod of node's API server; "" while there is none.
func (j *Addresses) apiServerHash(ctx context.Context, node string) (string, error) {
	pod, err := j.apiServerPod(ctx, node)
	if err != nil || pod == nil {
		return "", err
	}
	return pod.Annotations[configHash], nil
}

func (j *Addresses) apiServerPod(ctx context.Context, node string) (*corev1.Pod, error) {
	pod := &corev1.Pod{}
	err := j.deps.Client.Get(ctx, client.ObjectKey{Namespace: apiServerNamespace, Name: "kube-apiserver-" + node}, pod)
	switch {
	case apierrors.IsNotFound(err):
		return nil, nil
	case err != nil:
		return nil, fmt.Errorf("read the API server pod of node %s: %w", node, err)
	}
	return pod, nil
}

// waitAPIServer waits until the API server s is ready, and when its change restarts it, runs with another
// configuration than before.
func (j *Addresses) waitAPIServer(ctx context.Context, s apiServer) error {
	err := j.poll(ctx, j.deps.ReadyTimeout, func(ctx context.Context) bool {
		pod, err := j.apiServerPod(ctx, s.node)
		return err == nil && pod != nil && (!s.restart || pod.Annotations[configHash] != s.hash) && podReady(pod)
	})
	if err != nil {
		return &Error{Reason: ReasonNotReady, err: fmt.Errorf("the API server of node %s: %w", s.node, err)}
	}
	return nil
}

func podReady(pod *corev1.Pod) bool {
	return slices.ContainsFunc(pod.Status.Conditions, func(c corev1.PodCondition) bool {
		return c.Type == corev1.PodReady && c.Status == corev1.ConditionTrue
	})
}
