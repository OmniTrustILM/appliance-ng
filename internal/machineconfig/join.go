package machineconfig

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"slices"
	"strings"

	coreconfig "github.com/siderolabs/talos/pkg/machinery/config"
	"github.com/siderolabs/talos/pkg/machinery/config/config"
	"github.com/siderolabs/talos/pkg/machinery/config/configloader"
	"github.com/siderolabs/talos/pkg/machinery/config/configpatcher"
	"github.com/siderolabs/talos/pkg/machinery/config/container"
	"github.com/siderolabs/talos/pkg/machinery/config/encoder"
	"github.com/siderolabs/talos/pkg/machinery/config/generate"
	"github.com/siderolabs/talos/pkg/machinery/config/generate/secrets"
	"github.com/siderolabs/talos/pkg/machinery/config/machine"
	"github.com/siderolabs/talos/pkg/machinery/config/types/k8s"
	"github.com/siderolabs/talos/pkg/machinery/config/types/meta"
	"github.com/siderolabs/talos/pkg/machinery/config/types/network"
	"github.com/siderolabs/talos/pkg/machinery/config/types/runtime/extensions"
	"github.com/siderolabs/talos/pkg/machinery/config/validation"

	"github.com/OmniTrustILM/appliance-ng/api/v1alpha1"
	"github.com/OmniTrustILM/appliance-ng/internal/nodeconfig"
)

// JoinInput describes a node that joins a running cluster. The endpoint, issuer, certificate names, installer and CA
// are read from the running configuration. Secrets holds the registry credentials: a JoinInput is never logged.
type JoinInput struct {
	Role        v1alpha1.NodeRole
	ClusterName string
	// HostName is the fully qualified host name of the node.
	HostName string
	// Link is the interface that holds the node address; it gets the static address.
	Link string
	// Address is the static node address; the zero Prefix keeps the address DHCP delivers.
	Address netip.Prefix
	// NodeIP is the address DHCP delivers, which the no-proxy list holds when Address is unset.
	NodeIP  netip.Addr
	Gateway netip.Addr
	DNS     []netip.Addr
	NTP     []string
	// Proxy is the outbound HTTP proxy, if any.
	Proxy *Proxy
	// Secrets are the trusted CA certificates and the registry credentials of the running nodes.
	Secrets nodeconfig.Secrets
	// Endpoint is the cluster endpoint, at the cluster address.
	Endpoint string
	// StaticHosts are the hosts entries the voting nodes resolve the endpoint's external name with, none when DNS does.
	StaticHosts []*network.StaticHostConfigV1Alpha1
	// ServiceAccountIssuer and CertSANs are the voting nodes' service-account issuer and API server certificate names.
	ServiceAccountIssuer string
	CertSANs             []string
	InstallerImage       string
	// KubernetesVersion is the version the cluster runs; empty is the release's.
	KubernetesVersion string
	Mirrors           Mirrors
	// TrustedCA is the PEM CA the voting nodes' zot certificates are issued by.
	TrustedCA []byte
	// DataDisk is the serial, else the WWID, of the disk that takes the data volume; empty is the system disk.
	DataDisk string
}

// Mirrors are the registries a joining node pulls through the zot of the voting nodes.
type Mirrors struct {
	Upstreams []string
	Voting    []netip.Addr
}

// JoinRequestVersion is the format of the join request.
const JoinRequestVersion = 1

// JoinRequest is the join request at JoinPath: the node joins a cluster that another node bootstrapped.
type JoinRequest struct {
	Version int               `json:"version"`
	Role    v1alpha1.NodeRole `json:"role"`
}

// JoinRole returns the role of the join request data; a request it cannot read is a voting node's, which waits for
// etcd rather than idles.
func JoinRole(data []byte) v1alpha1.NodeRole {
	var req JoinRequest
	if json.Unmarshal(data, &req) == nil && req.Role == v1alpha1.NodeRoleWorker {
		return v1alpha1.NodeRoleWorker
	}
	return v1alpha1.NodeRoleVoting
}

func (in JoinInput) validate() error {
	switch {
	case in.Role != v1alpha1.NodeRoleVoting && in.Role != v1alpha1.NodeRoleWorker:
		return fmt.Errorf("role %q is neither voting nor worker", in.Role)
	case in.HostName == "" || in.InstallerImage == "" || in.Endpoint == "":
		return errors.New("host name, installer image and endpoint are required")
	case in.Role == v1alpha1.NodeRoleVoting && in.ServiceAccountIssuer == "":
		return errors.New("a voting node needs the service-account issuer")
	case len(in.Mirrors.Voting) == 0 || len(in.TrustedCA) == 0:
		return errors.New("the registry mirrors need a voting node and the CA")
	}
	if !in.Address.IsValid() {
		return nil
	}
	return checkNetwork(Input{Address: in.Address, Link: in.Link, Gateway: in.Gateway}, in.Address.Addr())
}

// Join returns the machine configuration of a node that joins the cluster of bundle: a voting node, a control
// plane that joins etcd, or a worker. It carries the node-loss detection timings and pulls through the voting
// nodes' zot. A worker has none of the control-plane documents, which Talos refuses on it.
func Join(bundle *secrets.Bundle, in JoinInput) ([]byte, error) {
	if bundle == nil {
		return nil, errors.New("the cluster's secrets are required")
	}
	if err := in.validate(); err != nil {
		return nil, err
	}
	voting := in.Role == v1alpha1.NodeRoleVoting
	// Talos adds the "v" of the image tag itself; a node reports the version with it.
	version := strings.TrimPrefix(in.KubernetesVersion, "v")
	if version == "" {
		version = kubernetesVersion
	}
	input, err := generate.NewInput(in.ClusterName, in.Endpoint, version,
		generate.WithSecretsBundle(bundle), generate.WithAllowSchedulingOnControlPlanes(true))
	if err != nil {
		return nil, fmt.Errorf("prepare input: %w", err)
	}
	machineType := machine.TypeWorker
	if voting {
		machineType = machine.TypeControlPlane
	}
	base, err := input.Config(machineType)
	if err != nil {
		return nil, fmt.Errorf("generate configuration: %w", err)
	}
	patches, err := joinPatches(base, in)
	if err != nil {
		return nil, err
	}
	patched, err := configpatcher.Apply(configpatcher.WithConfig(base), patches)
	if err != nil {
		return nil, fmt.Errorf("apply patches: %w", err)
	}
	cfg, err := patched.Config()
	if err != nil {
		return nil, fmt.Errorf("read patched configuration: %w", err)
	}
	if voting {
		if cfg, err = withClusterIdentity(cfg, in); err != nil {
			return nil, err
		}
	}
	return encodeValid(cfg)
}

// controlPlaneTemplates are the embedded patches only a voting node takes.
var controlPlaneTemplates = []string{"cluster.yaml", "talos-api-access.yaml"}

// newNodeTemplates are the embedded patches the cluster leaves out of a joining node's configuration: the node adds
// the encryption of its volumes itself, with its own passphrase and in the mode its TPM allows.
var newNodeTemplates = []string{"encryption.yaml"}

// joinPatches returns the patches of a joining node: the embedded ones its role takes, its node settings with the
// proxy, the trusted CA certificates and the registry credentials, the registry mirrors, the hosts entries of the
// endpoint and the node-loss detection timings of base.
func joinPatches(base coreconfig.Provider, in JoinInput) ([]configpatcher.Patch, error) {
	voting := in.Role == v1alpha1.NodeRoleVoting
	embedded, err := loadPatches(Input{InstallerImage: in.InstallerImage, DataDisk: in.DataDisk}, func(name string) bool {
		return !slices.Contains(newNodeTemplates, name) && (voting || !slices.Contains(controlPlaneTemplates, name))
	})
	if err != nil {
		return nil, err
	}
	nodeIP := in.NodeIP
	if in.Address.IsValid() {
		nodeIP = in.Address.Addr()
	}
	settings, err := nodePatches(Input{
		HostName: in.HostName, Link: in.Link, Address: in.Address, Gateway: in.Gateway, DNS: in.DNS, NTP: in.NTP,
		NodeIP: addrString(nodeIP), Proxy: in.Proxy, Mirrors: in.Mirrors.Voting,
	})
	if err != nil {
		return nil, err
	}
	docs := append(nodeconfig.SecretDocuments(in.Secrets), nodeconfig.RegistryMirrors(in.TrustedCA, in.Mirrors.Upstreams, in.Mirrors.Voting)...)
	mirrors, err := documentPatches(docs)
	if err != nil {
		return nil, err
	}
	hosts := make([]config.Document, len(in.StaticHosts))
	for i, h := range in.StaticHosts {
		hosts[i] = h
	}
	hostPatches, err := documentPatches(hosts)
	if err != nil {
		return nil, err
	}
	timings, err := configpatcher.LoadPatch(nodeconfig.NodeDetectionPatch(base.Documents(), voting))
	if err != nil {
		return nil, fmt.Errorf("load node detection patch: %w", err)
	}
	return slices.Concat(embedded, settings, mirrors, hostPatches, []configpatcher.Patch{timings}), nil
}

// addrString returns addr as a string, empty for the zero address.
func addrString(addr netip.Addr) string {
	if !addr.IsValid() {
		return ""
	}
	return addr.String()
}

// withClusterIdentity returns cfg with the cluster's service-account issuer and API server certificate names, which
// generation would otherwise derive from the endpoint.
func withClusterIdentity(cfg coreconfig.Provider, in JoinInput) (coreconfig.Provider, error) {
	issuer, err := url.Parse(in.ServiceAccountIssuer)
	if err != nil {
		return nil, fmt.Errorf("the service-account issuer: %w", err)
	}
	docs := make([]config.Document, 0, len(cfg.Documents()))
	for _, doc := range cfg.Documents() {
		switch d := doc.(type) {
		case *k8s.KubeServiceAccountConfigV1Alpha1:
			d = d.DeepCopy()
			d.ServiceIssuer.IssuerURL = meta.URL{URL: issuer}
			doc = d
		case *k8s.KubeAPIServerConfigV1Alpha1:
			d = d.DeepCopy()
			d.PodCertExtraSANs = slices.Clone(in.CertSANs)
			doc = d
		}
		docs = append(docs, doc)
	}
	out, err := container.New(docs...)
	if err != nil {
		return nil, fmt.Errorf("assemble configuration: %w", err)
	}
	return out, nil
}

// encodeValid validates cfg strictly for a bare-metal node and encodes it.
func encodeValid(cfg coreconfig.Provider) ([]byte, error) {
	if _, err := cfg.ValidateAsClient(metalMode{}, validation.WithStrict()); err != nil {
		return nil, fmt.Errorf("validate configuration: %w", err)
	}
	out, err := cfg.EncodeBytes(encoder.WithComments(encoder.CommentsDisabled))
	if err != nil {
		return nil, fmt.Errorf("encode configuration: %w", err)
	}
	return out, nil
}

// WithJoinRequest returns the configuration data with the join request mounted into the first-boot service, and
// the role of its machine type. It refuses data that does not load or already configures the first-boot service.
func WithJoinRequest(data []byte) ([]byte, v1alpha1.NodeRole, error) {
	cfg, err := configloader.NewFromBytes(data)
	if err != nil {
		return nil, "", errors.New("the configuration does not load")
	}
	if cfg.Machine() == nil || cfg.K8sClusterConfig() == nil || cfg.K8sClusterConfig().ClusterEndpoint() == nil {
		return nil, "", errors.New("the configuration names no machine or cluster endpoint")
	}
	role := v1alpha1.NodeRoleWorker
	if cfg.Machine().Type().IsControlPlane() {
		role = v1alpha1.NodeRoleVoting
	}
	docs := cfg.Documents()
	for _, doc := range docs {
		if s, ok := doc.(*extensions.ServiceConfigV1Alpha1); ok && s.ServiceName == HandoverService {
			return nil, "", errors.New("the configuration already configures the first-boot service")
		}
	}
	request, err := json.Marshal(JoinRequest{Version: JoinRequestVersion, Role: role})
	if err != nil {
		return nil, "", err
	}
	service := extensions.NewServicesConfigV1Alpha1()
	service.ServiceName = HandoverService
	service.ServiceConfigFiles = extensions.ConfigFileList{{ConfigFileContent: string(request), ConfigFileMountPath: JoinPath}}
	marked, err := container.New(append(slices.Clone(docs), service)...)
	if err != nil {
		return nil, "", errors.New("the configuration does not take the join request")
	}
	out, err := encodeValid(marked)
	if err != nil {
		return nil, "", errors.New("the configuration is not valid")
	}
	return out, role, nil
}
