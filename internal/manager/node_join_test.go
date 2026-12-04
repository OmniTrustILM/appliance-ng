package manager

import (
	"encoding/pem"
	"net/netip"
	"slices"
	"testing"

	talosconfig "github.com/siderolabs/talos/pkg/machinery/config"
	configdoc "github.com/siderolabs/talos/pkg/machinery/config/config"
	"github.com/siderolabs/talos/pkg/machinery/config/configloader"
	"github.com/siderolabs/talos/pkg/machinery/config/generate/secrets"
	"github.com/siderolabs/talos/pkg/machinery/config/types/cri"
	"github.com/siderolabs/talos/pkg/machinery/config/types/runtime"
	"github.com/siderolabs/talos/pkg/machinery/config/types/security"

	"github.com/OmniTrustILM/appliance-ng/api/v1alpha1"
	"github.com/OmniTrustILM/appliance-ng/internal/machineconfig"
	"github.com/OmniTrustILM/appliance-ng/internal/nodeconfig"
	firstboot "github.com/OmniTrustILM/appliance-ng/internal/setup"
)

// joinedKinds are the kinds of the node documents a joining node gets before the node settings reach it.
var joinedKinds = []string{runtime.EnvironmentConfigKind, security.TrustedRootsConfig, cri.RegistryAuthConfig}

func ofJoinedKinds(docs []configdoc.Document) []configdoc.Document {
	return slices.DeleteFunc(slices.Clone(docs), func(d configdoc.Document) bool { return !slices.Contains(joinedKinds, d.Kind()) })
}

// TestJoinedNodeNeedsNoReboot: the proxy environment, the trusted CA certificates and the registry credentials a worker
// or a voting node joins with are those the node settings render for it once it is recorded, a voting node among the
// voting nodes, so that the first pass over the joined node changes none of them and records no reboot.
func TestJoinedNodeNeedsNoReboot(t *testing.T) {
	cert, _, err := firstboot.SelfSigned([]string{"ca"})
	if err != nil {
		t.Fatal(err)
	}
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Certificate[0]})
	bundle, err := secrets.NewBundle(secrets.NewClock(), talosconfig.TalosVersionCurrent)
	if err != nil {
		t.Fatal(err)
	}
	a := &v1alpha1.Appliance{Spec: v1alpha1.ApplianceSpec{Proxy: &v1alpha1.ProxySpec{HTTP: "http://proxy.example.com:3128", NoProxy: ".example.com"}}}
	creds := nodeconfig.Secrets{TrustedRoots: string(ca), Registries: []nodeconfig.RegistryAuth{{Host: "registry.example.com", Username: "pull", Password: "secret"}}}
	others := []netip.Addr{netip.MustParseAddr("10.0.2.15"), netip.MustParseAddr("10.0.2.17")}

	for _, role := range []v1alpha1.NodeRole{v1alpha1.NodeRoleWorker, v1alpha1.NodeRoleVoting} {
		t.Run(string(role), func(t *testing.T) {
			entry := v1alpha1.ClusterNode{HostName: "ilm2.example.com", Address: "10.0.2.16/24", Role: role}
			joined, err := machineconfig.Join(bundle, machineconfig.JoinInput{
				Role: role, ClusterName: "ilm", HostName: entry.HostName, Link: testLink,
				Address: netip.MustParsePrefix(entry.Address), Gateway: netip.MustParseAddr("10.0.2.1"), Endpoint: machineconfig.Endpoint("10.0.2.100"),
				ServiceAccountIssuer: machineconfig.Endpoint("10.0.2.15"), CertSANs: []string{"10.0.2.15"},
				InstallerImage: "ghcr.io/example/installer:1.0.0", TrustedCA: ca, Proxy: nodeconfig.ProxyOf(a.Spec.Proxy), Secrets: creds,
				Mirrors: machineconfig.Mirrors{Upstreams: []string{"ghcr.io"}, Voting: others},
			})
			if err != nil {
				t.Fatal(err)
			}
			cfg, err := configloader.NewFromBytes(joined)
			if err != nil {
				t.Fatal(err)
			}
			// Recorded, a voting node is the last of the voting nodes; a worker pulls through the others' zot.
			voting, zot := others, &nodeconfig.Registry{CA: ca, Upstreams: []string{"ghcr.io"}, Voting: others}
			if role == v1alpha1.NodeRoleVoting {
				voting, zot.Voting = append(slices.Clone(others), netip.MustParseAddr("10.0.2.16")), nil
			}
			rendered, err := nodeconfig.Render(a, nodeconfig.Node{Entry: &entry, IP: "10.0.2.16", Registry: zot, Voting: voting}, creds)
			if err != nil {
				t.Fatal(err)
			}
			running := ofJoinedKinds(cfg.Documents())
			replace, remove, err := changes(running, ofJoinedKinds(rendered))
			if err != nil {
				t.Fatal(err)
			}
			if len(replace) != 0 || len(remove) != 0 || needsReboot(running, replace, remove) {
				t.Errorf("replace %v, remove %v, want the joined node's documents kept", documentIDs(replace), remove)
			}
		})
	}
}
