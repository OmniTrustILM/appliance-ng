package hsm_test

import (
	"os"
	"testing"

	otilm "github.com/OmniTrustILM/operator/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	v1alpha1 "github.com/OmniTrustILM/appliance-ng/api/v1alpha1"
	"github.com/OmniTrustILM/appliance-ng/internal/hsm"
)

// operatorPod is the pod operator v1.1 makes of c: its main container and the pod carry the operator's hardening.
// The sidecars are left as rendered, without that hardening, so they must pass on their own.
func operatorPod(c otilm.Connector) *corev1.Pod {
	yes, no := true, false
	runtimeDefault := &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault}
	main := corev1.Container{
		Name:  "connector",
		Image: c.Spec.Image.Repository + ":" + c.Spec.Image.Tag,
		Ports: []corev1.ContainerPort{{Name: "http", ContainerPort: c.Spec.Service.Port}},
		ReadinessProbe: &corev1.Probe{ProbeHandler: corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{
			Path: c.Spec.Probes.Readiness.Path, Port: intstr.FromInt32(c.Spec.Service.Port)}}},
		SecurityContext: &corev1.SecurityContext{
			RunAsNonRoot: &yes, AllowPrivilegeEscalation: &no, ReadOnlyRootFilesystem: &yes,
			Capabilities: &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}}, SeccompProfile: runtimeDefault,
		},
	}
	for _, e := range c.Spec.Env {
		main.Env = append(main.Env, corev1.EnvVar{Name: e.Name, Value: e.Value})
	}
	var volumes []corev1.Volume
	for _, v := range c.Spec.Volumes {
		source := corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}
		if v.PersistentVolumeClaim != nil {
			source = corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: v.PersistentVolumeClaim.ClaimName}}
		}
		volumes = append(volumes, corev1.Volume{Name: v.Name, VolumeSource: source})
		main.VolumeMounts = append(main.VolumeMounts, corev1.VolumeMount{Name: v.Name, MountPath: v.MountPath})
	}
	for _, r := range c.Spec.SecretRefs {
		volumes = append(volumes, corev1.Volume{Name: "secret-" + r.Name, VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: r.Name}}})
		main.VolumeMounts = append(main.VolumeMounts, corev1.VolumeMount{Name: "secret-" + r.Name, MountPath: *r.MountPath, ReadOnly: true})
	}
	podSecurity := &corev1.PodSecurityContext{RunAsNonRoot: &yes, SeccompProfile: runtimeDefault}
	if c.Spec.SecurityContext != nil {
		podSecurity.FSGroup = c.Spec.SecurityContext.FSGroup
	}
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: c.Name, Namespace: c.Namespace},
		Spec: corev1.PodSpec{
			SecurityContext:               podSecurity,
			Containers:                    append([]corev1.Container{main}, c.Spec.Sidecars...),
			Volumes:                       volumes,
			NodeSelector:                  c.Spec.NodeSelector,
			TerminationGracePeriodSeconds: c.Spec.Lifecycle.TerminationGracePeriodSeconds,
		},
	}
}

func TestRenderedPodAdmittedByRestricted(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Fatal("KUBEBUILDER_ASSETS is not set; run the tests with make test")
	}
	env := &envtest.Environment{}
	cfg, err := env.Start()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = env.Stop() })
	c, err := client.New(cfg, client.Options{Scheme: clientgoscheme.Scheme})
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	if err := c.Create(ctx, hsm.RenderNamespace()); err != nil {
		t.Fatal(err)
	}

	// The namespace refuses what restricted forbids, so admission below means something.
	root := operatorPod(render(t, usb("root", "n1.example.com")))
	root.Spec.SecurityContext = nil
	root.Spec.Containers = root.Spec.Containers[:1]
	root.Spec.Containers[0].SecurityContext.RunAsNonRoot = nil
	if err := c.Create(ctx, root); !apierrors.IsForbidden(err) {
		t.Fatalf("a pod that may run as root: %v, want forbidden by Pod Security", err)
	}

	softhsm := network("soft-1", "hsm")
	softhsm.SecretRef = "hsm-soft-1-pin"
	for _, p := range []v1alpha1.HsmProfile{usb("yubi-1", "n1.example.com"), softhsm, vendorProfile(v1alpha1.HsmVendorUtimaco), nshieldProfile()} {
		if err := c.Create(ctx, operatorPod(render(t, p))); err != nil {
			t.Errorf("%s: %v", p.Name, err)
		}
	}
}

// nshieldProfile is an nShield profile named apart from the utimaco one, so that both pods are created.
func nshieldProfile() v1alpha1.HsmProfile {
	p := vendorProfile(v1alpha1.HsmVendorNShield)
	p.Name = "b"
	return p
}
