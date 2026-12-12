package hsm_test

import (
	"reflect"
	"testing"

	otilm "github.com/OmniTrustILM/operator/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	v1alpha1 "github.com/OmniTrustILM/appliance-ng/api/v1alpha1"
	"github.com/OmniTrustILM/appliance-ng/internal/hsm"
	"github.com/OmniTrustILM/appliance-ng/internal/platform"
	"github.com/OmniTrustILM/appliance-ng/internal/release"
)

var images = release.HsmImages{
	Provider: "registry.example/ilm-private/pkcs11-cryptography-provider:develop-1",
	Sidecars: map[string]string{
		v1alpha1.HsmVendorYubiHSM: "registry.example/ilm-private/pkcs11-sidecar-yubihsm:develop-1",
		v1alpha1.HsmVendorSoftHSM: "registry.example/ilm-private/pkcs11-sidecar-softhsm:develop-1",
	},
}

func render(t *testing.T, p v1alpha1.HsmProfile) otilm.Connector {
	t.Helper()
	c, err := hsm.Render(p, images, "")
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func onlySidecar(t *testing.T, c otilm.Connector) corev1.Container {
	t.Helper()
	if len(c.Spec.Sidecars) != 1 {
		t.Fatalf("sidecars %v, want exactly one broker", c.Spec.Sidecars)
	}
	return c.Spec.Sidecars[0]
}

func envOf(c corev1.Container) map[string]corev1.EnvVar {
	env := map[string]corev1.EnvVar{}
	for _, e := range c.Env {
		env[e.Name] = e
	}
	return env
}

func TestConnectorOfAProfile(t *testing.T) {
	c := render(t, usb("yubi-1", "n1.example.com"))

	if c.Kind != "Connector" || c.APIVersion != otilm.GroupVersion.String() {
		t.Errorf("type %s %s, want an otilm Connector", c.APIVersion, c.Kind)
	}
	if c.Name != "hsm-yubi-1" || c.Namespace != hsm.Namespace || hsm.Namespace != "ilm-hsm" {
		t.Errorf("connector %s/%s, want ilm-hsm/hsm-yubi-1", c.Namespace, c.Name)
	}
	if c.Spec.Image.Repository != "registry.example/ilm-private/pkcs11-cryptography-provider" || c.Spec.Image.Tag != "develop-1" {
		t.Errorf("image %+v, want the provider image of the release", c.Spec.Image)
	}
	wantEnv := []otilm.EnvVar{
		{Name: "PORT", Value: "8080"},
		{Name: "PKCS11_PROFILES", Value: `[{"name":"yubi-1","endpoint":"127.0.0.1:8059"}]`},
	}
	if !reflect.DeepEqual(c.Spec.Env, wantEnv) {
		t.Errorf("env %v, want %v", c.Spec.Env, wantEnv)
	}
	if c.Spec.Service.Port != 8080 {
		t.Errorf("service port %d, want 8080", c.Spec.Service.Port)
	}
	pr := c.Spec.Probes
	if pr == nil || pr.Liveness.Path != "/v2/health/liveness" || pr.Startup.Path != "/v2/health/liveness" ||
		pr.Readiness.Path != "/v2/health/readiness" {
		t.Errorf("probes %+v, want liveness and startup on /v2/health/liveness, readiness on /v2/health/readiness", pr)
	}
	if c.Spec.Replicas == nil || *c.Spec.Replicas != 1 {
		t.Errorf("replicas %v, want 1", c.Spec.Replicas)
	}
	if c.Spec.Strategy == nil || c.Spec.Strategy.Type != "Recreate" {
		t.Errorf("strategy %+v, want Recreate: only one process may claim the device", c.Spec.Strategy)
	}
	if l := c.Spec.Lifecycle; l == nil || l.TerminationGracePeriodSeconds == nil || *l.TerminationGracePeriodSeconds != 420 {
		t.Errorf("lifecycle %+v, want a grace period of 420 s", l)
	}
	if np := c.Spec.NetworkPolicy; np == nil || np.Enabled == nil || *np.Enabled {
		t.Errorf("network policy %+v, want the operator's own policy off", np)
	}
	want := &otilm.RegistrationSpec{PlatformURL: platform.CoreAPIURL, Name: "HSM yubi-1", AuthType: otilm.AuthTypeNone}
	if !reflect.DeepEqual(c.Spec.Registration, want) {
		t.Errorf("registration %+v, want %+v", c.Spec.Registration, want)
	}
}

func TestUSBConnectorPinnedToItsNode(t *testing.T) {
	c := render(t, usb("yubi-1", "n1.example.com"))

	if want := map[string]string{"kubernetes.io/hostname": "n1"}; !reflect.DeepEqual(c.Spec.NodeSelector, want) {
		t.Errorf("node selector %v, want %v", c.Spec.NodeSelector, want)
	}
}

func TestUSBBrokerSidecar(t *testing.T) {
	s := onlySidecar(t, render(t, usb("yubi-1", "n1.example.com")))

	if s.Name != "broker-yubihsm" || s.Image != images.Sidecars[v1alpha1.HsmVendorYubiHSM] {
		t.Errorf("sidecar %s %s, want broker-yubihsm with the yubihsm sidecar image", s.Name, s.Image)
	}
	env := envOf(s)
	if env["PKCS11_PROXY_LISTEN"].Value != "127.0.0.1:8059" || env["PKCS11_PROXY_HEALTH_LISTEN"].Value != "127.0.0.1:8060" {
		t.Errorf("env %v, want the broker on 127.0.0.1:8059 and its health on 127.0.0.1:8060", s.Env)
	}
	if r := s.ReadinessProbe; r == nil || r.Exec == nil || !reflect.DeepEqual(r.Exec.Command, []string{"sidecar-probe", "/readyz"}) ||
		r.PeriodSeconds != 10 || r.TimeoutSeconds != 6 {
		t.Errorf("readiness probe %+v, want sidecar-probe /readyz every 10 s within 6 s", r)
	}
	// The liveness probe asks the broker, never the device: a restart after a re-plug ends in CreateContainerError.
	if l := s.LivenessProbe; l == nil || l.Exec == nil || !reflect.DeepEqual(l.Exec.Command, []string{"sidecar-probe", "/healthz"}) ||
		l.InitialDelaySeconds != 15 || l.PeriodSeconds != 30 {
		t.Errorf("liveness probe %+v, want sidecar-probe /healthz after 15 s every 30 s", l)
	}
	wantResources := corev1.ResourceRequirements{
		Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("50m"), corev1.ResourceMemory: resource.MustParse("64Mi")},
		Limits:   corev1.ResourceList{"devic.es/yubihsm": resource.MustParse("1"), corev1.ResourceMemory: resource.MustParse("256Mi")},
	}
	if !reflect.DeepEqual(s.Resources, wantResources) {
		t.Errorf("resources %+v, want %+v", s.Resources, wantResources)
	}
	sc := s.SecurityContext
	if sc == nil || sc.RunAsGroup == nil || *sc.RunAsGroup != 0 || sc.ReadOnlyRootFilesystem == nil || !*sc.ReadOnlyRootFilesystem {
		t.Errorf("security context %+v, want group 0, which owns the device node, and a read-only root", sc)
	}
}

func TestSidecarsNonRootWithoutCapabilities(t *testing.T) {
	softhsm := network("soft-1", "hsm")
	softhsm.SecretRef = "hsm-soft-1-pin"
	profiles := []v1alpha1.HsmProfile{usb("yubi-1", "n1.example.com"), softhsm, vendorProfile(v1alpha1.HsmVendorUtimaco), vendorProfile(v1alpha1.HsmVendorNShield)}
	for _, p := range profiles {
		for _, s := range render(t, p).Spec.Sidecars {
			sc := s.SecurityContext
			if sc == nil || sc.RunAsNonRoot == nil || !*sc.RunAsNonRoot ||
				sc.AllowPrivilegeEscalation == nil || *sc.AllowPrivilegeEscalation ||
				sc.Capabilities == nil || !reflect.DeepEqual(sc.Capabilities.Drop, []corev1.Capability{"ALL"}) ||
				len(sc.Capabilities.Add) != 0 || sc.RunAsUser != nil ||
				sc.SeccompProfile == nil || sc.SeccompProfile.Type != corev1.SeccompProfileTypeRuntimeDefault {
				t.Errorf("%s: %s security context %+v, want non-root, no privilege escalation, every capability dropped, RuntimeDefault seccomp", p.Name, s.Name, sc)
			}
		}
	}
}

func TestSoftHSMBrokerSidecar(t *testing.T) {
	p := network("soft-1", "hsm")
	p.SecretRef = "hsm-soft-1-pin"
	c := render(t, p)
	s := onlySidecar(t, c)

	if s.Name != "broker-softhsm" || s.Image != images.Sidecars[v1alpha1.HsmVendorSoftHSM] {
		t.Errorf("sidecar %s %s, want broker-softhsm with the softhsm sidecar image", s.Name, s.Image)
	}
	env := envOf(s)
	if env["PKCS11_PROXY_LISTEN"].Value != "127.0.0.1:8051" || env["PKCS11_PROXY_HEALTH_LISTEN"].Value != "127.0.0.1:8052" {
		t.Errorf("env %v, want the broker on 127.0.0.1:8051 and its health on 127.0.0.1:8052", s.Env)
	}
	pin := env["SOFTHSM_USER_PIN"]
	if pin.Value != "" || pin.ValueFrom == nil || pin.ValueFrom.SecretKeyRef == nil ||
		pin.ValueFrom.SecretKeyRef.Name != "hsm-soft-1-pin" || pin.ValueFrom.SecretKeyRef.Key != hsm.PINKey || hsm.PINKey != "pin" {
		t.Errorf("SOFTHSM_USER_PIN %+v, want it from key pin of the profile's Secret", pin)
	}
	if got := c.Spec.Env[1].Value; got != `[{"name":"soft-1","endpoint":"127.0.0.1:8051"}]` {
		t.Errorf("PKCS11_PROFILES %s, want the profile at the softhsm broker", got)
	}
	if want := map[string]string{v1alpha1.TagLabel("hsm"): "true"}; !reflect.DeepEqual(c.Spec.NodeSelector, want) {
		t.Errorf("node selector %v, want %v", c.Spec.NodeSelector, want)
	}
	if len(s.VolumeMounts) != 1 || s.VolumeMounts[0].MountPath != "/var/lib/pkcs11-vendor/tokens" {
		t.Fatalf("mounts %v, want the token directory writable", s.VolumeMounts)
	}
	if len(c.Spec.Volumes) != 1 || c.Spec.Volumes[0].Name != s.VolumeMounts[0].Name || c.Spec.Volumes[0].EmptyDir == nil {
		t.Errorf("volumes %+v, want an emptyDir for the token", c.Spec.Volumes)
	}
	if sc := s.SecurityContext; sc == nil || sc.ReadOnlyRootFilesystem == nil || !*sc.ReadOnlyRootFilesystem {
		t.Errorf("security context %+v, want a read-only root", sc)
	}
}

func TestNetworkProfileWithoutTag(t *testing.T) {
	p := network("soft-1", "")
	p.SecretRef = "hsm-soft-1-pin"
	if c := render(t, p); c.Spec.NodeSelector != nil {
		t.Errorf("node selector %v, want none for a profile without a tag", c.Spec.NodeSelector)
	}
}

func TestSoftHSMProfileNeedsAPINSecret(t *testing.T) {
	if _, err := hsm.Render(network("soft-1", ""), images, ""); err == nil {
		t.Error("rendered a softhsm profile without a PIN Secret; the image's default PIN is public")
	}
}

func TestRenderRefusesAProfileWithoutImage(t *testing.T) {
	if _, err := hsm.Render(usb("yubi-1", "n1.example.com"), release.HsmImages{Provider: images.Provider}, ""); err == nil {
		t.Error("rendered a profile whose vendor has no sidecar image")
	}
	if _, err := hsm.Render(usb("yubi-1", "n1.example.com"), release.HsmImages{Sidecars: images.Sidecars}, ""); err == nil {
		t.Error("rendered a profile without a provider image")
	}
	other := v1alpha1.HsmProfile{Name: "x", Kind: v1alpha1.HsmKindNetwork, Vendor: "other"}
	if _, err := hsm.Render(other, release.HsmImages{Provider: images.Provider, Sidecars: map[string]string{"other": "registry.example/x:1"}}, ""); err == nil {
		t.Error("rendered a profile of an unknown vendor")
	}
}

func TestNamespaceIsRestricted(t *testing.T) {
	ns := hsm.RenderNamespace()

	if ns.Name != hsm.Namespace || ns.Labels["pod-security.kubernetes.io/enforce"] != "restricted" {
		t.Errorf("namespace %s labels %v, want %s enforcing Pod Security restricted", ns.Name, ns.Labels, hsm.Namespace)
	}
	if ns.Kind != "Namespace" || ns.APIVersion != "v1" {
		t.Errorf("type %s %s, want a v1 Namespace", ns.APIVersion, ns.Kind)
	}
}

func TestNetworkPolicyAdmitsILMAndTheOperator(t *testing.T) {
	np := hsm.RenderNetworkPolicy()

	if np.Namespace != hsm.Namespace || np.Kind != "NetworkPolicy" || np.APIVersion != "networking.k8s.io/v1" {
		t.Errorf("policy %s %s in %s, want a NetworkPolicy in %s", np.APIVersion, np.Kind, np.Namespace, hsm.Namespace)
	}
	if len(np.Spec.PodSelector.MatchLabels) != 0 || len(np.Spec.PodSelector.MatchExpressions) != 0 {
		t.Errorf("pod selector %+v, want every pod of the namespace", np.Spec.PodSelector)
	}
	if !reflect.DeepEqual(np.Spec.PolicyTypes, []networkingv1.PolicyType{networkingv1.PolicyTypeIngress}) {
		t.Errorf("policy types %v, want Ingress", np.Spec.PolicyTypes)
	}
	if len(np.Spec.Ingress) != 1 {
		t.Fatalf("ingress %+v, want one rule", np.Spec.Ingress)
	}
	rule := np.Spec.Ingress[0]
	if len(rule.Ports) != 1 || rule.Ports[0].Port == nil || rule.Ports[0].Port.IntValue() != 8080 {
		t.Errorf("ports %+v, want 8080 only", rule.Ports)
	}
	var from []string
	for _, peer := range rule.From {
		if peer.PodSelector != nil || peer.IPBlock != nil || peer.NamespaceSelector == nil {
			t.Errorf("peer %+v, want a whole namespace", peer)
			continue
		}
		from = append(from, peer.NamespaceSelector.MatchLabels["kubernetes.io/metadata.name"])
	}
	if want := []string{platform.Namespace, platform.OperatorNamespace}; !reflect.DeepEqual(from, want) {
		t.Errorf("ingress from %v, want %v", from, want)
	}
}

// TestYubiHSMProfileNeedsItsNode refuses a YubiHSM profile without a USB node, as an Appliance applied directly can
// hold: its pod could take a device on any node.
func TestYubiHSMProfileNeedsItsNode(t *testing.T) {
	for name, p := range map[string]v1alpha1.HsmProfile{
		"no node":      usb("yubi-1", ""),
		"network kind": {Name: "yubi-1", Kind: v1alpha1.HsmKindNetwork, Vendor: v1alpha1.HsmVendorYubiHSM},
	} {
		if _, err := hsm.Render(p, images, ""); err == nil {
			t.Errorf("%s: rendered a yubihsm profile that is not placed on a node", name)
		}
	}
}

// TestRenderPinsTheProviderDigest renders the digest of a pinned provider image as the Connector's image digest.
func TestRenderPinsTheProviderDigest(t *testing.T) {
	pinned := release.HsmImages{Provider: images.Provider + "@sha256:1", Sidecars: images.Sidecars}
	c, err := hsm.Render(usb("yubi-1", "n1.example.com"), pinned, "")
	if err != nil {
		t.Fatal(err)
	}
	want := otilm.ImageSpec{Repository: "registry.example/ilm-private/pkcs11-cryptography-provider", Tag: "develop-1", Digest: "sha256:1"}
	if !reflect.DeepEqual(c.Spec.Image, want) {
		t.Errorf("image %+v, want %+v", c.Spec.Image, want)
	}
}

// TestUSBProfileWithSerialTakesItsDevice: a profile with a serial asks for the device of that serial, any other for
// any YubiHSM of its node.
func TestUSBProfileWithSerialTakesItsDevice(t *testing.T) {
	s := onlySidecar(t, render(t, serialUSB("yubi-1", "n1.example.com", "0012345678")))
	want := corev1.ResourceList{"devic.es/yubihsm-0012345678": resource.MustParse("1"), corev1.ResourceMemory: resource.MustParse("256Mi")}
	if !reflect.DeepEqual(s.Resources.Limits, want) {
		t.Errorf("limits %v, want %v", s.Resources.Limits, want)
	}
}
