package cluster

import (
	"context"
	"errors"
	"fmt"
	"net/netip"

	configdoc "github.com/siderolabs/talos/pkg/machinery/config/config"
	"github.com/siderolabs/talos/pkg/machinery/config/types/cri"
	"github.com/siderolabs/talos/pkg/machinery/config/types/k8s"
	"github.com/siderolabs/talos/pkg/machinery/config/types/network"
	"github.com/siderolabs/talos/pkg/machinery/config/types/runtime"

	"github.com/OmniTrustILM/appliance-ng/api/v1alpha1"
	"github.com/OmniTrustILM/appliance-ng/internal/api/setupapi"
	"github.com/OmniTrustILM/appliance-ng/internal/machineconfig"
	"github.com/OmniTrustILM/appliance-ng/internal/nodeconfig"
	"github.com/OmniTrustILM/appliance-ng/internal/peer"
)

// clusterFacts is what a joining node's configuration takes from the running configuration of the leader's node, a
// voting node: generation cannot derive the issuer from the endpoint, which moved to the cluster address.
type clusterFacts struct {
	name, endpoint, issuer, installer, kubernetes string
	sans                                          []string
	// ca is the CA zot's certificates are issued by, which the node's own zot is trusted with.
	ca []byte
	// hosts are the hosts entries that resolve the endpoint's external name without DNS.
	hosts []*network.StaticHostConfigV1Alpha1
}

// factKinds are the kinds of the documents clusterFacts are read from.
var factKinds = []string{
	k8s.KubeClusterConfig, k8s.KubeAPIServerConfig, k8s.KubeServiceAccountConfig, runtime.UnattendedInstallConfigKind,
	cri.RegistryTLSConfig, network.StaticHostKind,
}

// facts reads clusterFacts from the running configuration of the local node.
func (j *Joins) facts(ctx context.Context) (clusterFacts, error) {
	nodes, err := j.deps.Nodes(ctx)
	if err != nil {
		return clusterFacts{}, fmt.Errorf("reach the Talos API: %w", err)
	}
	local := nodes.Local()
	docs, err := local.Documents(ctx, factKinds...)
	if err != nil {
		return clusterFacts{}, fmt.Errorf("read the running configuration: %w", err)
	}
	var f clusterFacts
	for _, doc := range docs {
		readFact(&f, doc)
	}
	if f.endpoint == "" || f.issuer == "" || f.installer == "" || len(f.ca) == 0 {
		return clusterFacts{}, errors.New("the running configuration lacks the endpoint, the issuer, the installer or the registry CA")
	}
	if _, f.kubernetes, err = local.Versions(ctx); err != nil {
		return clusterFacts{}, err
	}
	return f, nil
}

// readFact reads what doc holds of the clusterFacts into f; of the registry TLS documents, the node's own zot's.
func readFact(f *clusterFacts, doc configdoc.Document) {
	switch d := doc.(type) {
	case *k8s.KubeClusterConfigV1Alpha1:
		f.name = d.ClusterName()
		if u := d.ClusterEndpoint(); u != nil {
			f.endpoint = u.String()
		}
	case *k8s.KubeAPIServerConfigV1Alpha1:
		f.sans = d.PodCertExtraSANs
	case *k8s.KubeServiceAccountConfigV1Alpha1:
		f.issuer = d.ServiceIssuer.IssuerURL.String()
	case *runtime.UnattendedInstallConfigV1Alpha1:
		f.installer = d.InstallerImage()
	case *cri.RegistryTLSConfigV1Alpha1:
		if d.MetaName == nodeconfig.MirrorHost || len(f.ca) == 0 {
			f.ca = []byte(d.TLSCA)
		}
	case *network.StaticHostConfigV1Alpha1:
		f.hosts = append(f.hosts, d)
	}
}

// joinConfig returns the machine configuration of n, signed in with s: the cluster's secrets and facts, the voting
// nodes' zot, the node's identity and the disk and network it reports. The node is asked again right before, so that
// a node of another release is refused once more and its data disk is current.
func (j *Joins) joinConfig(ctx context.Context, n *v1alpha1.JoiningNode, s *signIn) ([]byte, error) {
	facts, err := j.facts(ctx)
	if err != nil {
		return nil, err
	}
	info, err := s.session.Info(ctx)
	if err != nil {
		return nil, err
	}
	if err := j.checkRelease(ctx, info, facts.installer); err != nil {
		return nil, err
	}
	a, err := appliance(ctx, j.deps.Client)
	if err != nil {
		return nil, err
	}
	in, err := joinInput(n, facts, info, a)
	if err != nil {
		return nil, err
	}
	voters, err := peer.VotingNodes(ctx, j.deps.Client, a)
	if err != nil {
		return nil, err
	}
	// The credentials live only for this call and reach the node only over its pinned sign-in.
	if in.Secrets, err = j.deps.Secrets(ctx, a); err != nil {
		return nil, err
	}
	in.Mirrors.Upstreams = j.deps.Upstreams
	for _, v := range voters {
		in.Mirrors.Voting = append(in.Mirrors.Voting, v.Address)
	}
	nodes, err := j.deps.Nodes(ctx)
	if err != nil {
		return nil, fmt.Errorf("reach the Talos API: %w", err)
	}
	// The bundle lives only for this call.
	bundle, err := nodes.SecretsBundle(ctx)
	if err != nil {
		return nil, err
	}
	config, err := machineconfig.Join(bundle, in)
	if err != nil {
		return nil, fmt.Errorf("generate the configuration of node %s: %w", n.HostName, err)
	}
	return config, nil
}

// joinInput returns the input of n's configuration from the cluster's facts, what the node reports and the
// Appliance's name and time servers and proxy; the node's own servers when the Appliance names none.
func joinInput(n *v1alpha1.JoiningNode, facts clusterFacts, info setupapi.JoinInfo, a *v1alpha1.Appliance) (machineconfig.JoinInput, error) {
	in := machineconfig.JoinInput{
		Role: n.Role, ClusterName: facts.name, HostName: n.HostName, Endpoint: facts.endpoint,
		ServiceAccountIssuer: facts.issuer, CertSANs: facts.sans, InstallerImage: facts.installer,
		KubernetesVersion: facts.kubernetes, TrustedCA: facts.ca, NTP: a.Spec.NTP.Servers, StaticHosts: facts.hosts,
		Proxy: nodeconfig.ProxyOf(a.Spec.Proxy),
	}
	if info.Link != nil {
		in.Link = *info.Link
	}
	if info.Network.Address != nil {
		if prefix, err := netip.ParsePrefix(*info.Network.Address); err == nil {
			in.NodeIP = prefix.Addr()
		}
	}
	for _, d := range info.Disks {
		if d.Data && !d.System && d.Id != nil {
			in.DataDisk = *d.Id
		}
	}
	dns := a.Spec.DNS.Servers
	if len(dns) == 0 && info.Network.Dns != nil {
		dns = *info.Network.Dns
	}
	for _, s := range dns {
		addr, err := netip.ParseAddr(s)
		if err != nil {
			return in, fmt.Errorf("DNS server %q is not an IP address", s)
		}
		in.DNS = append(in.DNS, addr)
	}
	if len(in.NTP) == 0 && info.Network.Ntp != nil {
		in.NTP = *info.Network.Ntp
	}
	return in, withStaticAddress(&in, n)
}

// withStaticAddress sets the static address and the gateway of n in in.
func withStaticAddress(in *machineconfig.JoinInput, n *v1alpha1.JoiningNode) error {
	if n.Address == "" {
		return nil
	}
	prefix, err := netip.ParsePrefix(n.Address)
	if err != nil {
		return fmt.Errorf("address %q is not in CIDR notation", n.Address)
	}
	in.Address = prefix
	if n.Gateway != "" {
		if in.Gateway, err = netip.ParseAddr(n.Gateway); err != nil {
			return fmt.Errorf("gateway %q is not an IP address", n.Gateway)
		}
	}
	return nil
}
