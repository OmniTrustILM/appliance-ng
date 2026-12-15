// Package nodeconfig builds the Talos documents of the node settings the appliance manages, for the first boot and
// for the Appliance Manager, and validates those settings.
package nodeconfig

import (
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/siderolabs/go-pointer"
	"github.com/siderolabs/talos/pkg/machinery/config/config"
	"github.com/siderolabs/talos/pkg/machinery/config/types/cri"
	"github.com/siderolabs/talos/pkg/machinery/config/types/k8s"
	"github.com/siderolabs/talos/pkg/machinery/config/types/meta"
	"github.com/siderolabs/talos/pkg/machinery/config/types/network"
	"github.com/siderolabs/talos/pkg/machinery/config/types/runtime"
	"github.com/siderolabs/talos/pkg/machinery/config/types/security"
	talosconfig "github.com/siderolabs/talos/pkg/machinery/config/types/v1alpha1"
	"github.com/siderolabs/talos/pkg/machinery/constants"
	"github.com/siderolabs/talos/pkg/machinery/nethelpers"

	"github.com/OmniTrustILM/appliance-ng/internal/release"
)

// TrustedRootsName is the name of the document with the additional trusted CA certificates.
const TrustedRootsName = "appliance"

// timeSyncBootTimeout bounds the wait for NTP at boot: without a reachable NTP server Talos never reports time as
// synced and refuses to bootstrap etcd, so it trusts the hardware clock after this long.
const timeSyncBootTimeout = 30 * time.Second

// Proxy is the outbound HTTP proxy of the node and its services.
type Proxy struct {
	HTTP, HTTPS, NoProxy string
}

// HostnameConfig returns the document that gives the node the host name name, without an automatic name.
func HostnameConfig(name string) *network.HostnameConfigV1Alpha1 {
	doc := network.NewHostnameConfigV1Alpha1()
	doc.ConfigAuto = pointer.To(nethelpers.AutoHostnameKindOff)
	doc.ConfigHostname = name
	return doc
}

// LinkConfig returns the document that puts the static address on link, with the default route through gateway.
func LinkConfig(link string, address netip.Prefix, gateway netip.Addr) *network.LinkConfigV1Alpha1 {
	doc := network.NewLinkConfigV1Alpha1(link)
	doc.LinkUp = pointer.To(true)
	doc.LinkAddresses = []network.AddressConfig{{AddressAddress: address}}
	return WithGateway(doc, gateway)
}

// WithGateway returns a copy of link whose only route is the default route through gateway, or without routes for
// the zero gateway. Everything else of link, its addresses included, is kept.
func WithGateway(link *network.LinkConfigV1Alpha1, gateway netip.Addr) *network.LinkConfigV1Alpha1 {
	doc := link.DeepCopy()
	doc.LinkRoutes = nil
	if gateway.IsValid() {
		doc.LinkRoutes = []network.RouteConfig{{RouteGateway: meta.Addr{Addr: gateway}}}
	}
	return doc
}

// ResolverConfig returns the document with the name servers dns, keeping the host DNS cache that the generated
// configuration enables; empty dns keeps the name servers Talos uses.
func ResolverConfig(dns []netip.Addr) *network.ResolverConfigV1Alpha1 {
	doc := network.NewResolverConfigV1Alpha1()
	doc.ResolverHostDNS = network.HostDNSConfig{
		HostDNSEnabled:              pointer.To(true),
		HostDNSForwardKubeDNSToHost: pointer.To(true),
	}
	for _, addr := range dns {
		doc.ResolverNameservers = append(doc.ResolverNameservers, network.NameserverConfig{Address: meta.Addr{Addr: addr}})
	}
	return doc
}

// TimeSyncConfig returns the document with the time servers ntp, host names or addresses; empty ntp keeps the Talos
// default servers.
func TimeSyncConfig(ntp []string) *network.TimeSyncConfigV1Alpha1 {
	doc := network.NewTimeSyncConfigV1Alpha1()
	doc.TimeBootTimeout = timeSyncBootTimeout
	if len(ntp) > 0 {
		doc.TimeNTP = &network.NTPConfig{Servers: ntp}
	}
	return doc
}

// EnvironmentConfig returns the document with the environment of the node's services: client-go's HTTP/2 health
// check, so that the kubelet drops a connection held to a lost node's API server, through KubePrism, before its node
// misses the grace period, and the proxy environment of p for the node at nodeIP, which reaches the zot of the voting
// nodes at mirrors past the proxy.
func EnvironmentConfig(p *Proxy, nodeIP string, mirrors []netip.Addr) *runtime.EnvironmentV1Alpha1 {
	doc := runtime.NewEnvironmentV1Alpha1()
	doc.EnvironmentVariables = map[string]string{}
	for _, e := range http2Env {
		doc.EnvironmentVariables[e[0]] = e[1]
	}
	if p == nil {
		return doc
	}
	extra := make([]string, 0, len(mirrors)+1)
	for _, addr := range mirrors {
		if addr.String() != nodeIP {
			extra = append(extra, addr.String())
		}
	}
	if p.NoProxy != "" {
		extra = append(extra, p.NoProxy)
	}
	doc.EnvironmentVariables["NO_PROXY"] = NoProxy(nodeIP, strings.Join(extra, ","))
	for name, value := range map[string]string{"HTTP_PROXY": p.HTTP, "HTTPS_PROXY": p.HTTPS} {
		if value != "" {
			doc.EnvironmentVariables[name] = value
		}
	}
	return doc
}

// NoProxy returns the no-proxy list for the node at nodeIP: what the cluster reaches on the node itself, through
// its pod and service networks and by its cluster names comes first, so that etcd, the kubelet and in-cluster
// traffic never go through the proxy, then the administrator's entries extra. An empty nodeIP is left out.
func NoProxy(nodeIP, extra string) string {
	entries := []string{"localhost", "127.0.0.1"}
	if nodeIP != "" {
		entries = append(entries, nodeIP)
	}
	entries = append(entries, constants.DefaultIPv4PodCIDR, constants.DefaultIPv4ServiceCIDR, ".svc", "."+constants.DefaultDNSDomain)
	if extra != "" {
		entries = append(entries, extra)
	}
	return strings.Join(entries, ",")
}

// TrustedRootsConfig returns the document that adds the CA certificates of the PEM bundle to those the node trusts.
func TrustedRootsConfig(bundle string) *security.TrustedRootsConfigV1Alpha1 {
	doc := security.NewTrustedRootsConfigV1Alpha1()
	doc.MetaName = TrustedRootsName
	doc.Certificates = bundle
	return doc
}

// RegistryAuthConfig returns the document with the credentials the node, and every workload, pulls images from the
// registry of r with.
func RegistryAuthConfig(r RegistryAuth) *cri.RegistryAuthConfigV1Alpha1 {
	doc := cri.NewRegistryAuthConfigV1Alpha1(r.Host)
	doc.RegistryUsername = r.Username
	doc.RegistryPassword = r.Password
	return doc
}

// mirrorPort is the port zot listens on.
const mirrorPort = "5443"

// MirrorHost is where zot serves the node: its loopback address and zot's port.
const MirrorHost = "127.0.0.1:" + mirrorPort

// RegistryMirrors returns the documents that send the pulls from each registry of upstreams to zot first, trusting
// the CA caPEM: on a voting node, empty votingAddrs, to its own zot; on a worker or a joining node to the zot of each
// voting node at votingAddrs, in turn. A pull zot cannot serve falls back to the upstream registry.
func RegistryMirrors(caPEM []byte, upstreams []string, votingAddrs []netip.Addr) []config.Document {
	hosts := []string{MirrorHost}
	if len(votingAddrs) > 0 {
		hosts = make([]string, 0, len(votingAddrs))
		for _, addr := range votingAddrs {
			hosts = append(hosts, net.JoinHostPort(addr.String(), mirrorPort))
		}
	}
	docs := make([]config.Document, 0, len(upstreams)+len(hosts))
	for _, upstream := range upstreams {
		doc := cri.NewRegistryMirrorConfigV1Alpha1(upstream)
		for _, host := range hosts {
			doc.RegistryEndpoints = append(doc.RegistryEndpoints, cri.RegistryEndpoint{
				// zot keeps each image under its upstream registry's name.
				EndpointURL:          meta.URL{URL: &url.URL{Scheme: "https", Host: host, Path: "/v2/" + release.MirrorPath(upstream)}},
				EndpointOverridePath: pointer.To(true),
			})
		}
		docs = append(docs, doc)
	}
	for _, host := range hosts {
		tls := cri.NewRegistryTLSConfigV1Alpha1(host)
		tls.TLSCA = string(caPEM)
		docs = append(docs, tls)
	}
	return docs
}

// Node-loss detection: the controller manager marks a node NotReady once it sent no status for nodeMonitorGracePeriod,
// four of the kubelet's status updates every nodeStatusUpdateFrequency.
const (
	nodeMonitorGracePeriod    = "16s"
	nodeStatusUpdateFrequency = "4s"

	nodeMonitorGracePeriodArg    = "node-monitor-grace-period"
	nodeStatusUpdateFrequencyKey = "nodeStatusUpdateFrequency"
)

// managerArgs are the controller manager's arguments on a voting node: the grace period and a leader election that
// replaces a lost leader within about 8 s, renewing within its lease.
var managerArgs = [][2]string{
	{nodeMonitorGracePeriodArg, nodeMonitorGracePeriod},
	{"leader-elect-lease-duration", "8s"},
	{"leader-elect-renew-deadline", "6s"},
	{"leader-elect-retry-period", "2s"},
}

// http2Env is client-go's HTTP/2 health check for the controller manager and the node's services: a connection held
// to a lost node's API server, through KubePrism, is dropped after 5 s idle and a 3 s ping.
var http2Env = [][2]string{{"HTTP2_READ_IDLE_TIMEOUT_SECONDS", "5"}, {"HTTP2_PING_TIMEOUT_SECONDS", "3"}}

// NodeDetectionKinds are the kinds of the documents that hold the node-loss detection timings.
var NodeDetectionKinds = []string{k8s.KubeletConfig, k8s.KubeControllerManagerConfig}

// NodeDetectionPatch returns the strategic merge patch that sets the node-loss detection timings in those documents
// of docs that lack them: the kubelet's status update frequency on every node and, on a voting node, the controller
// manager's grace period, leader election and HTTP/2 health check. It is nil when docs hold the timings or lack those
// documents; a patch never adds one, as the documents name the images of their component.
func NodeDetectionPatch(docs []config.Document, voting bool) []byte {
	var parts []string
	for _, doc := range docs {
		switch d := doc.(type) {
		case *k8s.KubeletConfigV1Alpha1:
			if d.KubeletConfig.Object[nodeStatusUpdateFrequencyKey] != nodeStatusUpdateFrequency {
				parts = append(parts, fmt.Sprintf("apiVersion: v1alpha1\nkind: %s\nconfig:\n  %s: %s\n",
					k8s.KubeletConfig, nodeStatusUpdateFrequencyKey, nodeStatusUpdateFrequency))
			}
		case *k8s.KubeControllerManagerConfigV1Alpha1:
			if voting && !managerTimed(d) {
				parts = append(parts, managerPatch())
			}
		}
	}
	if len(parts) == 0 {
		return nil
	}
	return []byte(strings.Join(parts, "---\n"))
}

// managerTimed reports whether d holds every argument and variable of managerArgs and http2Env.
func managerTimed(d *k8s.KubeControllerManagerConfigV1Alpha1) bool {
	args := d.PodArgs.ToMap()
	for _, a := range managerArgs {
		if !slices.Equal(args[a[0]], []string{a[1]}) {
			return false
		}
	}
	for _, e := range http2Env {
		if d.PodEnv[e[0]] != e[1] {
			return false
		}
	}
	return true
}

// managerPatch is the controller manager document part of the patch.
func managerPatch() string {
	var b strings.Builder
	fmt.Fprintf(&b, "apiVersion: v1alpha1\nkind: %s\nextraArgs:\n", k8s.KubeControllerManagerConfig)
	for _, a := range managerArgs {
		fmt.Fprintf(&b, "  %s: %s\n", a[0], a[1])
	}
	b.WriteString("env:\n")
	for _, e := range http2Env {
		fmt.Fprintf(&b, "  %s: %q\n", e[0], e[1])
	}
	return b.String()
}

// LogForwardPort is the port on the node's loopback where the log collector receives the node's Talos logs.
const LogForwardPort = 5170

// logForwardURL is where a node forwards its service and kernel logs while the appliance ships logs: the log
// collector on the node itself, never another node.
var logForwardURL = url.URL{Scheme: "tcp", Host: net.JoinHostPort("127.0.0.1", strconv.Itoa(LogForwardPort)), Path: "/"}

// LogForwardEndpoint is where a node forwards its service and kernel logs while the appliance ships logs.
var LogForwardEndpoint = logForwardURL.String()

// KmsgLogName is the name of the document that forwards the kernel log.
const KmsgLogName = "appliance"

// logForwardFormat is the format of the service logs the node forwards.
const logForwardFormat = "json_lines"

// KmsgLogConfig returns the document that forwards the node's kernel log to LogForwardEndpoint.
func KmsgLogConfig() *runtime.KmsgLogV1Alpha1 {
	doc := runtime.NewKmsgLogV1Alpha1()
	doc.MetaName = KmsgLogName
	u := logForwardURL
	doc.KmsgLogURL = meta.URL{URL: &u}
	return doc
}

// LogForwardingKinds are the kinds of the documents that hold the forwarding of the node's service logs.
var LogForwardingKinds = []string{talosconfig.Version}

// LogForwardingPatch returns the strategic merge patch that makes the v1alpha1 document among docs forward the
// node's service logs to LogForwardEndpoint as JSON lines with forward, and to no destination without. It is nil
// when the document already does so or docs lack it. The patch deletes machine.logging before it sets the
// destination, so that the destinations are replaced rather than merged.
func LogForwardingPatch(docs []config.Document, forward bool) []byte {
	idx := slices.IndexFunc(docs, func(d config.Document) bool { _, ok := d.(*talosconfig.Config); return ok })
	if idx < 0 {
		return nil
	}
	dests := loggingDestinations(docs[idx].(*talosconfig.Config))
	if (forward && forwardsToCollector(dests)) || (!forward && len(dests) == 0) {
		return nil
	}
	patch := "version: v1alpha1\nmachine:\n  logging:\n    $patch: delete\n"
	if forward {
		patch += fmt.Sprintf("---\nversion: v1alpha1\nmachine:\n  logging:\n    destinations:\n      - endpoint: %s\n        format: %s\n",
			LogForwardEndpoint, logForwardFormat)
	}
	return []byte(patch)
}

// loggingDestinations returns the service log destinations of c.
func loggingDestinations(c *talosconfig.Config) []talosconfig.LoggingDestination {
	if c.MachineConfig == nil || c.MachineConfig.MachineLogging == nil {
		return nil
	}
	return c.MachineConfig.MachineLogging.LoggingDestinations
}

// forwardsToCollector reports whether dests is LogForwardEndpoint alone, as JSON lines.
func forwardsToCollector(dests []talosconfig.LoggingDestination) bool {
	if len(dests) != 1 {
		return false
	}
	d := dests[0]
	return d.LoggingEndpoint != nil && d.LoggingEndpoint.URL != nil && d.LoggingEndpoint.String() == LogForwardEndpoint &&
		d.LoggingFormat == logForwardFormat && len(d.LoggingExtraTags) == 0
}
