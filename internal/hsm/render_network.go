package hsm

import (
	"fmt"

	otilm "github.com/OmniTrustILM/operator/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	v1alpha1 "github.com/OmniTrustILM/appliance-ng/api/v1alpha1"
	"github.com/OmniTrustILM/appliance-ng/internal/hsm/vendors"
)

const (
	// vendorFilesPath is where a broker reads the vendor files uploaded for its profile.
	vendorFilesPath = "/etc/pkcs11-vendor"
	// vendorDataPath is where a broker keeps the state its vendor client writes.
	vendorDataPath = "/var/lib/pkcs11-vendor"
	keyDataVolume  = "kmdata"
	// keyDataStorageClass provisions the nShield key data on the node the pod first runs on.
	keyDataStorageClass = "local-path"
	keyDataSize         = "1Gi"
	// vendorFSGroup owns the key data volume, so that the broker, which runs as no fixed user, can write it.
	vendorFSGroup int64 = 10001
	// filesSecretEnv names the version of a profile's files Secret in its broker's environment.
	filesSecretEnv = "PKCS11_VENDOR_FILES_VERSION"
)

// vendorBroker returns the sidecar of a utimaco or nshield profile p on the profile's own image, refusing a profile
// without its image, files Secret or required settings: its settings, with the vendor's defaults, in its environment, and its files Secret, of version filesSecret, read-only at
// vendorFilesPath.
func vendorBroker(p v1alpha1.HsmProfile, port int, filesSecret string) (corev1.Container, error) {
	v, err := vendors.Get(p.Vendor)
	if err != nil {
		return corev1.Container{}, err
	}
	if p.Image == "" || p.FilesRef == "" {
		return corev1.Container{}, fmt.Errorf("hsm profile %s: a %s profile needs its image and its files Secret", p.Name, p.Vendor)
	}
	// The API validates the settings, but an Appliance applied directly is not: without its pinned identity the
	// nShield client would trust the appliance it finds on the network.
	if err := v.CheckSettings(p.Settings); err != nil {
		return corev1.Container{}, fmt.Errorf("hsm profile %s: %w", p.Name, err)
	}
	sidecar := broker(p.Vendor, p.Image, port)
	for _, s := range v.Settings {
		value := p.Settings[s.Key]
		if value == "" {
			value = s.Default
		}
		if value != "" {
			sidecar.Env = append(sidecar.Env, corev1.EnvVar{Name: s.Env, Value: value})
		}
	}
	sidecar.Env = append(sidecar.Env, corev1.EnvVar{Name: filesSecretEnv, Value: filesSecret})
	sidecar.VolumeMounts = []corev1.VolumeMount{{Name: filesVolume(p), MountPath: vendorFilesPath, ReadOnly: true}}
	switch p.Vendor {
	case v1alpha1.HsmVendorUtimaco:
		sidecar.Resources.Requests[corev1.ResourceMemory] = resource.MustParse("128Mi")
		sidecar.Resources.Limits[corev1.ResourceMemory] = resource.MustParse("512Mi")
	case v1alpha1.HsmVendorNShield:
		// The broker listens only once the nShield answers, so a probe would restart a broker still connecting.
		sidecar.ReadinessProbe, sidecar.LivenessProbe = nil, nil
		sidecar.Resources.Requests[corev1.ResourceCPU] = resource.MustParse("100m")
		sidecar.Resources.Requests[corev1.ResourceMemory] = resource.MustParse("256Mi")
		sidecar.Resources.Limits[corev1.ResourceMemory] = resource.MustParse("1Gi")
		// The nShield client writes outside its data directory.
		sidecar.SecurityContext.ReadOnlyRootFilesystem = ptr.To(false)
		sidecar.VolumeMounts = append(sidecar.VolumeMounts, corev1.VolumeMount{Name: keyDataVolume, MountPath: vendorDataPath})
	}
	return sidecar, nil
}

// filesVolume is the name the operator gives the volume of the profile's files Secret.
func filesVolume(p v1alpha1.HsmProfile) string {
	return "secret-" + p.FilesRef
}

// withVendorPod adds to spec what the pod of a utimaco or nshield profile p needs besides its broker: the files
// Secret as a volume, the vendor's architecture, and for nShield the key data volume, writable by the pod's group.
func withVendorPod(spec *otilm.ConnectorSpec, p v1alpha1.HsmProfile) {
	v, _ := vendors.Get(p.Vendor)
	spec.SecretRefs = []otilm.SecretRef{{Name: p.FilesRef, Type: otilm.RefTypeVolume, MountPath: ptr.To(vendorFilesPath)}}
	if v.Arch != "" {
		if spec.NodeSelector == nil {
			spec.NodeSelector = map[string]string{}
		}
		spec.NodeSelector[corev1.LabelArchStable] = v.Arch
	}
	if p.Vendor == v1alpha1.HsmVendorNShield {
		spec.Volumes = []otilm.VolumeSpec{{Name: keyDataVolume, MountPath: vendorDataPath,
			PersistentVolumeClaim: &otilm.PVCSpec{ClaimName: KeyDataName(p.Name)}}}
		spec.SecurityContext = &otilm.SecurityContextSpec{FSGroup: ptr.To(vendorFSGroup)}
	}
}

// KeyDataName is the claim that keeps the key data of the nShield profile profile.
func KeyDataName(profile string) string {
	return "hsm-" + profile + "-kmdata"
}

// RenderKeyData returns the claim that keeps the key data of an nShield profile p, nil for another profile. The
// claim holds key blobs, so it outlives the profile.
func RenderKeyData(p v1alpha1.HsmProfile) *corev1.PersistentVolumeClaim {
	if p.Vendor != v1alpha1.HsmVendorNShield {
		return nil
	}
	return &corev1.PersistentVolumeClaim{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "PersistentVolumeClaim"},
		ObjectMeta: metav1.ObjectMeta{Name: KeyDataName(p.Name), Namespace: Namespace},
		Spec: corev1.PersistentVolumeClaimSpec{
			AccessModes:      []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			StorageClassName: ptr.To(keyDataStorageClass),
			Resources: corev1.VolumeResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse(keyDataSize)},
			},
		},
	}
}
