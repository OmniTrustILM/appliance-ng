package addons

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/OmniTrustILM/appliance-ng/internal/kube"
	"github.com/OmniTrustILM/appliance-ng/internal/registry"
	"github.com/OmniTrustILM/appliance-ng/internal/release"
	"github.com/OmniTrustILM/appliance-ng/internal/update"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	k8syaml "k8s.io/apimachinery/pkg/util/yaml"
	"sigs.k8s.io/yaml"
)

var conditionOf = map[string]string{
	"CustomResourceDefinition": "Established",
	"Deployment":               "Available",
	"DaemonSet":                "Rollout",
	"Node":                     "Ready",
	"Platform":                 "Available",
}

func loadSteps(t *testing.T) []kube.Step {
	t.Helper()
	steps, err := kube.LoadSteps(FS)
	if err != nil {
		t.Fatal(err)
	}
	return steps
}

func TestOrderSteps(t *testing.T) {
	want := []string{"cilium", "coredns", "device-plugin", "storage", "cert-manager", "cnpg", "rabbitmq", "keycloak", "traefik", "ilm-operator", "registry"}
	var got []string
	for _, step := range loadSteps(t) {
		got = append(got, step.Name)
		if len(step.Wait) == 0 {
			t.Errorf("step %s has no wait", step.Name)
		}
		for _, w := range step.Wait {
			if cond, ok := conditionOf[w.Kind]; !ok || cond != w.For {
				t.Errorf("step %s: wait for %s %s/%s: %q is not allowed", step.Name, w.Kind, w.Namespace, w.Name, w.For)
			}
			if w.Name == "" && w.Kind != "Node" {
				t.Errorf("step %s: wait for %s has no name", step.Name, w.Kind)
			}
		}
	}
	if !slices.Equal(got, want) {
		t.Errorf("steps = %v, want %v", got, want)
	}
}

func TestOrderCoversEveryFile(t *testing.T) {
	m, err := release.Load("../release.yaml")
	if err != nil {
		t.Fatal(err)
	}
	pinned := map[string]bool{}
	for _, addon := range m.Addons {
		pinned[addon.File] = true
	}

	applied := map[string]int{}
	for _, step := range loadSteps(t) {
		for _, file := range step.Files {
			applied[file]++
			if _, err := fs.Stat(FS, file); err != nil {
				t.Errorf("step %s: %v", step.Name, err)
			}
			if !pinned[file] {
				t.Errorf("step %s: %s is not pinned in release.yaml", step.Name, file)
			}
		}
	}

	files, err := fs.Glob(FS, "*.yaml")
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range files {
		want := 1
		// The first-boot service applies manager.yaml; no step does.
		if file == "order.yaml" || file == "platform.yaml" || file == "manager.yaml" {
			want = 0
		}
		if applied[file] != want {
			t.Errorf("%s is applied %d times, want %d", file, applied[file], want)
		}
	}
}

func TestPlatformMatchesRelease(t *testing.T) {
	m, err := release.Load("../release.yaml")
	if err != nil {
		t.Fatal(err)
	}
	data, err := fs.ReadFile(FS, "platform.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var platform struct {
		Spec struct {
			Version string `json:"version"`
			Common  struct {
				HostName string `json:"hostName"`
			} `json:"common"`
		} `json:"spec"`
	}
	if err := yaml.Unmarshal(data, &platform); err != nil {
		t.Fatal(err)
	}
	if platform.Spec.Version != m.Platform.ILMVersion {
		t.Errorf("platform.yaml version = %q, release.yaml platform.ilmVersion = %q", platform.Spec.Version, m.Platform.ILMVersion)
	}
	if platform.Spec.Common.HostName != m.Platform.HostName {
		t.Errorf("platform.yaml hostName = %q, release.yaml platform.hostName = %q", platform.Spec.Common.HostName, m.Platform.HostName)
	}
}

func TestManagerManifest(t *testing.T) {
	m, err := release.Load("../release.yaml")
	if err != nil {
		t.Fatal(err)
	}
	data, err := fs.ReadFile(FS, "manager.yaml")
	if err != nil {
		t.Fatal(err)
	}
	crd, err := os.ReadFile("../config/crd/appliance.otilm.com_appliances.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.HasPrefix(data, crd) {
		t.Error("manager.yaml does not start with the generated Appliance CRD; run make manifests")
	}
	// The first-boot service applies manager.yaml only while the DaemonSet is missing, so the DaemonSet must be
	// applied last: its presence means the whole manifest was applied.
	all := docs(t, "manager.yaml")
	if last := all[len(all)-1]; last["kind"] != "DaemonSet" {
		t.Errorf("manager.yaml ends with a %v, want the DaemonSet", last["kind"])
	}

	var images []string
	reader := k8syaml.NewYAMLReader(bufio.NewReader(bytes.NewReader(data)))
	for {
		doc, err := reader.Read()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		var obj struct {
			Kind string `json:"kind"`
			Spec struct {
				Template struct {
					Spec struct {
						Containers []struct {
							Image string `json:"image"`
						} `json:"containers"`
					} `json:"spec"`
				} `json:"template"`
			} `json:"spec"`
		}
		if err := yaml.Unmarshal(doc, &obj); err != nil {
			t.Fatal(err)
		}
		for _, c := range obj.Spec.Template.Spec.Containers {
			images = append(images, c.Image)
		}
	}
	if len(images) != 1 || images[0] != m.ManagerImage {
		t.Errorf("manager.yaml images = %v, want only the placeholder %q", images, m.ManagerImage)
	}
}

// TestCiliumDropsDeadAPIConnections gives the Cilium agent an HTTP/2 health check, so that a connection held to a
// lost node's API server is dropped within the announcement lease.
func TestCiliumDropsDeadAPIConnections(t *testing.T) {
	want := map[string]string{"HTTP2_READ_IDLE_TIMEOUT_SECONDS": "5", "HTTP2_PING_TIMEOUT_SECONDS": "3"}
	for _, doc := range docs(t, "cilium.yaml") {
		if doc["kind"] != "DaemonSet" || doc["metadata"].(map[string]any)["name"] != "cilium" {
			continue
		}
		data, err := yaml.Marshal(doc)
		if err != nil {
			t.Fatal(err)
		}
		daemonSet := &appsv1.DaemonSet{}
		if err := yaml.Unmarshal(data, daemonSet); err != nil {
			t.Fatal(err)
		}
		for _, c := range daemonSet.Spec.Template.Spec.Containers {
			if c.Name != "cilium-agent" {
				continue
			}
			got := map[string]string{}
			for _, e := range c.Env {
				got[e.Name] = e.Value
			}
			for name, value := range want {
				if got[name] != value {
					t.Errorf("cilium-agent env %s = %q, want %q", name, got[name], value)
				}
			}
			return
		}
	}
	t.Error("cilium.yaml has no cilium-agent container")
}

// TestCiliumAnnouncementLease: a surviving agent takes a lost node's announcement within the 10 s lease once its API
// connection is back, renewing within the lease and retrying every second.
func TestCiliumAnnouncementLease(t *testing.T) {
	want := map[string]string{
		"l2-announcements-lease-duration": "10s", "l2-announcements-renew-deadline": "5s", "l2-announcements-retry-period": "1s",
	}
	for _, doc := range docs(t, "cilium.yaml") {
		if doc["kind"] != "ConfigMap" || doc["metadata"].(map[string]any)["name"] != "cilium-config" {
			continue
		}
		data := doc["data"].(map[string]any)
		for key, value := range want {
			if data[key] != value {
				t.Errorf("cilium-config %s = %v, want %s", key, data[key], value)
			}
		}
		return
	}
	t.Error("cilium.yaml has no cilium-config")
}

// TestManagerIsDaemonSetOnVotingNodes runs one manager on every voting node, replaced one node at a time, with the
// permissions leader election and node actions need.
func TestManagerIsDaemonSetOnVotingNodes(t *testing.T) {
	var daemonSet *appsv1.DaemonSet
	var rules []rbacv1.PolicyRule
	var leaseRules []rbacv1.PolicyRule
	for _, doc := range docs(t, "manager.yaml") {
		data, err := yaml.Marshal(doc)
		if err != nil {
			t.Fatal(err)
		}
		switch doc["kind"] {
		case "Deployment":
			t.Errorf("manager.yaml has a Deployment %v", doc["metadata"])
		case "DaemonSet":
			daemonSet = &appsv1.DaemonSet{}
			if err := yaml.Unmarshal(data, daemonSet); err != nil {
				t.Fatal(err)
			}
		case "ClusterRole", "Role":
			role := &rbacv1.Role{}
			if err := yaml.Unmarshal(data, role); err != nil {
				t.Fatal(err)
			}
			switch {
			case role.Name == "appliance-manager" && doc["kind"] == "ClusterRole":
				rules = role.Rules
			case role.Name == "appliance-manager" && role.Namespace == kube.SystemNamespace:
				leaseRules = role.Rules
			}
		}
	}
	if daemonSet == nil || daemonSet.Namespace != kube.SystemNamespace || daemonSet.Name != "appliance-manager" {
		t.Fatalf("manager.yaml has no DaemonSet %s/appliance-manager", kube.SystemNamespace)
	}
	pod := daemonSet.Spec.Template.Spec
	if len(pod.NodeSelector) != 1 || pod.NodeSelector["node-role.kubernetes.io/control-plane"] != "" {
		t.Errorf("node selector %v, want the control-plane nodes", pod.NodeSelector)
	}
	if u := daemonSet.Spec.UpdateStrategy; u.Type != appsv1.RollingUpdateDaemonSetStrategyType || u.RollingUpdate == nil ||
		u.RollingUpdate.MaxUnavailable == nil || u.RollingUpdate.MaxUnavailable.IntValue() != 1 {
		t.Errorf("update strategy %+v, want a rolling update of one node at a time", u)
	}
	if !pod.HostNetwork || len(pod.Tolerations) != 2 {
		t.Errorf("host network %v, tolerations %v", pod.HostNetwork, pod.Tolerations)
	}
	if ports := pod.Containers[0].Ports; !slices.ContainsFunc(ports, func(p corev1.ContainerPort) bool {
		return p.Name == "peer" && p.ContainerPort == 8445
	}) {
		t.Errorf("ports %v, want the peer port 8445", ports)
	}
	if !slices.ContainsFunc(pod.Volumes, func(v corev1.Volume) bool {
		return v.HostPath != nil && v.HostPath.Path == "/var/mnt/data/appliance"
	}) {
		t.Error("the manager keeps no data on the node")
	}
	grants := func(rules []rbacv1.PolicyRule, group, resource, verb string) bool {
		return slices.ContainsFunc(rules, func(r rbacv1.PolicyRule) bool {
			return len(r.ResourceNames) == 0 && slices.Contains(r.APIGroups, group) && slices.Contains(r.Resources, resource) &&
				slices.Contains(r.Verbs, verb)
		})
	}
	for _, verb := range []string{"get", "list", "watch", "create", "update", "patch", "delete"} {
		if !grants(leaseRules, "coordination.k8s.io", "leases", verb) {
			t.Errorf("the manager cannot %s leases in %s", verb, kube.SystemNamespace)
		}
	}
	if grants(rules, "coordination.k8s.io", "leases", "update") {
		t.Error("the manager may update leases outside its namespace")
	}
	if !grants(rules, "", "pods/eviction", "create") || !grants(rules, "", "nodes", "patch") {
		t.Error("the manager cannot evict pods or cordon nodes")
	}
}

func TestChartsMatchRelease(t *testing.T) {
	m, err := release.Load("../release.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if len(m.Charts) == 0 {
		t.Fatal("release.yaml pins no chart")
	}
	for _, c := range m.Charts {
		data, err := fs.ReadFile(FS, c.File)
		if err != nil {
			t.Fatalf("chart %s: %v", c.Name, err)
		}
		sum := sha256.Sum256(data)
		if got := hex.EncodeToString(sum[:]); got != c.SHA256 {
			t.Errorf("chart %s (%s): sha256 is %s, release.yaml pins %s", c.Name, c.File, got, c.SHA256)
		}
	}
}

// docs decodes every document of the add-on file.
func docs(t *testing.T, file string) []map[string]any {
	t.Helper()
	data, err := fs.ReadFile(FS, file)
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

// TestTraefikRedirectsHTTPWithTheLowestPriority keeps port 80 open to more specific routes, such as the ACME HTTP-01
// solver's, and redirects everything else to https.
func TestTraefikRedirectsHTTPWithTheLowestPriority(t *testing.T) {
	type route struct {
		Match       string `json:"match"`
		Priority    int    `json:"priority"`
		Middlewares []struct {
			Name string `json:"name"`
		} `json:"middlewares"`
		Services []struct {
			Name string `json:"name"`
			Kind string `json:"kind"`
		} `json:"services"`
	}
	var object struct {
		Kind     string `json:"kind"`
		Metadata struct {
			Name      string `json:"name"`
			Namespace string `json:"namespace"`
		} `json:"metadata"`
		Spec struct {
			EntryPoints    []string `json:"entryPoints"`
			Routes         []route  `json:"routes"`
			RedirectScheme *struct {
				Scheme    string `json:"scheme"`
				Port      string `json:"port"`
				Permanent bool   `json:"permanent"`
			} `json:"redirectScheme"`
			Template struct {
				Spec struct {
					Containers []struct {
						Args []string `json:"args"`
					} `json:"containers"`
				} `json:"spec"`
			} `json:"template"`
		} `json:"spec"`
	}
	redirects := map[string]bool{}
	var routes []route
	for _, doc := range docs(t, "traefik.yaml") {
		data, err := yaml.Marshal(doc)
		if err != nil {
			t.Fatal(err)
		}
		object.Spec.RedirectScheme, object.Spec.Routes, object.Spec.Template.Spec.Containers = nil, nil, nil
		if err := yaml.Unmarshal(data, &object); err != nil {
			t.Fatal(err)
		}
		for _, c := range object.Spec.Template.Spec.Containers {
			for _, arg := range c.Args {
				if strings.Contains(arg, "redirections") {
					t.Errorf("Traefik argument %s redirects the whole entry point", arg)
				}
			}
		}
		if object.Metadata.Namespace != "traefik" {
			continue
		}
		if r := object.Spec.RedirectScheme; object.Kind == "Middleware" && r != nil && r.Scheme == "https" && r.Port == "443" && r.Permanent {
			redirects[object.Metadata.Name] = true
		}
		if object.Kind == "IngressRoute" && slices.Equal(object.Spec.EntryPoints, []string{"web"}) {
			routes = append(routes, object.Spec.Routes...)
		}
	}
	found := slices.ContainsFunc(routes, func(r route) bool {
		return r.Match == "PathPrefix(`/`)" && r.Priority == 1 && len(r.Middlewares) == 1 && redirects[r.Middlewares[0].Name] &&
			len(r.Services) == 1 && r.Services[0].Name == "noop@internal" && r.Services[0].Kind == "TraefikService"
	})
	if !found {
		t.Errorf("no priority 1 route on the web entry point redirects to https on port 443; routes %+v", routes)
	}
}

const zotImage = "ghcr.io/project-zot/zot-minimal:v2.1.23"

// zotPod returns the zot DaemonSet's pod spec.
func zotPod(t *testing.T) map[string]any {
	t.Helper()
	for _, doc := range docs(t, "zot.yaml") {
		if doc["kind"] != "DaemonSet" {
			continue
		}
		return doc["spec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)
	}
	t.Fatal("zot.yaml has no DaemonSet")
	return nil
}

// daemonSet returns the DaemonSet name of the add-on file, failing when the file holds a Deployment of that name.
func daemonSet(t *testing.T, file, name string) *appsv1.DaemonSet {
	t.Helper()
	var found *appsv1.DaemonSet
	for _, doc := range docs(t, file) {
		if doc["metadata"].(map[string]any)["name"] != name {
			continue
		}
		switch doc["kind"] {
		case "Deployment":
			t.Errorf("%s has a Deployment %s", file, name)
		case "DaemonSet":
			data, err := yaml.Marshal(doc)
			if err != nil {
				t.Fatal(err)
			}
			found = &appsv1.DaemonSet{}
			if err := yaml.Unmarshal(data, found); err != nil {
				t.Fatal(err)
			}
		}
	}
	if found == nil {
		t.Fatalf("%s has no DaemonSet %s", file, name)
	}
	return found
}

// TestZotAndTraefikAreDaemonSets runs zot and Traefik on every voting node, replaced one node at a time, and waits
// for their rollout.
func TestZotAndTraefikAreDaemonSets(t *testing.T) {
	waits := map[string]kube.WaitFor{}
	for _, step := range loadSteps(t) {
		for _, w := range step.Wait {
			waits[w.Namespace+"/"+w.Name] = w
		}
	}
	for _, c := range []struct{ file, namespace, name string }{
		{"zot.yaml", kube.SystemNamespace, "zot"},
		{"traefik.yaml", "traefik", "traefik"},
	} {
		ds := daemonSet(t, c.file, c.name)
		pod := ds.Spec.Template.Spec
		if len(pod.NodeSelector) != 1 || pod.NodeSelector["node-role.kubernetes.io/control-plane"] != "" {
			t.Errorf("%s: node selector %v, want the voting nodes", c.name, pod.NodeSelector)
		}
		if u := ds.Spec.UpdateStrategy; u.Type != appsv1.RollingUpdateDaemonSetStrategyType || u.RollingUpdate == nil ||
			u.RollingUpdate.MaxUnavailable == nil || u.RollingUpdate.MaxUnavailable.IntValue() != 1 ||
			(u.RollingUpdate.MaxSurge != nil && u.RollingUpdate.MaxSurge.IntValue() != 0) {
			t.Errorf("%s: update strategy %+v, want one node at a time without a second pod", c.name, u)
		}
		if w := waits[c.namespace+"/"+c.name]; w.Kind != "DaemonSet" || w.For != "Rollout" {
			t.Errorf("%s: wait %+v, want its DaemonSet rollout", c.name, w)
		}
	}
	ports := map[int32]int32{}
	for _, p := range daemonSet(t, "traefik.yaml", "traefik").Spec.Template.Spec.Containers[0].Ports {
		ports[p.HostPort] = p.ContainerPort
	}
	if ports[80] == 0 || ports[443] == 0 {
		t.Errorf("Traefik host ports %v, want 80 and 443 on every voting node", ports)
	}
}

// TestZotOnlyOnVotingNodes serves the registry from the voting nodes only, on the node address for the other nodes as
// well as on the loopback address for the node itself.
func TestZotOnlyOnVotingNodes(t *testing.T) {
	pod := zotPod(t)
	if fmt.Sprint(pod["nodeSelector"]) != "map[node-role.kubernetes.io/control-plane:]" {
		t.Errorf("zot node selector %v, want the voting nodes", pod["nodeSelector"])
	}
	if _, ok := pod["tolerations"]; ok {
		t.Errorf("zot tolerates %v; a worker would run it too", pod["tolerations"])
	}
	if address := zotConfig(t).HTTP.Address; address != "0.0.0.0" {
		t.Errorf("zot listens on %q, want every address of the node, its loopback and node address", address)
	}
	cert := zotCertificate(t)
	if ips, _ := cert["ipAddresses"].([]any); fmt.Sprint(ips) != "[127.0.0.1]" {
		t.Errorf("zot-tls IP addresses %v, want the loopback address, to which the manager adds the voting nodes'", ips)
	}
}

func TestZotAddonPinned(t *testing.T) {
	m, err := release.Load("../release.yaml")
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, img := range m.Images {
		if img.Ref == zotImage {
			found = true
			if img.Bundle != release.BundleSystem || !strings.HasPrefix(img.Digest, "sha256:") || len(img.Digest) != len("sha256:")+64 {
				t.Errorf("zot image is %+v, want a sha256 digest in the system bundle", img)
			}
		}
	}
	if !found {
		t.Errorf("release.yaml does not list %s", zotImage)
	}
	if !slices.ContainsFunc(m.Addons, func(a release.AddonFile) bool { return a.File == "zot.yaml" }) {
		t.Error("release.yaml does not pin zot.yaml")
	}

	pod := zotPod(t)
	containers := pod["containers"].([]any)
	if len(containers) != 1 || containers[0].(map[string]any)["image"] != zotImage {
		t.Errorf("zot containers = %v, want one with image %s", containers, zotImage)
	}
	container := containers[0].(map[string]any)
	probe, _ := container["readinessProbe"].(map[string]any)["tcpSocket"].(map[string]any)
	if probe["host"] != "127.0.0.1" || probe["port"] != float64(registry.Port) {
		t.Errorf("readiness probe = %v, want a TCP check of 127.0.0.1:%d, where zot listens", probe, registry.Port)
	}
	sc, _ := container["securityContext"].(map[string]any)
	caps, _ := sc["capabilities"].(map[string]any)
	if sc["allowPrivilegeEscalation"] != false || sc["readOnlyRootFilesystem"] != true || fmt.Sprint(caps["drop"]) != "[ALL]" {
		t.Errorf("container securityContext = %v, want no privilege escalation, a read-only root and all capabilities dropped", sc)
	}
	if pod["securityContext"].(map[string]any)["seccompProfile"].(map[string]any)["type"] != "RuntimeDefault" {
		t.Error("zot pod has no RuntimeDefault seccomp profile")
	}
	if pod["hostNetwork"] != true {
		t.Error("zot does not use the host network")
	}
	for _, p := range container["ports"].([]any) {
		if port, ok := p.(map[string]any)["hostPort"]; ok {
			t.Errorf("zot publishes host port %v; on the host network it listens there already", port)
		}
	}
	var hostPaths []string
	for _, v := range pod["volumes"].([]any) {
		if hp, ok := v.(map[string]any)["hostPath"].(map[string]any); ok {
			hostPaths = append(hostPaths, hp["path"].(string))
		}
	}
	if !slices.Equal(hostPaths, []string{"/var/mnt/data/registry"}) {
		t.Errorf("zot host paths = %v, want /var/mnt/data/registry", hostPaths)
	}
}

// retentionPolicy is a retention policy of zot's storage.
type retentionPolicy struct {
	Repositories   []string `json:"repositories"`
	DeleteUntagged *bool    `json:"deleteUntagged"`
	KeepTags       []any    `json:"keepTags"`
}

// checkStorage checks that zot's dedupe is pinned on, and its retention. zot's default retention would delete the untagged manifest of a
// previous bundle under its upstream name once a newer bundle moves its tag; in appliance/<kind>, it collects the
// copies no bundle index lists any more. The first policy that matches a repository applies. No policy deletes a tag.
// The copies of a bundle are untagged until its index is pushed, so the delay before an untagged manifest is deleted
// is longer than a fetch may take.
func checkStorage(t *testing.T, dedupe *bool, delay string, policies []retentionPolicy) {
	t.Helper()
	if dedupe == nil || !*dedupe {
		t.Error("dedupe is not pinned on")
	}
	if d, err := time.ParseDuration(delay); err != nil || d <= update.FetchTimeout {
		t.Errorf("retention delay %q, want longer than a fetch's %v", delay, update.FetchTimeout)
	}
	want := []struct {
		repository     string
		deleteUntagged bool
	}{{"appliance/**", true}, {"**", false}}
	ok := len(policies) == len(want)
	for i := 0; ok && i < len(want); i++ {
		p := policies[i]
		ok = slices.Equal(p.Repositories, []string{want[i].repository}) && p.DeleteUntagged != nil &&
			*p.DeleteUntagged == want[i].deleteUntagged && len(p.KeepTags) == 0
	}
	if !ok {
		t.Errorf("retention policies = %+v, want %+v and every tag kept", policies, want)
	}
}

// zotConfigFile is zot's configuration.
type zotConfigFile struct {
	Storage struct {
		RootDirectory string `json:"rootDirectory"`
		GC            bool   `json:"gc"`
		Dedupe        *bool  `json:"dedupe"`
		Retention     struct {
			Delay    string            `json:"delay"`
			Policies []retentionPolicy `json:"policies"`
		} `json:"retention"`
	} `json:"storage"`
	HTTP struct {
		Address string   `json:"address"`
		Port    string   `json:"port"`
		Compat  []string `json:"compat"`
		TLS     struct {
			Cert string `json:"cert"`
			Key  string `json:"key"`
		} `json:"tls"`
		Auth struct {
			Htpasswd struct {
				Path string `json:"path"`
			} `json:"htpasswd"`
		} `json:"auth"`
		AccessControl struct {
			Repositories map[string]struct {
				AnonymousPolicy []string `json:"anonymousPolicy"`
				Policies        []struct {
					Users   []string `json:"users"`
					Actions []string `json:"actions"`
				} `json:"policies"`
			} `json:"repositories"`
		} `json:"accessControl"`
	} `json:"http"`
	Extensions map[string]any `json:"extensions"`
}

// zotDoc returns the spec of the object of kind named name in zot.yaml, or its data for a ConfigMap.
func zotDoc(t *testing.T, kind, name string) map[string]any {
	t.Helper()
	for _, doc := range docs(t, "zot.yaml") {
		if doc["kind"] != kind || doc["metadata"].(map[string]any)["name"] != name {
			continue
		}
		if kind == "ConfigMap" {
			return doc["data"].(map[string]any)
		}
		return doc["spec"].(map[string]any)
	}
	t.Fatalf("zot.yaml has no %s %s", kind, name)
	return nil
}

// zotConfig returns zot's configuration from the ConfigMap zot-config.
func zotConfig(t *testing.T) zotConfigFile {
	t.Helper()
	var config zotConfigFile
	if err := yaml.Unmarshal([]byte(zotDoc(t, "ConfigMap", "zot-config")["config.json"].(string)), &config); err != nil {
		t.Fatalf("zot-config config.json: %v", err)
	}
	return config
}

// zotCertificate returns the spec of zot's Certificate zot-tls.
func zotCertificate(t *testing.T) map[string]any {
	t.Helper()
	return zotDoc(t, "Certificate", "zot-tls")
}

func TestZotConfigReadAnonymousPushAuth(t *testing.T) {
	config, cert := zotConfig(t), zotCertificate(t)
	if config.HTTP.Port != strconv.Itoa(registry.Port) {
		t.Errorf("port = %q, want %d", config.HTTP.Port, registry.Port)
	}
	// Many release images, the installer and the Kubernetes ones among them, are Docker schema 2 manifests.
	if !slices.Contains(config.HTTP.Compat, "docker2s2") {
		t.Errorf("compat = %q, want docker2s2 so that Docker manifests are accepted", config.HTTP.Compat)
	}
	if !config.Storage.GC {
		t.Error("garbage collection is off")
	}
	checkStorage(t, config.Storage.Dedupe, config.Storage.Retention.Delay, config.Storage.Retention.Policies)
	if _, scrub := config.Extensions["scrub"]; scrub {
		t.Error("scrub is configured")
	}
	if config.HTTP.TLS.Cert == "" || config.HTTP.TLS.Key == "" || config.HTTP.Auth.Htpasswd.Path == "" {
		t.Errorf("TLS %+v and htpasswd %q are not both configured", config.HTTP.TLS, config.HTTP.Auth.Htpasswd.Path)
	}
	repo, ok := config.HTTP.AccessControl.Repositories["**"]
	if !ok || !slices.Equal(repo.AnonymousPolicy, []string{"read"}) {
		t.Fatalf("access control = %+v, want anonymous read on **", config.HTTP.AccessControl.Repositories)
	}
	if len(repo.Policies) != 1 || !slices.Equal(repo.Policies[0].Users, []string{registry.PushUser}) ||
		!slices.Contains(repo.Policies[0].Actions, "create") || !slices.Contains(repo.Policies[0].Actions, "update") {
		t.Errorf("policies = %+v, want %s to push", repo.Policies, registry.PushUser)
	}
	issuer, _ := cert["issuerRef"].(map[string]any)
	if issuer["name"] != "appliance-ca" || issuer["kind"] != "ClusterIssuer" || cert["secretName"] != "zot-tls" {
		t.Errorf("zot-tls Certificate spec = %v, want one from ClusterIssuer appliance-ca into Secret zot-tls", cert)
	}
}

// TestDevicePluginOffersTheYubiHSM runs the generic device plugin on every node, unprivileged, so that a node with a
// YubiHSM 2 advertises it as devic.es/yubihsm.
func TestDevicePluginOffersTheYubiHSM(t *testing.T) {
	ds := daemonSet(t, "generic-device-plugin.yaml", "generic-device-plugin")
	if ds.Namespace != "kube-system" {
		t.Errorf("namespace %s, want kube-system, which Pod Security exempts on Talos", ds.Namespace)
	}
	pod := ds.Spec.Template.Spec
	if len(pod.Containers) != 1 {
		t.Fatalf("containers %v, want the plugin alone", pod.Containers)
	}
	c := pod.Containers[0]
	if !strings.HasPrefix(c.Image, "ghcr.io/squat/generic-device-plugin:") || !strings.Contains(c.Image, "@sha256:") {
		t.Errorf("image %s, want generic-device-plugin pinned by digest", c.Image)
	}
	args := strings.Join(c.Args, "\n")
	for _, want := range []string{"name: yubihsm", `vendor: "1050"`, `product: "0030"`} {
		if !strings.Contains(args, want) {
			t.Errorf("args %q lack %s", args, want)
		}
	}
	sc := c.SecurityContext
	if sc == nil || sc.Privileged != nil && *sc.Privileged || sc.AllowPrivilegeEscalation == nil || *sc.AllowPrivilegeEscalation ||
		sc.Capabilities == nil || len(sc.Capabilities.Add) != 0 || !slices.Contains(sc.Capabilities.Drop, "ALL") {
		t.Errorf("security context %+v, want unprivileged with every capability dropped", sc)
	}
	if len(pod.Volumes) != 1 || pod.Volumes[0].HostPath == nil || pod.Volumes[0].HostPath.Path != "/var/lib/kubelet/device-plugins" {
		t.Errorf("volumes %+v, want the kubelet's device-plugin directory only", pod.Volumes)
	}
	for _, step := range loadSteps(t) {
		if slices.Contains(step.Files, "generic-device-plugin.yaml") &&
			!slices.Contains(step.Wait, kube.WaitFor{Kind: "DaemonSet", Namespace: "kube-system", Name: "generic-device-plugin", For: "Rollout"}) {
			t.Errorf("step %s waits for %+v, want the plugin's rollout", step.Name, step.Wait)
		}
	}
}
