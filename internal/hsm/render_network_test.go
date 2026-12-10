package hsm_test

import (
	"reflect"
	"slices"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	v1alpha1 "github.com/OmniTrustILM/appliance-ng/api/v1alpha1"
	"github.com/OmniTrustILM/appliance-ng/internal/hsm"
)

func mountAt(s corev1.Container, path string) (corev1.VolumeMount, bool) {
	i := slices.IndexFunc(s.VolumeMounts, func(m corev1.VolumeMount) bool { return m.MountPath == path })
	if i < 0 {
		return corev1.VolumeMount{}, false
	}
	return s.VolumeMounts[i], true
}

func TestVendorFilesMountedReadOnly(t *testing.T) {
	for _, vendor := range []string{v1alpha1.HsmVendorUtimaco, v1alpha1.HsmVendorNShield} {
		c := render(t, vendorProfile(vendor))
		s := onlySidecar(t, c)

		if len(c.Spec.SecretRefs) != 1 {
			t.Fatalf("%s: secret refs %+v, want the files Secret only", vendor, c.Spec.SecretRefs)
		}
		ref := c.Spec.SecretRefs[0]
		if ref.Name != "hsm-a-files" || ref.Type != "volume" || ref.MountPath == nil || *ref.MountPath != "/etc/pkcs11-vendor" || len(ref.Keys) != 0 {
			t.Errorf("%s: secret ref %+v, want every key of hsm-a-files as a volume at /etc/pkcs11-vendor", vendor, ref)
		}
		m, ok := mountAt(s, "/etc/pkcs11-vendor")
		if !ok || !m.ReadOnly || m.Name != "secret-hsm-a-files" {
			t.Errorf("%s: mounts %+v, want the operator's volume of hsm-a-files read-only at /etc/pkcs11-vendor", vendor, s.VolumeMounts)
		}
	}
}

// TestVendorProfileNeedsItsFields: an Appliance applied directly or restored is not validated by the API, so the
// renderer refuses a profile without what its broker cannot run safely without.
func TestVendorProfileNeedsItsFields(t *testing.T) {
	for _, tc := range []struct {
		name   string
		vendor string
		edit   func(*v1alpha1.HsmProfile)
	}{
		{"utimaco without files", v1alpha1.HsmVendorUtimaco, func(p *v1alpha1.HsmProfile) { p.FilesRef = "" }},
		{"utimaco without image", v1alpha1.HsmVendorUtimaco, func(p *v1alpha1.HsmProfile) { p.Image = "" }},
		{"nshield without files", v1alpha1.HsmVendorNShield, func(p *v1alpha1.HsmProfile) { p.FilesRef = "" }},
		{"nshield without image", v1alpha1.HsmVendorNShield, func(p *v1alpha1.HsmProfile) { p.Image = "" }},
		{"nshield without host", v1alpha1.HsmVendorNShield, func(p *v1alpha1.HsmProfile) { delete(p.Settings, "host") }},
		{"nshield without esn", v1alpha1.HsmVendorNShield, func(p *v1alpha1.HsmProfile) { delete(p.Settings, "esn") }},
		{"nshield without kneti hash", v1alpha1.HsmVendorNShield, func(p *v1alpha1.HsmProfile) { delete(p.Settings, "knetiHash") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := vendorProfile(tc.vendor)
			tc.edit(&p)
			if _, err := hsm.Render(p, images, ""); err == nil {
				t.Error("rendered the profile")
			}
		})
	}
}

func TestVendorBrokerRunsTheProfileImage(t *testing.T) {
	for _, vendor := range []string{v1alpha1.HsmVendorUtimaco, v1alpha1.HsmVendorNShield} {
		p := vendorProfile(vendor)
		c, err := hsm.Render(p, images, "uid/7")
		if err != nil {
			t.Fatal(err)
		}
		s := onlySidecar(t, c)
		if s.Name != "broker-"+vendor || s.Image != p.Image {
			t.Errorf("sidecar %s %s, want broker-%s on the profile's image", s.Name, s.Image, vendor)
		}
		env := envOf(s)
		if env["PKCS11_PROXY_LISTEN"].Value != "127.0.0.1:8051" || env["PKCS11_PROXY_HEALTH_LISTEN"].Value != "127.0.0.1:8052" {
			t.Errorf("%s: env %v, want the broker on 127.0.0.1:8051 and its health on 127.0.0.1:8052", vendor, s.Env)
		}
		if env["PKCS11_VENDOR_FILES_VERSION"].Value != "uid/7" {
			t.Errorf("%s: env %v, want the version of the files Secret, so that new files restart the broker", vendor, s.Env)
		}
		if got := c.Spec.Env[1].Value; got != `[{"name":"a","endpoint":"127.0.0.1:8051"}]` {
			t.Errorf("%s: PKCS11_PROFILES %s, want the profile at its broker", vendor, got)
		}
		if *c.Spec.Replicas != 1 || c.Spec.Strategy.Type != "Recreate" {
			t.Errorf("%s: replicas %d strategy %s, want one replica, recreated", vendor, *c.Spec.Replicas, c.Spec.Strategy.Type)
		}
	}
}

func TestNShieldSettingsBecomeBrokerEnv(t *testing.T) {
	s := onlySidecar(t, render(t, vendorProfile(v1alpha1.HsmVendorNShield)))
	env := envOf(s)
	want := map[string]string{"NSHIELD_HOST": "nshield.example.internal", "NSHIELD_PORT": "9004",
		"NSHIELD_ESN": "1234-ABCD-5678", "NSHIELD_KNETI_HASH": "0123456789abcdef0123456789abcdef01234567"}
	for name, value := range want {
		if env[name].Value != value {
			t.Errorf("%s = %q, want %q", name, env[name].Value, value)
		}
	}
}

func TestPlacementByTag(t *testing.T) {
	for _, vendor := range []string{v1alpha1.HsmVendorUtimaco, v1alpha1.HsmVendorNShield} {
		p := vendorProfile(vendor)
		p.NodeTag = "hsm"
		want := map[string]string{v1alpha1.TagLabel("hsm"): "true", corev1.LabelArchStable: "amd64"}
		if got := render(t, p).Spec.NodeSelector; !reflect.DeepEqual(got, want) {
			t.Errorf("%s with a tag: node selector %v, want %v", vendor, got, want)
		}
		p.NodeTag = ""
		want = map[string]string{corev1.LabelArchStable: "amd64"}
		if got := render(t, p).Spec.NodeSelector; !reflect.DeepEqual(got, want) {
			t.Errorf("%s without a tag: node selector %v, want only the vendor's architecture %v", vendor, got, want)
		}
	}
}

func TestUtimacoBrokerShape(t *testing.T) {
	c := render(t, vendorProfile(v1alpha1.HsmVendorUtimaco))
	s := onlySidecar(t, c)
	if s.ReadinessProbe == nil || s.LivenessProbe == nil {
		t.Errorf("probes %+v %+v, want the broker's readiness and liveness", s.ReadinessProbe, s.LivenessProbe)
	}
	if sc := s.SecurityContext; sc == nil || sc.ReadOnlyRootFilesystem == nil || !*sc.ReadOnlyRootFilesystem {
		t.Errorf("security context %+v, want a read-only root", sc)
	}
	if len(c.Spec.Volumes) != 0 || c.Spec.SecurityContext != nil {
		t.Errorf("volumes %+v security context %+v, want none for utimaco", c.Spec.Volumes, c.Spec.SecurityContext)
	}
	if got := s.Resources.Limits[corev1.ResourceMemory]; got.Cmp(resource.MustParse("512Mi")) != 0 {
		t.Errorf("memory limit %s, want 512Mi", got.String())
	}
}

func TestNShieldKeepsItsKeyDataOnAPersistentVolume(t *testing.T) {
	c := render(t, vendorProfile(v1alpha1.HsmVendorNShield))
	s := onlySidecar(t, c)

	if s.ReadinessProbe != nil || s.LivenessProbe != nil || s.StartupProbe != nil {
		t.Errorf("probes %+v %+v %+v, want none: the broker listens only once the HSM answers", s.ReadinessProbe, s.LivenessProbe, s.StartupProbe)
	}
	if sc := s.SecurityContext; sc == nil || sc.ReadOnlyRootFilesystem == nil || *sc.ReadOnlyRootFilesystem {
		t.Errorf("security context %+v, want a writable root for the nShield client", sc)
	}
	if len(c.Spec.Volumes) != 1 {
		t.Fatalf("volumes %+v, want the key data volume", c.Spec.Volumes)
	}
	v := c.Spec.Volumes[0]
	if v.PersistentVolumeClaim == nil || v.PersistentVolumeClaim.ClaimName != "hsm-a-kmdata" || v.EmptyDir != nil {
		t.Errorf("volume %+v, want the claim hsm-a-kmdata", v)
	}
	m, ok := mountAt(s, "/var/lib/pkcs11-vendor")
	if !ok || m.ReadOnly || m.Name != v.Name {
		t.Errorf("mounts %+v, want %s writable at /var/lib/pkcs11-vendor", s.VolumeMounts, v.Name)
	}
	if sc := c.Spec.SecurityContext; sc == nil || sc.FSGroup == nil || *sc.FSGroup == 0 {
		t.Errorf("pod security context %+v, want an fsGroup so that the volume is writable", sc)
	}
}

func TestKeyDataClaimOfAnNShieldProfile(t *testing.T) {
	pvc := hsm.RenderKeyData(vendorProfile(v1alpha1.HsmVendorNShield))
	if pvc == nil {
		t.Fatal("no claim for an nShield profile")
	}
	if pvc.Name != "hsm-a-kmdata" || pvc.Namespace != hsm.Namespace || pvc.Kind != "PersistentVolumeClaim" || pvc.APIVersion != "v1" {
		t.Errorf("claim %s %s %s/%s, want a v1 PersistentVolumeClaim ilm-hsm/hsm-a-kmdata", pvc.APIVersion, pvc.Kind, pvc.Namespace, pvc.Name)
	}
	if sc := pvc.Spec.StorageClassName; sc == nil || *sc != "local-path" {
		t.Errorf("storage class %v, want local-path", sc)
	}
	if !reflect.DeepEqual(pvc.Spec.AccessModes, []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce}) {
		t.Errorf("access modes %v, want ReadWriteOnce", pvc.Spec.AccessModes)
	}
	if size := pvc.Spec.Resources.Requests[corev1.ResourceStorage]; size.IsZero() {
		t.Error("the claim requests no storage")
	}
	for _, vendor := range []string{v1alpha1.HsmVendorUtimaco, v1alpha1.HsmVendorSoftHSM} {
		if pvc := hsm.RenderKeyData(vendorProfile(vendor)); pvc != nil {
			t.Errorf("%s: claim %s, want none", vendor, pvc.Name)
		}
	}
}
