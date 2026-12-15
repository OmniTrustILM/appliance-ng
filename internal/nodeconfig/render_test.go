package nodeconfig_test

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"maps"
	"math/big"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	coreconfig "github.com/siderolabs/talos/pkg/machinery/config"
	"github.com/siderolabs/talos/pkg/machinery/config/config"
	"github.com/siderolabs/talos/pkg/machinery/config/configloader"
	"github.com/siderolabs/talos/pkg/machinery/config/configpatcher"
	"github.com/siderolabs/talos/pkg/machinery/config/container"
	"github.com/siderolabs/talos/pkg/machinery/config/encoder"
	"github.com/siderolabs/talos/pkg/machinery/config/types/cri"
	"github.com/siderolabs/talos/pkg/machinery/config/types/k8s"
	"github.com/siderolabs/talos/pkg/machinery/config/types/network"
	"github.com/siderolabs/talos/pkg/machinery/config/types/runtime"
	"github.com/siderolabs/talos/pkg/machinery/config/types/security"
	"github.com/siderolabs/talos/pkg/machinery/config/validation"
	"github.com/siderolabs/talos/pkg/machinery/constants"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/OmniTrustILM/appliance-ng/api/v1alpha1"
	"github.com/OmniTrustILM/appliance-ng/internal/diskkey"
	"github.com/OmniTrustILM/appliance-ng/internal/machineconfig"
	"github.com/OmniTrustILM/appliance-ng/internal/nodeconfig"
)

const (
	nodeIP   = "192.0.2.10"
	link     = "enp0s1"
	proxyURL = "http://proxy.example.com:3128"
)

// metalMode is the validation mode of talosctl validate --mode metal.
type metalMode struct{}

func (metalMode) String() string        { return constants.PlatformMetal }
func (metalMode) RequiresInstall() bool { return true }
func (metalMode) InContainer() bool     { return false }

func appliance() *v1alpha1.Appliance {
	return &v1alpha1.Appliance{
		ObjectMeta: metav1.ObjectMeta{Name: v1alpha1.ApplianceName},
		Spec: v1alpha1.ApplianceSpec{
			Cluster: v1alpha1.ClusterSpec{Nodes: []v1alpha1.ClusterNode{{HostName: "ilm.example.com", Address: "192.0.2.10/24", Gateway: "192.0.2.1"}}},
			DNS:     v1alpha1.DNSSpec{Servers: []string{"192.0.2.53", "2001:db8::53"}},
			NTP:     v1alpha1.NTPSpec{Servers: []string{"ntp.example.com", "192.0.2.123"}},
			Proxy:   &v1alpha1.ProxySpec{HTTP: proxyURL, HTTPS: proxyURL, NoProxy: ".example.com"},
		},
	}
}

// runningLink is the link configuration first boot gives a static address.
func runningLink() *network.LinkConfigV1Alpha1 {
	return nodeconfig.LinkConfig(link, netip.MustParsePrefix("192.0.2.10/24"), netip.MustParseAddr("192.0.2.254"))
}

// render renders a for n, as the first node of a unless n names its entry.
func render(t *testing.T, a *v1alpha1.Appliance, n nodeconfig.Node) []config.Document {
	t.Helper()
	if n.Entry == nil {
		n.Entry = a.Spec.FirstNode()
	}
	docs, err := nodeconfig.Render(a, n, nodeconfig.Secrets{})
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	return docs
}

func kinds(docs []config.Document) []string {
	var out []string
	for _, doc := range docs {
		out = append(out, doc.Kind())
	}
	return out
}

// generated returns a complete machine configuration from first boot, for validating documents in their context.
func generated(t *testing.T) coreconfig.Provider {
	t.Helper()
	out, err := machineconfig.Generate(machineconfig.Input{
		ClusterName: "appliance", NodeIP: nodeIP, InstallerImage: "factory.talos.dev/installer/abc:v1.14.5", Passphrase: passphrase(t),
	})
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := configloader.NewFromBytes(out)
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

// withDocuments returns cfg with its documents of the kinds of docs replaced by docs.
func withDocuments(t *testing.T, cfg coreconfig.Provider, docs []config.Document) coreconfig.Provider {
	t.Helper()
	replaced := kinds(docs)
	var all []config.Document
	for _, doc := range cfg.Documents() {
		if !slices.Contains(replaced, doc.Kind()) {
			all = append(all, doc)
		}
	}
	out, err := container.New(append(all, docs...)...)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestRenderNodeDocuments(t *testing.T) {
	a := appliance()
	// The spec's address differs from the running one only to show that the address never comes from the spec.
	a.Spec.FirstNode().Address = "192.0.2.99/24"
	docs := render(t, a, nodeconfig.Node{IP: nodeIP, Link: runningLink()})

	want := []string{network.HostnameKind, network.LinkKind, network.ResolverKind, network.TimeSyncKind, runtime.EnvironmentConfigKind}
	if got := kinds(docs); !slices.Equal(got, want) {
		t.Fatalf("kinds %v, want %v", got, want)
	}
	for _, doc := range docs {
		if v, ok := doc.(config.Validator); ok {
			if _, err := v.Validate(metalMode{}, validation.WithStrict()); err != nil {
				t.Errorf("%s does not validate: %v", doc.Kind(), err)
			}
		}
	}
	cfg := withDocuments(t, generated(t), docs)
	if _, err := cfg.ValidateAsClient(metalMode{}, validation.WithStrict()); err != nil {
		t.Fatalf("the configuration with the rendered documents does not validate: %v", err)
	}

	linkDoc := docs[1].(*network.LinkConfigV1Alpha1)
	if linkDoc.MetaName != link || len(linkDoc.LinkAddresses) != 1 || linkDoc.LinkAddresses[0].AddressAddress.String() != "192.0.2.10/24" {
		t.Errorf("link %q addresses %v, want the running address kept", linkDoc.MetaName, linkDoc.LinkAddresses)
	}
	if len(linkDoc.LinkRoutes) != 1 || linkDoc.LinkRoutes[0].RouteGateway.String() != "192.0.2.1" {
		t.Errorf("routes %v, want one default route through the spec's gateway", linkDoc.LinkRoutes)
	}
	env := docs[4].(*runtime.EnvironmentV1Alpha1).EnvironmentVariables
	if !strings.HasPrefix(env["NO_PROXY"], "localhost,127.0.0.1,"+nodeIP+",") || !strings.HasSuffix(env["NO_PROXY"], ",.example.com") {
		t.Errorf("NO_PROXY %q", env["NO_PROXY"])
	}
	encoded := encodeAll(t, docs)
	if strings.Contains(encoded, "192.0.2.99") {
		t.Errorf("the spec's address was rendered:\n%s", encoded)
	}
}

func encodeAll(t *testing.T, docs []config.Document) string {
	t.Helper()
	var b strings.Builder
	for _, doc := range docs {
		data, err := encoder.NewEncoder(doc, encoder.WithComments(encoder.CommentsDisabled)).Encode()
		if err != nil {
			t.Fatal(err)
		}
		b.Write(data)
		b.WriteString("---\n")
	}
	return b.String()
}

// passphrase returns a random disk passphrase.
func passphrase(t *testing.T) diskkey.Passphrase {
	t.Helper()
	p, err := diskkey.New()
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// TestRenderMatchesFirstBoot checks that the documents of an Appliance equal those first boot generated for the same
// answers, so the manager changes nothing on a node it just took over.
func TestRenderMatchesFirstBoot(t *testing.T) {
	a := appliance()
	out, err := machineconfig.Generate(machineconfig.Input{
		ClusterName: "appliance", NodeIP: nodeIP, InstallerImage: "factory.talos.dev/installer/abc:v1.14.5",
		HostName: a.Spec.FirstNode().HostName, Link: link, Address: netip.MustParsePrefix(a.Spec.FirstNode().Address),
		Gateway:    netip.MustParseAddr(a.Spec.FirstNode().Gateway),
		DNS:        []netip.Addr{netip.MustParseAddr("192.0.2.53"), netip.MustParseAddr("2001:db8::53")},
		NTP:        a.Spec.NTP.Servers,
		Proxy:      &machineconfig.Proxy{HTTP: proxyURL, HTTPS: proxyURL, NoProxy: ".example.com"},
		Passphrase: passphrase(t),
	})
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := configloader.NewFromBytes(out)
	if err != nil {
		t.Fatal(err)
	}
	var running []config.Document
	for _, doc := range cfg.Documents() {
		if slices.Contains(nodeconfig.Kinds, doc.Kind()) {
			running = append(running, doc)
		}
	}
	docs := render(t, a, nodeconfig.Node{IP: nodeIP, Link: nodeconfig.StaticLink(running)})
	slices.SortFunc(running, func(a, b config.Document) int { return strings.Compare(a.Kind(), b.Kind()) })
	slices.SortFunc(docs, func(a, b config.Document) int { return strings.Compare(a.Kind(), b.Kind()) })
	if got, want := encodeAll(t, docs), encodeAll(t, running); got != want {
		t.Fatalf("rendered documents differ from first boot's\nrendered:\n%s\nfirst boot:\n%s", got, want)
	}
}

// TestKubeletDropsDeadAPIConnections: with or without a proxy, every node's services, the kubelet among them, run
// with client-go's HTTP/2 health check of 5 s and 3 s, next to the proxy's variables.
func TestKubeletDropsDeadAPIConnections(t *testing.T) {
	for name, proxy := range map[string]*nodeconfig.Proxy{"no proxy": nil, "proxy": {HTTP: proxyURL}} {
		env := nodeconfig.EnvironmentConfig(proxy, nodeIP, nil).EnvironmentVariables
		for k, v := range wantElectionEnv {
			if env[k] != v {
				t.Errorf("%s: %s = %q, want %q", name, k, env[k], v)
			}
		}
		if (proxy != nil) != (env["HTTP_PROXY"] == proxyURL) {
			t.Errorf("%s: HTTP_PROXY %q", name, env["HTTP_PROXY"])
		}
	}
}

// TestNodeReachesZotPastTheProxy: every node's no-proxy list holds the addresses of the voting nodes, whose zot the
// nodes pull through, before the administrator's entries; a voting node's own address is listed once.
func TestNodeReachesZotPastTheProxy(t *testing.T) {
	for name, tc := range map[string]struct {
		voting []netip.Addr
		want   string
	}{
		"worker":           {[]netip.Addr{netip.MustParseAddr("10.0.1.11"), netip.MustParseAddr("10.0.1.12")}, nodeconfig.NoProxy(nodeIP, "10.0.1.11,10.0.1.12,.example.com")},
		"voting node":      {[]netip.Addr{netip.MustParseAddr("10.0.1.11"), netip.MustParseAddr(nodeIP)}, nodeconfig.NoProxy(nodeIP, "10.0.1.11,.example.com")},
		"only voting node": {[]netip.Addr{netip.MustParseAddr(nodeIP)}, nodeconfig.NoProxy(nodeIP, ".example.com")},
	} {
		t.Run(name, func(t *testing.T) {
			for _, doc := range render(t, appliance(), nodeconfig.Node{IP: nodeIP, Link: runningLink(), Voting: tc.voting}) {
				if env, ok := doc.(*runtime.EnvironmentV1Alpha1); ok && env.EnvironmentVariables["NO_PROXY"] != tc.want {
					t.Errorf("NO_PROXY %q, want %q", env.EnvironmentVariables["NO_PROXY"], tc.want)
				}
			}
		})
	}
	voting := []netip.Addr{netip.MustParseAddr("10.0.1.11"), netip.MustParseAddr("10.0.1.12")}
	if got, want := nodeconfig.EnvironmentConfig(&nodeconfig.Proxy{HTTP: proxyURL}, nodeIP, voting).EnvironmentVariables["NO_PROXY"], nodeconfig.NoProxy(nodeIP, "10.0.1.11,10.0.1.12"); got != want {
		t.Errorf("NO_PROXY without the administrator's entries %q, want %q", got, want)
	}
}

func TestRenderWithDHCPAndNoProxy(t *testing.T) {
	a := appliance()
	a.Spec.FirstNode().Address, a.Spec.FirstNode().Gateway, a.Spec.Proxy, a.Spec.NTP.Servers = "", "", &v1alpha1.ProxySpec{}, nil
	docs := render(t, a, nodeconfig.Node{IP: nodeIP})
	if got, want := kinds(docs), []string{network.HostnameKind, network.ResolverKind, network.TimeSyncKind, runtime.EnvironmentConfigKind}; !slices.Equal(got, want) {
		t.Fatalf("kinds %v, want %v", got, want)
	}
	if ts := docs[2].(*network.TimeSyncConfigV1Alpha1); ts.TimeNTP != nil || ts.TimeBootTimeout == 0 {
		t.Errorf("time sync %+v, want the boot timeout and the default servers", ts)
	}
}

func TestRenderWithoutGatewayDropsTheRoute(t *testing.T) {
	a := appliance()
	a.Spec.FirstNode().Gateway = ""
	docs := render(t, a, nodeconfig.Node{IP: nodeIP, Link: runningLink()})
	if l := docs[1].(*network.LinkConfigV1Alpha1); len(l.LinkRoutes) != 0 || len(l.LinkAddresses) != 1 {
		t.Errorf("link routes %v addresses %v, want no route and the address kept", l.LinkRoutes, l.LinkAddresses)
	}
}

func TestRenderRefuses(t *testing.T) {
	for name, edit := range map[string]func(*v1alpha1.Appliance){
		"no host name":         func(a *v1alpha1.Appliance) { a.Spec.FirstNode().HostName = "" },
		"gateway without link": func(a *v1alpha1.Appliance) { a.Spec.FirstNode().Address = "" },
		"bad gateway":          func(a *v1alpha1.Appliance) { a.Spec.FirstNode().Gateway = "gateway" },
		"bad DNS server":       func(a *v1alpha1.Appliance) { a.Spec.DNS.Servers = []string{"dns.example.com"} },
	} {
		a := appliance()
		edit(a)
		if _, err := nodeconfig.Render(a, nodeconfig.Node{Entry: a.Spec.FirstNode(), IP: nodeIP}, nodeconfig.Secrets{}); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if _, err := nodeconfig.Render(appliance(), nodeconfig.Node{IP: nodeIP}, nodeconfig.Secrets{}); err == nil {
		t.Error("no entry: accepted")
	}
}

func TestRenderTrustedRootsAndRegistryAuth(t *testing.T) {
	const bundle = "-----BEGIN CERTIFICATE-----\nMIIB\n-----END CERTIFICATE-----\n"
	secrets := nodeconfig.Secrets{
		TrustedRoots: bundle,
		Registries: []nodeconfig.RegistryAuth{
			{Host: "registry.example.com:5000", Username: "robot", Password: "pa55"},
			{Host: "hub.example.com", Username: "puller", Password: "w0rd"},
		},
	}
	docs, err := nodeconfig.Render(appliance(), nodeconfig.Node{Entry: appliance().Spec.FirstNode(), IP: nodeIP, Link: runningLink()}, secrets)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{network.HostnameKind, network.LinkKind, network.ResolverKind, network.TimeSyncKind, runtime.EnvironmentConfigKind,
		security.TrustedRootsConfig, cri.RegistryAuthConfig, cri.RegistryAuthConfig}
	if got := kinds(docs); !slices.Equal(got, want) {
		t.Fatalf("kinds %v, want %v", got, want)
	}
	for _, kind := range []string{security.TrustedRootsConfig, cri.RegistryAuthConfig} {
		if !slices.Contains(nodeconfig.Kinds, kind) {
			t.Errorf("%s is not among the managed kinds", kind)
		}
	}
	cfg := withDocuments(t, generated(t), docs)
	if _, err := cfg.ValidateAsClient(metalMode{}, validation.WithStrict()); err != nil {
		t.Fatalf("the configuration with the rendered documents does not validate: %v", err)
	}
	if roots := cfg.TrustedRoots().ExtraTrustedRootCertificates(); len(roots) != 1 || !strings.HasSuffix(roots[0], bundle) {
		t.Errorf("trusted roots %q, want the bundle", roots)
	}
	auths := cfg.RegistryAuthConfigs()
	if a := auths["registry.example.com:5000"]; a == nil || a.Username() != "robot" || a.Password() != "pa55" {
		t.Errorf("auth of registry.example.com:5000 = %+v, want its credentials", a)
	}
	if a := auths["hub.example.com"]; a == nil || a.Username() != "puller" || a.Password() != "w0rd" {
		t.Errorf("auth of hub.example.com = %+v, want its credentials", a)
	}
}

func TestRenderRegistryAuthOncePerHost(t *testing.T) {
	secrets := nodeconfig.Secrets{Registries: []nodeconfig.RegistryAuth{
		{Host: "registry.example.com", Username: "robot", Password: "pa55"},
		{Host: "registry.example.com", Username: "other", Password: "w0rd"},
	}}
	docs, err := nodeconfig.Render(appliance(), nodeconfig.Node{Entry: appliance().Spec.FirstNode(), IP: nodeIP, Link: runningLink()}, secrets)
	if err != nil {
		t.Fatal(err)
	}
	var auths []*cri.RegistryAuthConfigV1Alpha1
	for _, doc := range docs {
		if a, ok := doc.(*cri.RegistryAuthConfigV1Alpha1); ok {
			auths = append(auths, a)
		}
	}
	if len(auths) != 1 || auths[0].RegistryUsername != "robot" {
		t.Fatalf("registry auth documents %+v, want one with the first entry's credentials", auths)
	}
	if _, err := container.New(docs...); err != nil {
		t.Errorf("the documents do not form a configuration: %v", err)
	}
}

func TestStaticLink(t *testing.T) {
	dhcp := network.NewLinkConfigV1Alpha1("enp0s2")
	static := runningLink()
	if got := nodeconfig.StaticLink([]config.Document{nodeconfig.HostnameConfig("a.example.com"), dhcp, static}); got != static {
		t.Errorf("StaticLink = %v, want the link with an address", got)
	}
	if got := nodeconfig.StaticLink([]config.Document{dhcp}); got != nil {
		t.Errorf("StaticLink = %v, want nil without an address", got)
	}
}

func TestNoProxy(t *testing.T) {
	if got, want := nodeconfig.NoProxy("", ""), "localhost,127.0.0.1,10.244.0.0/16,10.96.0.0/12,.svc,.cluster.local"; got != want {
		t.Errorf("NoProxy = %q, want %q", got, want)
	}
}

// testCA returns the PEM certificate of a new self-signed CA.
func testCA(t *testing.T) string {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test CA"}, IsCA: true,
		BasicConstraintsValid: true, NotBefore: time.Now(), NotAfter: time.Now().Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}

func TestRenderMirrorsAfterZotReady(t *testing.T) {
	ca := testCA(t)
	upstreams := []string{"docker.io", "ghcr.io", "quay.io"}
	docs := render(t, appliance(), nodeconfig.Node{IP: nodeIP, Link: runningLink(),
		Registry: &nodeconfig.Registry{CA: []byte(ca), Upstreams: upstreams}})

	want := []string{network.HostnameKind, network.LinkKind, network.ResolverKind, network.TimeSyncKind, runtime.EnvironmentConfigKind,
		cri.RegistryMirrorConfig, cri.RegistryMirrorConfig, cri.RegistryMirrorConfig, cri.RegistryTLSConfig}
	if got := kinds(docs); !slices.Equal(got, want) {
		t.Fatalf("kinds %v, want %v", got, want)
	}
	for _, kind := range []string{cri.RegistryMirrorConfig, cri.RegistryTLSConfig} {
		if !slices.Contains(nodeconfig.Kinds, kind) {
			t.Errorf("%s is not among the managed kinds", kind)
		}
	}
	cfg := withDocuments(t, generated(t), docs)
	if _, err := cfg.ValidateAsClient(metalMode{}, validation.WithStrict()); err != nil {
		t.Fatalf("the configuration with the mirrors does not validate: %v", err)
	}
	mirrors := cfg.RegistryMirrorConfigs()
	for _, host := range upstreams {
		m := mirrors[host]
		if m == nil {
			t.Fatalf("no mirror for %s in %v", host, mirrors)
		}
		endpoints := m.Endpoints()
		if len(endpoints) != 1 || endpoints[0].Endpoint() != "https://127.0.0.1:5443/v2/"+host || !endpoints[0].OverridePath() {
			t.Errorf("mirror of %s = %+v, want zot at https://127.0.0.1:5443/v2/%s with the path as given", host, endpoints, host)
		}
		if m.SkipFallback() {
			t.Errorf("mirror of %s skips the fallback to the upstream", host)
		}
	}
	tls := cfg.RegistryTLSConfigs()[nodeconfig.MirrorHost]
	if tls == nil || string(tls.CA()) != ca {
		t.Errorf("TLS of %s = %+v, want the CA", nodeconfig.MirrorHost, tls)
	}
}

func TestNoMirrorsWithoutZot(t *testing.T) {
	docs := render(t, appliance(), nodeconfig.Node{IP: nodeIP, Link: runningLink()})
	for _, kind := range kinds(docs) {
		if kind == cri.RegistryMirrorConfig || kind == cri.RegistryTLSConfig {
			t.Errorf("a %s before zot is ready", kind)
		}
	}
}

func TestRegistryMirrorOfAHostWithAPort(t *testing.T) {
	docs := nodeconfig.RegistryMirrors(nil, []string{"ghcr.io", "localhost:5005"}, nil)
	mirrors := map[string]*cri.RegistryMirrorConfigV1Alpha1{}
	for _, doc := range docs {
		if m, ok := doc.(*cri.RegistryMirrorConfigV1Alpha1); ok {
			mirrors[m.Name()] = m
		}
	}
	for host, want := range map[string]string{
		"ghcr.io":        "https://127.0.0.1:5443/v2/ghcr.io",
		"localhost:5005": "https://127.0.0.1:5443/v2/localhost_5005",
	} {
		m := mirrors[host]
		if m == nil || len(m.RegistryEndpoints) != 1 {
			t.Fatalf("no mirror document for %s in %v", host, mirrors)
		}
		ep := m.RegistryEndpoints[0]
		if got := ep.EndpointURL.String(); got != want {
			t.Errorf("%s: endpoint %s, want %s", host, got, want)
		}
		if ep.EndpointOverridePath == nil || !*ep.EndpointOverridePath {
			t.Errorf("%s: overridePath is not set", host)
		}
	}
}

// TestWorkerMirrorsListVotingNodes sends a worker's pulls to the zot of every voting node in turn, trusting the CA
// for each of them.
func TestWorkerMirrorsListVotingNodes(t *testing.T) {
	voting := []netip.Addr{netip.MustParseAddr("10.0.1.11"), netip.MustParseAddr("10.0.1.12")}
	docs := nodeconfig.RegistryMirrors([]byte("ca"), []string{"ghcr.io", "localhost:5005"}, voting)
	mirrors := map[string][]string{}
	tls := map[string]string{}
	for _, doc := range docs {
		switch d := doc.(type) {
		case *cri.RegistryMirrorConfigV1Alpha1:
			for _, ep := range d.RegistryEndpoints {
				if ep.EndpointOverridePath == nil || !*ep.EndpointOverridePath {
					t.Errorf("%s: overridePath is not set on %s", d.Name(), ep.EndpointURL.String())
				}
				mirrors[d.Name()] = append(mirrors[d.Name()], ep.EndpointURL.String())
			}
		case *cri.RegistryTLSConfigV1Alpha1:
			tls[d.Name()] = d.TLSCA
		}
	}
	for host, want := range map[string][]string{
		"ghcr.io":        {"https://10.0.1.11:5443/v2/ghcr.io", "https://10.0.1.12:5443/v2/ghcr.io"},
		"localhost:5005": {"https://10.0.1.11:5443/v2/localhost_5005", "https://10.0.1.12:5443/v2/localhost_5005"},
	} {
		if !slices.Equal(mirrors[host], want) {
			t.Errorf("%s: endpoints %v, want %v", host, mirrors[host], want)
		}
	}
	want := map[string]string{"10.0.1.11:5443": "ca", "10.0.1.12:5443": "ca"}
	if !maps.Equal(tls, want) {
		t.Errorf("TLS configs %v, want %v", tls, want)
	}
}

// timings returns the kubelet's status update frequency and the controller manager's grace period in docs.
func timings(docs []config.Document) (frequency any, grace []string) {
	for _, doc := range docs {
		switch d := doc.(type) {
		case *k8s.KubeletConfigV1Alpha1:
			frequency = d.KubeletConfig.Object["nodeStatusUpdateFrequency"]
		case *k8s.KubeControllerManagerConfigV1Alpha1:
			grace = d.PodArgs.ToMap()["node-monitor-grace-period"]
		}
	}
	return frequency, grace
}

// managerElection returns the controller manager's leader election arguments and environment in docs.
func managerElection(docs []config.Document) (args map[string]string, env map[string]string) {
	for _, doc := range docs {
		if d, ok := doc.(*k8s.KubeControllerManagerConfigV1Alpha1); ok {
			args = map[string]string{}
			for name, values := range d.PodArgs.ToMap() {
				if strings.HasPrefix(name, "leader-elect-") && len(values) == 1 {
					args[name] = values[0]
				}
			}
			env = d.PodEnv
		}
	}
	return args, env
}

// wantElection is the controller manager's leader election of a voting node: a new leader within about 8 s of a
// lost one, renewing within the lease, and a dead API server connection dropped after 5 s idle and a 3 s ping.
var (
	wantElectionArgs = map[string]string{
		"leader-elect-lease-duration": "8s", "leader-elect-renew-deadline": "6s", "leader-elect-retry-period": "2s",
	}
	wantElectionEnv = map[string]string{"HTTP2_READ_IDLE_TIMEOUT_SECONDS": "5", "HTTP2_PING_TIMEOUT_SECONDS": "3"}
)

// TestNodeDetectionTimings: the patch sets the kubelet's status update frequency on every node and the controller
// manager's grace period on a voting node, keeping the rest of their documents; the first node's generated
// configuration holds both.
func TestNodeDetectionTimings(t *testing.T) {
	const kubeletImage, managerImage = "ghcr.io/siderolabs/kubelet:v1.35.0", "registry.k8s.io/kube-controller-manager:v1.35.0"
	for name, tc := range map[string]struct {
		voting bool
		grace  []string
	}{
		"voting": {true, []string{"16s"}},
		"worker": {false, nil},
	} {
		kubelet := k8s.NewKubeletConfigV1Alpha1()
		kubelet.KubeletImage = kubeletImage
		manager := k8s.NewKubeControllerManagerConfigV1Alpha1()
		manager.PodImage = managerImage
		running := []config.Document{kubelet, manager}

		patch := nodeconfig.NodeDetectionPatch(running, tc.voting)
		p, err := configpatcher.LoadPatch(patch)
		if err != nil {
			t.Fatalf("%s: load patch: %v", name, err)
		}
		cfg, err := container.New(running...)
		if err != nil {
			t.Fatal(err)
		}
		out, err := configpatcher.Apply(configpatcher.WithConfig(cfg), []configpatcher.Patch{p})
		if err != nil {
			t.Fatalf("%s: apply patch: %v", name, err)
		}
		patched, err := out.Config()
		if err != nil {
			t.Fatal(err)
		}
		if frequency, grace := timings(patched.Documents()); frequency != "4s" || !slices.Equal(grace, tc.grace) {
			t.Errorf("%s: status update frequency %v, grace period %v; want 4s and %v", name, frequency, grace, tc.grace)
		}
		if args, env := managerElection(patched.Documents()); tc.voting &&
			(!maps.Equal(args, wantElectionArgs) || !maps.Equal(env, wantElectionEnv)) {
			t.Errorf("%s: controller manager election %v env %v, want %v and %v", name, args, env, wantElectionArgs, wantElectionEnv)
		} else if !tc.voting && (len(args) != 0 || len(env) != 0) {
			t.Errorf("%s: a worker's controller manager document got election %v env %v", name, args, env)
		}
		for _, doc := range patched.Documents() {
			if c, ok := doc.(interface{ Image() string }); ok && c.Image() != kubeletImage && c.Image() != managerImage {
				t.Errorf("%s: the patch changed the image of %s to %q", name, doc.Kind(), c.Image())
			}
		}
		if again := nodeconfig.NodeDetectionPatch(patched.Documents(), tc.voting); again != nil {
			t.Errorf("%s: patch %q for documents that hold the timings", name, again)
		}
	}

	if frequency, grace := timings(generated(t).Documents()); frequency != "4s" || !slices.Equal(grace, []string{"16s"}) {
		t.Errorf("generated: status update frequency %v, grace period %v; want 4s and 16s", frequency, grace)
	}
	if args, env := managerElection(generated(t).Documents()); !maps.Equal(args, wantElectionArgs) || !maps.Equal(env, wantElectionEnv) {
		t.Errorf("generated: controller manager election %v env %v, want %v and %v", args, env, wantElectionArgs, wantElectionEnv)
	}
	if patch := nodeconfig.NodeDetectionPatch(nil, true); patch != nil {
		t.Errorf("patch %q for a node without the documents", patch)
	}
}

// TestRenderWorkerMirrorsVotingNodes: a worker's mirrors send its pulls to the voting nodes' zot.
func TestRenderWorkerMirrorsVotingNodes(t *testing.T) {
	voting := []netip.Addr{netip.MustParseAddr("192.0.2.11")}
	docs := render(t, appliance(), nodeconfig.Node{IP: nodeIP, Link: runningLink(),
		Registry: &nodeconfig.Registry{CA: []byte("ca"), Upstreams: []string{"ghcr.io"}, Voting: voting}})
	var names []string
	for _, doc := range docs {
		if tls, ok := doc.(*cri.RegistryTLSConfigV1Alpha1); ok {
			names = append(names, tls.Name())
		}
	}
	if want := []string{"192.0.2.11:5443"}; !slices.Equal(names, want) {
		t.Errorf("mirror TLS for %v, want the voting node's zot %v", names, want)
	}
}

// TestRenderForwardsKernelLogWhileShippingLogs: the kernel log goes to the log collector on the node's loopback only
// while a log destination exists; its kind is managed, so the document is removed with the last destination.
func TestRenderForwardsKernelLogWhileShippingLogs(t *testing.T) {
	if !slices.Contains(nodeconfig.Kinds, runtime.KmsgLogKind) {
		t.Fatalf("kinds %v lack %s, so the document would never be removed", nodeconfig.Kinds, runtime.KmsgLogKind)
	}
	a := appliance()
	if got := kinds(render(t, a, nodeconfig.Node{IP: nodeIP, Link: runningLink()})); slices.Contains(got, runtime.KmsgLogKind) {
		t.Fatalf("kinds %v without a log destination", got)
	}

	a.Spec.Logging = &v1alpha1.LoggingSpec{Destinations: []v1alpha1.LogDestination{{Name: "siem", Protocol: v1alpha1.LogProtocolSyslog, Endpoint: "siem.example.com:6514"}}}
	docs := render(t, a, nodeconfig.Node{IP: nodeIP, Link: runningLink()})
	var kmsg *runtime.KmsgLogV1Alpha1
	for _, doc := range docs {
		if d, ok := doc.(*runtime.KmsgLogV1Alpha1); ok {
			kmsg = d
		}
	}
	if kmsg == nil {
		t.Fatalf("kinds %v, want %s while shipping logs", kinds(docs), runtime.KmsgLogKind)
	}
	if kmsg.Name() != "appliance" || kmsg.KmsgLogURL.String() != "tcp://127.0.0.1:5170/" {
		t.Errorf("kernel log %q to %q, want appliance to tcp://127.0.0.1:5170/", kmsg.Name(), kmsg.KmsgLogURL.String())
	}
	if _, err := withDocuments(t, generated(t), docs).ValidateAsClient(metalMode{}, validation.WithStrict()); err != nil {
		t.Fatalf("the configuration with the kernel log forwarding does not validate: %v", err)
	}
}

// TestLogForwardingPatch: through Talos's own patcher the patch sets the service logs' only destination to the log
// collector, replacing any other, and removes every destination when logs are no longer shipped; once the
// configuration forwards as asked, there is no patch.
func TestLogForwardingPatch(t *testing.T) {
	cfg := generated(t)
	if patch := nodeconfig.LogForwardingPatch(cfg.Documents(), false); patch != nil {
		t.Fatalf("patch %q for a node that forwards nothing", patch)
	}
	cfg = applyPatch(t, cfg, nodeconfig.LogForwardingPatch(cfg.Documents(), true))
	wantDestinations(t, cfg, "tcp://127.0.0.1:5170/")
	if patch := nodeconfig.LogForwardingPatch(cfg.Documents(), true); patch != nil {
		t.Errorf("patch %q for a node that forwards already", patch)
	}

	// A destination set past the manager is replaced, not kept next to the collector.
	cfg = applyPatch(t, cfg, []byte("machine:\n  logging:\n    destinations:\n      - endpoint: tcp://192.0.2.99:5170/\n        format: json_lines\n"))
	wantDestinations(t, cfg, "tcp://127.0.0.1:5170/", "tcp://192.0.2.99:5170/")
	cfg = applyPatch(t, cfg, nodeconfig.LogForwardingPatch(cfg.Documents(), true))
	wantDestinations(t, cfg, "tcp://127.0.0.1:5170/")

	cfg = applyPatch(t, cfg, nodeconfig.LogForwardingPatch(cfg.Documents(), false))
	wantDestinations(t, cfg)
	if patch := nodeconfig.LogForwardingPatch(cfg.Documents(), false); patch != nil {
		t.Errorf("patch %q for a node that no longer forwards", patch)
	}
	if patch := nodeconfig.LogForwardingPatch(nil, true); patch != nil {
		t.Errorf("patch %q without the v1alpha1 document", patch)
	}
}

// applyPatch applies patch to cfg as Talos does and checks that the result validates.
func applyPatch(t *testing.T, cfg coreconfig.Provider, patch []byte) coreconfig.Provider {
	t.Helper()
	p, err := configpatcher.LoadPatch(patch)
	if err != nil {
		t.Fatalf("load patch %q: %v", patch, err)
	}
	out, err := configpatcher.Apply(configpatcher.WithConfig(cfg), []configpatcher.Patch{p})
	if err != nil {
		t.Fatalf("apply patch %q: %v", patch, err)
	}
	patched, err := out.Config()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := patched.ValidateAsClient(metalMode{}, validation.WithStrict()); err != nil {
		t.Fatalf("the patched configuration does not validate: %v", err)
	}
	return patched
}

// wantDestinations checks the endpoints of the service log destinations of cfg, each as JSON lines.
func wantDestinations(t *testing.T, cfg coreconfig.Provider, want ...string) {
	t.Helper()
	var got []string
	for _, d := range cfg.Machine().Logging().Destinations() {
		if d.Format() != "json_lines" {
			t.Errorf("destination %s format %q, want json_lines", d.Endpoint(), d.Format())
		}
		got = append(got, d.Endpoint().String())
	}
	if !slices.Equal(got, want) {
		t.Errorf("service log destinations %v, want %v", got, want)
	}
}
