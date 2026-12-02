package machineconfig

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	coreconfig "github.com/siderolabs/talos/pkg/machinery/config"
	"github.com/siderolabs/talos/pkg/machinery/config/config"
	"github.com/siderolabs/talos/pkg/machinery/config/configloader"
	"github.com/siderolabs/talos/pkg/machinery/config/encoder"
	"github.com/siderolabs/talos/pkg/machinery/config/generate/secrets"
	"github.com/siderolabs/talos/pkg/machinery/config/machine"
	"github.com/siderolabs/talos/pkg/machinery/config/types/cri"
	"github.com/siderolabs/talos/pkg/machinery/config/types/k8s"
	"github.com/siderolabs/talos/pkg/machinery/config/types/network"
	"github.com/siderolabs/talos/pkg/machinery/config/types/runtime"
	"github.com/siderolabs/talos/pkg/machinery/config/types/runtime/extensions"
	"github.com/siderolabs/talos/pkg/machinery/config/types/security"

	"github.com/OmniTrustILM/appliance-ng/api/v1alpha1"
	"github.com/OmniTrustILM/appliance-ng/internal/nodeconfig"
)

const (
	firstNodeIP    = "10.0.2.15"
	clusterAddress = "10.0.2.100"
)

// testCA is a PEM CA certificate standing in for the built-in CA.
var testCA = func() []byte {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		panic(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "ca"}, IsCA: true,
		NotBefore: time.Now(), NotAfter: time.Now().Add(time.Hour), BasicConstraintsValid: true}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		panic(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}()

// firstNode returns the configuration of a first node at firstNodeIP and the secrets bundle read from it, as the
// manager reads it from the running configuration.
func firstNode(t *testing.T) (coreconfig.Provider, *secrets.Bundle) {
	t.Helper()
	cfg, err := configloader.NewFromBytes(mustGenerate(t, Input{ClusterName: "ilm", NodeIP: firstNodeIP, InstallerImage: testInstaller}))
	if err != nil {
		t.Fatal(err)
	}
	bundle, err := secrets.NewBundleFromConfig(secrets.NewFixedClock(time.Now()), cfg)
	if err != nil {
		t.Fatal(err)
	}
	return cfg, bundle
}

func joinInput(role v1alpha1.NodeRole) JoinInput {
	return JoinInput{
		Role: role, ClusterName: "ilm", HostName: "ilm2.example.com", Link: "enp0s17",
		Address: netip.MustParsePrefix("10.0.2.16/24"), Gateway: netip.MustParseAddr("10.0.2.1"),
		DNS: []netip.Addr{netip.MustParseAddr("10.0.2.3")}, NTP: []string{"ntp.example.com"},
		Endpoint: Endpoint(clusterAddress), ServiceAccountIssuer: Endpoint(firstNodeIP),
		CertSANs: []string{firstNodeIP, clusterAddress}, InstallerImage: testInstaller,
		Mirrors:   Mirrors{Upstreams: []string{"ghcr.io", "docker.io"}, Voting: []netip.Addr{netip.MustParseAddr(firstNodeIP)}},
		TrustedCA: testCA,
	}
}

func mustJoin(t *testing.T, bundle *secrets.Bundle, in JoinInput) coreconfig.Provider {
	t.Helper()
	out, err := Join(bundle, in)
	if err != nil {
		t.Fatalf("Join: %v", err)
	}
	cfg, err := configloader.NewFromBytes(out)
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func documents[T config.Document](cfg coreconfig.Provider) []T {
	var out []T
	for _, doc := range cfg.Documents() {
		if d, ok := doc.(T); ok {
			out = append(out, d)
		}
	}
	return out
}

// TestJoinConfigHasNoBootstrap: a joining node gets the cluster's secrets and endpoint, never its own address as the
// endpoint, which first boot would bootstrap, and no hand-over of a first node.
func TestJoinConfigHasNoBootstrap(t *testing.T) {
	first, bundle := firstNode(t)
	for _, role := range []v1alpha1.NodeRole{v1alpha1.NodeRoleVoting, v1alpha1.NodeRoleWorker} {
		t.Run(string(role), func(t *testing.T) {
			cfg := mustJoin(t, bundle, joinInput(role))
			if got := cfg.K8sClusterConfig().ClusterEndpoint().String(); got != Endpoint(clusterAddress) {
				t.Errorf("endpoint %s, want the cluster's %s", got, Endpoint(clusterAddress))
			}
			if string(cfg.Machine().Security().IssuingCA().Crt) != string(first.Machine().Security().IssuingCA().Crt) {
				t.Error("the joining node does not trust the cluster's machine CA")
			}
			if len(documents[*extensions.ServiceConfigV1Alpha1](cfg)) != 0 {
				t.Error("the joining configuration carries a first-boot service configuration")
			}
			wantType := machine.TypeControlPlane
			if role == v1alpha1.NodeRoleWorker {
				wantType = machine.TypeWorker
			}
			if cfg.Machine().Type() != wantType {
				t.Errorf("machine type %s, want %s", cfg.Machine().Type(), wantType)
			}
		})
	}
}

// TestJoinConfigCopiesIssuer: a voting node keeps the cluster's service-account issuer, the first node's address,
// and the API server certificate names it is given; Talos would otherwise derive both from the endpoint.
func TestJoinConfigCopiesIssuer(t *testing.T) {
	_, bundle := firstNode(t)
	cfg := mustJoin(t, bundle, joinInput(v1alpha1.NodeRoleVoting))
	issuers := documents[*k8s.KubeServiceAccountConfigV1Alpha1](cfg)
	if len(issuers) != 1 || issuers[0].ServiceIssuer.IssuerURL.String() != Endpoint(firstNodeIP) {
		t.Fatalf("issuer documents %v, want the issuer %s", issuers, Endpoint(firstNodeIP))
	}
	if issuers[0].ServiceIssuer.PrivateKey == "" {
		t.Error("the issuer lost the cluster's signing key")
	}
	servers := documents[*k8s.KubeAPIServerConfigV1Alpha1](cfg)
	if len(servers) != 1 || !slices.Equal(servers[0].PodCertExtraSANs, []string{firstNodeIP, clusterAddress}) {
		t.Errorf("API server documents %v, want the certificate names", servers)
	}
	if len(documents[*k8s.KubeTalosAPIAccessConfigV1Alpha1](cfg)) != 1 {
		t.Error("the voting node's manager cannot reach the Talos API")
	}
	proxies := documents[*k8s.KubeProxyConfigV1Alpha1](cfg)
	if len(proxies) != 1 || proxies[0].Enabled() {
		t.Errorf("kube-proxy %v, want it off on a voting node", proxies)
	}
}

// TestWorkerConfigHasNoKubeProxy: Talos refuses KubeProxyConfig and the flannel delete on a worker, and the other
// control-plane documents too.
func TestWorkerConfigHasNoKubeProxy(t *testing.T) {
	_, bundle := firstNode(t)
	out, err := Join(bundle, joinInput(v1alpha1.NodeRoleWorker))
	if err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{k8s.KubeProxyConfig, k8s.KubeFlannelCNIConfig, k8s.KubeServiceAccountConfig,
		k8s.KubeTalosAPIAccessConfig, k8s.KubeControllerManagerConfig, k8s.KubeAPIServerConfig} {
		if strings.Contains(string(out), "kind: "+kind+"\n") {
			t.Errorf("the worker configuration holds %s", kind)
		}
	}
}

// TestJoinConfigCarriesTheNodeSettings: the node's identity, its pulls through the voting nodes' zot trusting the
// built-in CA, the cluster's installer and the node-loss detection timings.
func TestJoinConfigCarriesTheNodeSettings(t *testing.T) {
	_, bundle := firstNode(t)
	for _, role := range []v1alpha1.NodeRole{v1alpha1.NodeRoleVoting, v1alpha1.NodeRoleWorker} {
		t.Run(string(role), func(t *testing.T) {
			cfg := mustJoin(t, bundle, joinInput(role))
			if h := documents[*network.HostnameConfigV1Alpha1](cfg); len(h) != 1 || h[0].Hostname() != "ilm2.example.com" {
				t.Errorf("host name %v", h)
			}
			if l := documents[*network.LinkConfigV1Alpha1](cfg); len(l) != 1 || l[0].MetaName != "enp0s17" {
				t.Errorf("links %v", l)
			}
			tls := documents[*cri.RegistryTLSConfigV1Alpha1](cfg)
			if len(tls) != 1 || tls[0].MetaName != firstNodeIP+":5443" || tls[0].TLSCA != string(testCA) {
				t.Errorf("registry TLS %v, want the first node's zot with the built-in CA", tls)
			}
			mirrors := documents[*cri.RegistryMirrorConfigV1Alpha1](cfg)
			if len(mirrors) != 2 || mirrors[0].RegistryEndpoints[0].EndpointURL.Host != firstNodeIP+":5443" {
				t.Errorf("mirrors %v, want the first node's zot", mirrors)
			}
			install := documents[*runtime.UnattendedInstallConfigV1Alpha1](cfg)
			if len(install) != 1 || install[0].InstallerImage() != testInstaller {
				t.Errorf("install %v, want the cluster's installer", install)
			}
			kubelet := documents[*k8s.KubeletConfigV1Alpha1](cfg)
			if len(kubelet) != 1 || kubelet[0].KubeletConfig.Object["nodeStatusUpdateFrequency"] != "4s" {
				t.Errorf("kubelet %v, want the node status every 4 s", kubelet)
			}
			managers := documents[*k8s.KubeControllerManagerConfigV1Alpha1](cfg)
			if role == v1alpha1.NodeRoleVoting && (len(managers) != 1 || !slices.Equal(managers[0].PodArgs.ToMap()["leader-elect-lease-duration"], []string{"8s"}) ||
				managers[0].PodEnv["HTTP2_READ_IDLE_TIMEOUT_SECONDS"] != "5") {
				t.Errorf("controller manager %v, want the short leader election and HTTP/2 health check of a voting node", managers)
			}
			if role == v1alpha1.NodeRoleVoting && (len(managers) != 1 || !slices.Equal(managers[0].PodArgs.ToMap()["node-monitor-grace-period"], []string{"16s"})) {
				t.Errorf("controller manager %v, want a grace period of 16 s", managers)
			}
		})
	}
}

// TestJoinConfigResolvesTheExternalName: a joining node resolves an external name the cluster reaches through a hosts
// entry as the running nodes do, and carries none without one.
func TestJoinConfigResolvesTheExternalName(t *testing.T) {
	_, bundle := firstNode(t)
	for _, role := range []v1alpha1.NodeRole{v1alpha1.NodeRoleVoting, v1alpha1.NodeRoleWorker} {
		t.Run(string(role), func(t *testing.T) {
			in := joinInput(role)
			in.Endpoint = Endpoint("cluster.example.com")
			host := network.NewStaticHostConfigV1Alpha1("192.0.2.50")
			host.Hostnames = []string{"cluster.example.com"}
			in.StaticHosts = []*network.StaticHostConfigV1Alpha1{host}
			hosts := documents[*network.StaticHostConfigV1Alpha1](mustJoin(t, bundle, in))
			if len(hosts) != 1 || hosts[0].MetaName != "192.0.2.50" || !slices.Equal(hosts[0].Hostnames, []string{"cluster.example.com"}) {
				t.Errorf("hosts entries %v, want cluster.example.com at 192.0.2.50", hosts)
			}
			if hosts := documents[*network.StaticHostConfigV1Alpha1](mustJoin(t, bundle, joinInput(role))); len(hosts) != 0 {
				t.Errorf("hosts entries %v without one, want none", hosts)
			}
		})
	}
}

func TestJoinRefusesIncompleteInput(t *testing.T) {
	_, bundle := firstNode(t)
	for name, edit := range map[string]func(*JoinInput){
		"no role":            func(in *JoinInput) { in.Role = "" },
		"no host name":       func(in *JoinInput) { in.HostName = "" },
		"no installer":       func(in *JoinInput) { in.InstallerImage = "" },
		"no endpoint":        func(in *JoinInput) { in.Endpoint = "" },
		"no issuer":          func(in *JoinInput) { in.ServiceAccountIssuer = "" },
		"no voting node":     func(in *JoinInput) { in.Mirrors.Voting = nil },
		"no CA":              func(in *JoinInput) { in.TrustedCA = nil },
		"no link":            func(in *JoinInput) { in.Link = "" },
		"gateway off subnet": func(in *JoinInput) { in.Gateway = netip.MustParseAddr("192.0.2.1") },
	} {
		in := joinInput(v1alpha1.NodeRoleVoting)
		edit(&in)
		if _, err := Join(bundle, in); err == nil {
			t.Errorf("%s: joined", name)
		}
	}
	if _, err := Join(nil, joinInput(v1alpha1.NodeRoleVoting)); err == nil {
		t.Error("joined without the secrets")
	}
	worker := joinInput(v1alpha1.NodeRoleWorker)
	worker.ServiceAccountIssuer, worker.CertSANs = "", nil
	if _, err := Join(bundle, worker); err != nil {
		t.Errorf("a worker needs no issuer: %v", err)
	}
}

// TestWithJoinRequest: the first-boot service marks a configuration it received as a join, with the role its
// machine type gives, and refuses one that is not a joining configuration.
func TestWithJoinRequest(t *testing.T) {
	_, bundle := firstNode(t)
	for _, role := range []v1alpha1.NodeRole{v1alpha1.NodeRoleVoting, v1alpha1.NodeRoleWorker} {
		out, err := Join(bundle, joinInput(role))
		if err != nil {
			t.Fatal(err)
		}
		marked, got, err := WithJoinRequest(out)
		if err != nil || got != role {
			t.Fatalf("%s: role %q, %v", role, got, err)
		}
		cfg, err := configloader.NewFromBytes(marked)
		if err != nil {
			t.Fatal(err)
		}
		services := documents[*extensions.ServiceConfigV1Alpha1](cfg)
		if len(services) != 1 || services[0].ServiceName != HandoverService || services[0].ServiceConfigFiles[0].ConfigFileMountPath != JoinPath {
			t.Fatalf("%s: services %v, want the join request", role, services)
		}
		var req JoinRequest
		if err := json.Unmarshal([]byte(services[0].ServiceConfigFiles[0].ConfigFileContent), &req); err != nil || req.Role != role || req.Version != JoinRequestVersion {
			t.Errorf("%s: join request %+v, %v", role, req, err)
		}
	}

	if _, _, err := WithJoinRequest([]byte("not a configuration")); err == nil {
		t.Error("marked a configuration that does not load")
	}
	handover := mustGenerate(t, Input{ClusterName: "ilm", NodeIP: firstNodeIP, InstallerImage: testInstaller, Handover: []byte(`{}`)})
	if _, _, err := WithJoinRequest(handover); err == nil {
		t.Error("marked a configuration that carries a first-boot service configuration")
	}
}

func TestJoinRole(t *testing.T) {
	for data, want := range map[string]v1alpha1.NodeRole{
		`{"version":1,"role":"worker"}`: v1alpha1.NodeRoleWorker,
		`{"version":1,"role":"voting"}`: v1alpha1.NodeRoleVoting,
		`{}`:                            v1alpha1.NodeRoleVoting,
		`not json`:                      v1alpha1.NodeRoleVoting,
	} {
		if got := JoinRole([]byte(data)); got != want {
			t.Errorf("%s: role %q, want %q", data, got, want)
		}
	}
}

// TestJoinTakesTheVersionAsANodeReportsIt: the cluster's Kubernetes version is read from a node's kubelet image tag,
// with its "v"; the joining node's kubelet runs that tag, not one with a second "v".
func TestJoinTakesTheVersionAsANodeReportsIt(t *testing.T) {
	_, bundle := firstNode(t)
	for _, version := range []string{"v1.37.1", "1.37.1"} {
		t.Run(version, func(t *testing.T) {
			in := joinInput(v1alpha1.NodeRoleWorker)
			in.KubernetesVersion = version
			cfg := mustJoin(t, bundle, in)
			if got := cfg.K8sKubeletConfig().Image(); !strings.HasSuffix(got, ":v1.37.1") {
				t.Errorf("kubelet image %s, want tag v1.37.1", got)
			}
		})
	}
}

// TestJoinConfigCarriesTheNodeEnvironment: a joining node starts with the proxy environment, the trusted CA
// certificates and the registry credentials the running nodes get, as the node settings render them.
func TestJoinConfigCarriesTheNodeEnvironment(t *testing.T) {
	_, bundle := firstNode(t)
	proxy := &Proxy{HTTP: "http://proxy.example.com:3128", HTTPS: "http://proxy.example.com:3128", NoProxy: ".example.com"}
	creds := nodeconfig.Secrets{TrustedRoots: string(testCA), Registries: []nodeconfig.RegistryAuth{
		{Host: "registry.example.com", Username: "pull", Password: "secret"},
		{Host: "registry.example.com", Username: "other", Password: "other"},
	}}
	for name, in := range map[string]JoinInput{
		"static": joinInput(v1alpha1.NodeRoleWorker),
		"DHCP":   func() JoinInput { in := joinInput(v1alpha1.NodeRoleVoting); in.Address = netip.Prefix{}; return in }(),
	} {
		t.Run(name, func(t *testing.T) {
			in.Proxy, in.Secrets, in.NodeIP = proxy, creds, netip.MustParseAddr("10.0.2.16")
			cfg := mustJoin(t, bundle, in)
			// A worker pulls through the voting nodes' zot past the proxy; a voting node through its own once joined.
			var mirrors []netip.Addr
			if in.Role == v1alpha1.NodeRoleWorker {
				mirrors = in.Mirrors.Voting
			}
			want := append([]config.Document{nodeconfig.EnvironmentConfig(proxy, "10.0.2.16", mirrors)}, nodeconfig.SecretDocuments(creds)...)
			var got []config.Document
			for _, doc := range cfg.Documents() {
				switch doc.(type) {
				case *runtime.EnvironmentV1Alpha1, *security.TrustedRootsConfigV1Alpha1, *cri.RegistryAuthConfigV1Alpha1:
					got = append(got, doc)
				}
			}
			if !slices.Equal(encodeAll(t, got), encodeAll(t, want)) {
				t.Errorf("documents\n%s\nwant\n%s", encodeAll(t, got), encodeAll(t, want))
			}
		})
	}
}

func encodeAll(t *testing.T, docs []config.Document) []string {
	t.Helper()
	out := make([]string, len(docs))
	for i, doc := range docs {
		data, err := encoder.NewEncoder(doc, encoder.WithComments(encoder.CommentsDisabled)).Encode()
		if err != nil {
			t.Fatal(err)
		}
		out[i] = string(data)
	}
	slices.Sort(out)
	return out
}
