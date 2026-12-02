package addons

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"io/fs"
	"net/netip"
	"slices"
	"testing"
	"testing/fstest"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	k8syaml "k8s.io/apimachinery/pkg/util/yaml"
	"sigs.k8s.io/yaml"

	"github.com/OmniTrustILM/appliance-ng/addons"
)

var votingAddrs = []netip.Addr{netip.MustParseAddr("10.0.1.12"), netip.MustParseAddr("10.0.1.11")}

// clusterFile decodes every object of the add-on file as the add-on pass applies it on the voting nodes at addrs.
func clusterFile(t *testing.T, file string, addrs []netip.Addr) []map[string]any {
	t.Helper()
	data, err := fs.ReadFile(Patched(addons.FS, ClusterPatches(addrs)), file)
	if err != nil {
		t.Fatal(err)
	}
	var out []map[string]any
	reader := k8syaml.NewYAMLReader(bufio.NewReader(bytes.NewReader(data)))
	for {
		doc, err := reader.Read()
		if errors.Is(err, io.EOF) {
			return out
		}
		if err != nil {
			t.Fatal(err)
		}
		var obj map[string]any
		if err := yaml.Unmarshal(doc, &obj); err != nil {
			t.Fatal(err)
		}
		if obj != nil {
			out = append(out, obj)
		}
	}
}

// clusterDeployment returns the Deployment namespace/name of the add-on file as the add-on pass applies it.
func clusterDeployment(t *testing.T, file, namespace, name string, addrs []netip.Addr) *appsv1.Deployment {
	t.Helper()
	for _, obj := range clusterFile(t, file, addrs) {
		meta := obj["metadata"].(map[string]any)
		if obj["kind"] != "Deployment" || meta["namespace"] != namespace || meta["name"] != name {
			continue
		}
		data, err := yaml.Marshal(obj)
		if err != nil {
			t.Fatal(err)
		}
		d := &appsv1.Deployment{}
		if err := yaml.Unmarshal(data, d); err != nil {
			t.Fatal(err)
		}
		return d
	}
	t.Fatalf("%s has no Deployment %s/%s", file, namespace, name)
	return nil
}

// TestAddonsTolerateUnreachable60s moves the single-replica add-ons off a lost node after 60 s instead of 300 s.
func TestAddonsTolerateUnreachable60s(t *testing.T) {
	for _, c := range []struct{ file, namespace, name string }{
		{"cert-manager.yaml", "cert-manager", "cert-manager"},
		{"cert-manager.yaml", "cert-manager", "cert-manager-cainjector"},
		{"cert-manager.yaml", "cert-manager", "cert-manager-webhook"},
		{"rabbitmq-cluster-operator.yaml", "rabbitmq-system", "rabbitmq-cluster-operator"},
		{"rabbitmq-topology-operator.yaml", "rabbitmq-system", "messaging-topology-operator"},
		{"keycloak-operator.yaml", "keycloak", "keycloak-operator"},
		{"ilm-operator.yaml", "ilm-operator-system", "ilm-operator-controller-manager"},
	} {
		d := clusterDeployment(t, c.file, c.namespace, c.name, votingAddrs)
		if d.Spec.Replicas != nil && *d.Spec.Replicas != 1 {
			t.Errorf("%s: %d replicas, want a single-replica add-on", c.name, *d.Spec.Replicas)
		}
		found := slices.ContainsFunc(d.Spec.Template.Spec.Tolerations, func(tol corev1.Toleration) bool {
			return tol.Key == "node.kubernetes.io/unreachable" && tol.Operator == corev1.TolerationOpExists &&
				tol.Effect == corev1.TaintEffectNoExecute && tol.TolerationSeconds != nil && *tol.TolerationSeconds == 60
		})
		if !found {
			t.Errorf("%s: tolerations %+v, want unreachable for 60 s", c.name, d.Spec.Template.Spec.Tolerations)
		}
	}
	cnpg := clusterDeployment(t, "cnpg.yaml", "cnpg-system", "cnpg-controller-manager", votingAddrs)
	if len(cnpg.Spec.Template.Spec.Tolerations) != 0 {
		t.Errorf("the CloudNativePG operator tolerates %+v; it runs twice instead", cnpg.Spec.Template.Spec.Tolerations)
	}
}

// TestCNPGOperatorReplicasFollowVotingNodes runs the CloudNativePG operator once on one voting node, so that no
// replica waits for a node, and twice from two voting nodes on.
func TestCNPGOperatorReplicasFollowVotingNodes(t *testing.T) {
	three := append(slices.Clone(votingAddrs), netip.MustParseAddr("10.0.1.13"))
	for _, c := range []struct {
		addrs []netip.Addr
		want  int32
	}{{nil, 1}, {votingAddrs[:1], 1}, {votingAddrs, 2}, {three, 2}} {
		d := clusterDeployment(t, "cnpg.yaml", "cnpg-system", "cnpg-controller-manager", c.addrs)
		if d.Spec.Replicas == nil || *d.Spec.Replicas != c.want {
			t.Errorf("%d voting nodes: replicas %v, want %d", len(c.addrs), d.Spec.Replicas, c.want)
		}
	}
}

// TestCNPGOperatorTwoReplicasSpread runs the CloudNativePG operator twice, on two voting nodes, and a rollout replaces
// the replicas without a surge pod that could not be placed.
func TestCNPGOperatorTwoReplicasSpread(t *testing.T) {
	d := clusterDeployment(t, "cnpg.yaml", "cnpg-system", "cnpg-controller-manager", votingAddrs)
	if d.Spec.Replicas == nil || *d.Spec.Replicas != 2 {
		t.Errorf("replicas %v, want 2", d.Spec.Replicas)
	}
	s := d.Spec.Strategy
	if s.Type != appsv1.RollingUpdateDeploymentStrategyType || s.RollingUpdate == nil ||
		s.RollingUpdate.MaxSurge.IntValue() != 0 || s.RollingUpdate.MaxUnavailable.IntValue() != 1 {
		t.Errorf("strategy %+v, want no surge and one unavailable", s)
	}
	affinity := d.Spec.Template.Spec.Affinity
	if affinity == nil || affinity.NodeAffinity == nil || affinity.PodAntiAffinity == nil {
		t.Fatalf("affinity %+v, want node affinity and pod anti-affinity", affinity)
	}
	terms := affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution
	if terms == nil || len(terms.NodeSelectorTerms) != 1 || len(terms.NodeSelectorTerms[0].MatchExpressions) != 1 ||
		terms.NodeSelectorTerms[0].MatchExpressions[0].Key != "node-role.kubernetes.io/control-plane" ||
		terms.NodeSelectorTerms[0].MatchExpressions[0].Operator != corev1.NodeSelectorOpExists {
		t.Errorf("node affinity %+v, want the control-plane role required", affinity.NodeAffinity)
	}
	anti := affinity.PodAntiAffinity.RequiredDuringSchedulingIgnoredDuringExecution
	if len(anti) != 1 || anti[0].TopologyKey != "kubernetes.io/hostname" || anti[0].LabelSelector == nil ||
		!equalMaps(anti[0].LabelSelector.MatchLabels, d.Spec.Selector.MatchLabels) ||
		!slices.Equal(anti[0].MatchLabelKeys, []string{"pod-template-hash"}) {
		t.Errorf("pod anti-affinity %+v, want one replica of a revision per host, selected as the Deployment selects", anti)
	}
}

func equalMaps(a, b map[string]string) bool {
	if len(a) != len(b) || len(a) == 0 {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

// TestCoreDNSSpread spreads CoreDNS over the voting nodes, on one node as well, and rolls it out again when the
// number of voting nodes changes, so that a node that joins gets a replica.
func TestCoreDNSSpread(t *testing.T) {
	annotations := map[int]string{}
	for _, addrs := range [][]netip.Addr{votingAddrs[:1], votingAddrs} {
		d := clusterDeployment(t, "coredns.yaml", "kube-system", "coredns", addrs)
		spread := d.Spec.Template.Spec.TopologySpreadConstraints
		if len(spread) != 1 || spread[0].MaxSkew != 1 || spread[0].TopologyKey != "kubernetes.io/hostname" ||
			spread[0].WhenUnsatisfiable != corev1.DoNotSchedule || spread[0].LabelSelector == nil ||
			spread[0].LabelSelector.MatchLabels["k8s-app"] != "kube-dns" ||
			!slices.Equal(spread[0].MatchLabelKeys, []string{"pod-template-hash"}) {
			t.Errorf("topology spread %+v, want the replicas of a revision spread by host", spread)
		}
		if d.Spec.Selector != nil || len(d.Spec.Template.Spec.Containers) != 0 || d.Spec.Replicas != nil ||
			d.Spec.Template.Spec.Affinity != nil {
			t.Errorf("CoreDNS %+v sets fields Talos owns", d.Spec)
		}
		annotations[len(addrs)] = d.Spec.Template.Annotations[VotingNodesAnnotation]
	}
	if annotations[1] != "1" || annotations[2] != "2" {
		t.Errorf("pod template annotations %v, want the number of voting nodes", annotations)
	}
}

// TestZotCertificateCoversVotingNodes lets the other nodes pull from each voting node's zot by its address.
func TestZotCertificateCoversVotingNodes(t *testing.T) {
	for _, c := range []struct {
		addrs []netip.Addr
		want  []any
	}{
		{nil, []any{"127.0.0.1"}},
		{votingAddrs, []any{"127.0.0.1", "10.0.1.11", "10.0.1.12"}},
	} {
		var ips []any
		for _, obj := range clusterFile(t, "zot.yaml", c.addrs) {
			if obj["kind"] == "Certificate" {
				ips, _ = obj["spec"].(map[string]any)["ipAddresses"].([]any)
			}
		}
		if !slices.Equal(ips, c.want) {
			t.Errorf("voting nodes %v: zot-tls IP addresses %v, want %v", c.addrs, ips, c.want)
		}
	}
}

func TestPatchedServesOtherFilesUnchanged(t *testing.T) {
	deployment := "apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: a\n  namespace: ns\n"
	files := fstest.MapFS{
		"a.yaml":           {Data: []byte(deployment)},
		"b.yaml":           {Data: []byte("# comment\nkind: ConfigMap\n")},
		"charts/chart.tgz": {Data: []byte("binary")},
	}
	fsys := Patched(files, []Patch{{Kind: "Deployment", Namespace: "ns", Name: "a", Apply: func(obj map[string]any) error {
		obj["spec"] = map[string]any{"replicas": int64(3)}
		return nil
	}}})
	got, err := fs.ReadFile(fsys, "a.yaml")
	if err != nil || !bytes.Contains(got, []byte("replicas: 3")) {
		t.Errorf("patched = %q, %v; want the replicas set", got, err)
	}
	f, err := fsys.Open("a.yaml")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	if info, err := f.Stat(); err != nil || info.Size() != int64(len(got)) {
		t.Errorf("Stat = %v, %v; want the patched size %d", info, err, len(got))
	}
	for name, want := range map[string]string{"b.yaml": "# comment\nkind: ConfigMap\n", "charts/chart.tgz": "binary"} {
		if got, err := fs.ReadFile(fsys, name); err != nil || string(got) != want {
			t.Errorf("%s = %q, %v; want it unchanged", name, got, err)
		}
	}
	if _, err := fsys.Open("missing.yaml"); err == nil {
		t.Error("Open of a missing file: want an error")
	}
	if got := Patched(files, nil); !isMapFS(got) {
		t.Errorf("Patched without patches = %T, want the files themselves", got)
	}
	failing := Patched(files, []Patch{{Kind: "Deployment", Namespace: "ns", Name: "a", Apply: func(map[string]any) error {
		return errors.New("broken")
	}}})
	if _, err := fs.ReadFile(failing, "a.yaml"); err == nil {
		t.Error("a failing patch: want an error")
	}
}

func isMapFS(fsys fs.FS) bool {
	_, ok := fsys.(fstest.MapFS)
	return ok
}

// TestCNPGOperatorHTTP2Timeouts lets the CloudNativePG operator drop its connection to a lost node's API server within
// 15 s, at any number of voting nodes, keeping the manifest's own variables.
func TestCNPGOperatorHTTP2Timeouts(t *testing.T) {
	for _, addrs := range [][]netip.Addr{nil, votingAddrs} {
		d := clusterDeployment(t, "cnpg.yaml", "cnpg-system", "cnpg-controller-manager", addrs)
		containers := d.Spec.Template.Spec.Containers
		if len(containers) != 1 {
			t.Fatalf("containers %+v, want the operator's", containers)
		}
		env := map[string]string{}
		for _, v := range containers[0].Env {
			if _, seen := env[v.Name]; seen {
				t.Errorf("%s set twice", v.Name)
			}
			env[v.Name] = v.Value
		}
		if env["HTTP2_READ_IDLE_TIMEOUT_SECONDS"] != "10" || env["HTTP2_PING_TIMEOUT_SECONDS"] != "5" {
			t.Errorf("%d voting nodes: env %v, want the HTTP/2 health check after 10 s, its ping timing out after 5 s", len(addrs), env)
		}
		if _, ok := env["OPERATOR_IMAGE_NAME"]; !ok {
			t.Errorf("env %v lost the manifest's variables", env)
		}
	}
}

func TestCNPGOperatorRejectsMalformedDeployments(t *testing.T) {
	selector := map[string]any{"matchLabels": map[string]any{"app": "cnpg"}}
	tests := []struct {
		name string
		spec map[string]any
	}{
		{"selector labels are not a map", map[string]any{"selector": map[string]any{"matchLabels": "x"}}},
		{"containers are not a list", map[string]any{"selector": selector, "template": map[string]any{"spec": map[string]any{"containers": "x"}}}},
		{"a container is not an object", map[string]any{"selector": selector, "template": map[string]any{"spec": map[string]any{"containers": []any{"x"}}}}},
		{"env is not a list", map[string]any{"selector": selector, "template": map[string]any{"spec": map[string]any{"containers": []any{map[string]any{"env": "x"}}}}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := cnpgOperator(2)(map[string]any{"spec": tt.spec}); err == nil {
				t.Error("the malformed Deployment was patched")
			}
		})
	}
}
