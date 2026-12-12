package hsm

import (
	"encoding/json"
	"fmt"
	"net"
	"strconv"
	"strings"

	otilm "github.com/OmniTrustILM/operator/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"

	v1alpha1 "github.com/OmniTrustILM/appliance-ng/api/v1alpha1"
	"github.com/OmniTrustILM/appliance-ng/internal/platform"
	"github.com/OmniTrustILM/appliance-ng/internal/release"
)

// Namespace holds the HSM connectors; it enforces Pod Security restricted.
const Namespace = "ilm-hsm"

// PINKey is the key of the PIN in the Secret that a profile's SecretRef names.
const PINKey = "pin"

const (
	providerPort = 8080
	// gracePeriod covers the provider's shutdown timeout.
	gracePeriod int64 = 420
	// yubiHSMDevice is the generic device plugin's device of any YubiHSM 2, and yubiHSMResource what it advertises
	// under its domain.
	deviceDomain                        = "devic.es/"
	yubiHSMDevice                       = "yubihsm"
	yubiHSMResource corev1.ResourceName = deviceDomain + yubiHSMDevice
	// The broker listens on a port and answers its probes on the next one.
	yubiHSMPort = 8059
	softHSMPort = 8051
	// networkPort is the broker port of the other network vendors; a pod runs one broker only.
	networkPort = 8051
	tokenVolume = "softhsm-tokens"
	// softHSMTokens is where SoftHSM keeps its token; a volume over its parent would hide it.
	softHSMTokens = "/var/lib/pkcs11-vendor/tokens"
)

// pinSecretEnv names the version of a SoftHSM profile's PIN Secret in its broker's environment.
const pinSecretEnv = "SOFTHSM_PIN_SECRET_VERSION"

// secretEnv names the version of the Secret the broker of vendor follows in its environment; "" for none.
func secretEnv(vendor string) string {
	switch {
	case vendor == v1alpha1.HsmVendorSoftHSM:
		return pinSecretEnv
	case isVendorImage(vendor):
		return filesSecretEnv
	}
	return ""
}

// Render returns the Connector of the profile p: the PKCS#11 provider of images with the broker sidecar of the
// profile's vendor, one replica replaced only after it stops, placed on the profile's node or tag. The broker of a
// utimaco or nshield profile runs the profile's own image.
//
// secret is the version, UID and resource version, of a SoftHSM profile's PIN Secret or of another network profile's
// files Secret. It is part of the sidecar's environment, so a profile removed and added again under its name, or a
// PIN a restore writes into the Secret, gets a new pod and a new token with that PIN instead of the old one, and new
// vendor files restart the broker.
func Render(p v1alpha1.HsmProfile, images release.HsmImages, secret string) (otilm.Connector, error) {
	image := images.Sidecars[p.Vendor]
	if isVendorImage(p.Vendor) {
		image = p.Image
	}
	if images.Provider == "" || image == "" {
		return otilm.Connector{}, fmt.Errorf("hsm profile %s: the release has no images for vendor %s", p.Name, p.Vendor)
	}
	var sidecar corev1.Container
	var port int
	var volumes []otilm.VolumeSpec
	var err error
	switch p.Vendor {
	case v1alpha1.HsmVendorYubiHSM:
		// The API validates this, but an Appliance applied directly is not: without its node the pod could take a
		// YubiHSM on any node.
		if p.Kind != v1alpha1.HsmKindUSB || p.Node == "" {
			return otilm.Connector{}, fmt.Errorf("hsm profile %s: a yubihsm profile needs kind usb and a node", p.Name)
		}
		port = yubiHSMPort
		sidecar = broker(p.Vendor, image, port)
		// Without Yubico's udev rule the device node belongs to root:root with mode 0664.
		sidecar.SecurityContext.RunAsGroup = ptr.To[int64](0)
		sidecar.Resources.Limits[usbResource(p)] = resource.MustParse("1")
	case v1alpha1.HsmVendorSoftHSM:
		port = softHSMPort
		sidecar = broker(p.Vendor, image, port)
		sidecar.VolumeMounts = []corev1.VolumeMount{{Name: tokenVolume, MountPath: softHSMTokens}}
		volumes = []otilm.VolumeSpec{{Name: tokenVolume, MountPath: softHSMTokens, EmptyDir: &otilm.EmptyDirSpec{}}}
		// The image's default user PIN is public, so the PIN must come from the profile's Secret.
		if p.SecretRef == "" {
			return otilm.Connector{}, fmt.Errorf("hsm profile %s: a softhsm profile needs a secretRef holding its PIN", p.Name)
		}
		// The security officer PIN stays the image's default: SoftHSM is a test token.
		sidecar.Env = append(sidecar.Env, corev1.EnvVar{Name: "SOFTHSM_USER_PIN", ValueFrom: &corev1.EnvVarSource{
			SecretKeyRef: &corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: p.SecretRef}, Key: PINKey},
		}}, corev1.EnvVar{Name: pinSecretEnv, Value: secret})
	case v1alpha1.HsmVendorUtimaco, v1alpha1.HsmVendorNShield:
		port = networkPort
		if sidecar, err = vendorBroker(p, port, secret); err != nil {
			return otilm.Connector{}, err
		}
	default:
		return otilm.Connector{}, fmt.Errorf("hsm profile %s: unknown vendor %s", p.Name, p.Vendor)
	}
	profiles, err := json.Marshal([]configProfile{{Name: p.Name, Endpoint: loopback(port)}})
	if err != nil {
		return otilm.Connector{}, err
	}

	provider, digest, _ := strings.Cut(images.Provider, "@")
	repository, tag := platform.SplitTag(provider)
	c := otilm.Connector{
		TypeMeta:   metav1.TypeMeta{APIVersion: otilm.GroupVersion.String(), Kind: "Connector"},
		ObjectMeta: metav1.ObjectMeta{Name: "hsm-" + p.Name, Namespace: Namespace},
		Spec: otilm.ConnectorSpec{
			Image:   otilm.ImageSpec{Repository: repository, Tag: tag, Digest: digest},
			Service: otilm.ServiceSpec{Port: providerPort},
			Env: []otilm.EnvVar{
				{Name: "PORT", Value: strconv.Itoa(providerPort)},
				{Name: "PKCS11_PROFILES", Value: string(profiles)},
			},
			Probes:        platform.Probes("/v2/health/liveness"),
			Replicas:      ptr.To[int32](1),
			Strategy:      &otilm.DeploymentStrategySpec{Type: "Recreate"},
			Lifecycle:     &otilm.LifecycleSpec{TerminationGracePeriodSeconds: ptr.To(gracePeriod)},
			NodeSelector:  nodeSelector(p),
			Sidecars:      []corev1.Container{sidecar},
			Volumes:       volumes,
			NetworkPolicy: &otilm.WorkloadNetworkPolicySpec{Enabled: ptr.To(false)},
			Registration: &otilm.RegistrationSpec{
				PlatformURL: platform.CoreAPIURL,
				Name:        "HSM " + p.Name,
				AuthType:    otilm.AuthTypeNone,
			},
		},
	}
	if isVendorImage(p.Vendor) {
		withVendorPod(&c.Spec, p)
	}
	return c, nil
}

// isVendorImage tells whether the broker of vendor runs an image the customer supplies rather than one of the release.
func isVendorImage(vendor string) bool {
	return vendor == v1alpha1.HsmVendorUtimaco || vendor == v1alpha1.HsmVendorNShield
}

// configProfile is an entry of the provider's PKCS11_PROFILES: a profile served by the broker at endpoint.
type configProfile struct {
	Name     string `json:"name"`
	Endpoint string `json:"endpoint"`
}

// broker is the sidecar of vendor, listening on the loopback port and answering its probes on the next port.
func broker(vendor, image string, port int) corev1.Container {
	return corev1.Container{
		Name:  "broker-" + vendor,
		Image: image,
		Env: []corev1.EnvVar{
			{Name: "PKCS11_PROXY_LISTEN", Value: loopback(port)},
			{Name: "PKCS11_PROXY_HEALTH_LISTEN", Value: loopback(port + 1)},
		},
		// The broker's /readyz waits up to 5 s for its tokens. /healthz is the broker's own health, not the module's.
		ReadinessProbe: &corev1.Probe{ProbeHandler: sidecarProbe("/readyz"), PeriodSeconds: 10, TimeoutSeconds: 6},
		LivenessProbe:  &corev1.Probe{ProbeHandler: sidecarProbe("/healthz"), InitialDelaySeconds: 15, PeriodSeconds: 30},
		Resources: corev1.ResourceRequirements{
			Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("50m"), corev1.ResourceMemory: resource.MustParse("64Mi")},
			Limits:   corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("256Mi")},
		},
		SecurityContext: &corev1.SecurityContext{
			RunAsNonRoot:             ptr.To(true),
			ReadOnlyRootFilesystem:   ptr.To(true),
			AllowPrivilegeEscalation: ptr.To(false),
			Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
			SeccompProfile:           &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
		},
	}
}

// sidecarProbe asks a broker health endpoint from inside the sidecar: the endpoint listens on the loopback address.
func sidecarProbe(path string) corev1.ProbeHandler {
	return corev1.ProbeHandler{Exec: &corev1.ExecAction{Command: []string{"sidecar-probe", path}}}
}

func loopback(port int) string { return net.JoinHostPort("127.0.0.1", strconv.Itoa(port)) }

// nodeSelector places a USB profile on its node, whose Kubernetes name is the first label of its host name, and a
// network profile on the nodes with its tag, or anywhere.
func nodeSelector(p v1alpha1.HsmProfile) map[string]string {
	switch {
	case p.Node != "":
		name, _, _ := strings.Cut(p.Node, ".")
		return map[string]string{corev1.LabelHostname: name}
	case p.NodeTag != "":
		return map[string]string{v1alpha1.TagLabel(p.NodeTag): "true"}
	}
	return nil
}

// serialDevice is the generic device plugin's device of the YubiHSM 2 with serial.
func serialDevice(serial string) string { return yubiHSMDevice + "-" + serial }

// usbResource is what the generic device plugin advertises for the YubiHSM of p: the device of its serial, or of any
// YubiHSM without one.
func usbResource(p v1alpha1.HsmProfile) corev1.ResourceName {
	if p.Serial == "" {
		return yubiHSMResource
	}
	return corev1.ResourceName(deviceDomain + serialDevice(p.Serial))
}

// RenderNamespace returns the namespace of the HSM connectors, enforcing Pod Security restricted.
func RenderNamespace() *corev1.Namespace {
	return &corev1.Namespace{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Namespace"},
		ObjectMeta: metav1.ObjectMeta{Name: Namespace, Labels: map[string]string{
			"pod-security.kubernetes.io/enforce": "restricted",
		}},
	}
}

// RenderNetworkPolicy returns the policy that admits to the HSM connectors only ILM, which calls them, and the
// operator, which checks their health. The operator's own policy would admit only their own namespace.
func RenderNetworkPolicy() *networkingv1.NetworkPolicy {
	port := intstr.FromInt32(providerPort)
	from := func(namespace string) networkingv1.NetworkPolicyPeer {
		return networkingv1.NetworkPolicyPeer{NamespaceSelector: &metav1.LabelSelector{
			MatchLabels: map[string]string{corev1.LabelMetadataName: namespace},
		}}
	}
	return &networkingv1.NetworkPolicy{
		TypeMeta:   metav1.TypeMeta{APIVersion: networkingv1.SchemeGroupVersion.String(), Kind: "NetworkPolicy"},
		ObjectMeta: metav1.ObjectMeta{Name: "hsm-connectors", Namespace: Namespace},
		Spec: networkingv1.NetworkPolicySpec{
			PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress},
			Ingress: []networkingv1.NetworkPolicyIngressRule{{
				Ports: []networkingv1.NetworkPolicyPort{{Protocol: ptr.To(corev1.ProtocolTCP), Port: &port}},
				From:  []networkingv1.NetworkPolicyPeer{from(platform.Namespace), from(platform.OperatorNamespace)},
			}},
		},
	}
}
