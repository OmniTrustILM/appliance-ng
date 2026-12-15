// Package logship renders the OpenTelemetry Collector that ships the appliance's logs to its log destinations.
package logship

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"

	"github.com/OmniTrustILM/appliance-ng/api/v1alpha1"
)

// Image is the collector's image as release.yaml pins it.
const Image = "docker.io/otel/opentelemetry-collector-contrib:0.167.0"

// BusyboxImage is the image of the init container that removes stale queue files, as release.yaml lists it.
const BusyboxImage = "docker.io/library/busybox:1.38.0"

const (
	// Namespace holds the collector; it enforces Pod Security privileged for the host's log files and network.
	Namespace = "appliance-logging"
	// Name is the collector's DaemonSet, ServiceAccount, ConfigMap and Secret.
	Name = "log-collector"
	// TalosPort is where the collector takes Talos's service and kernel logs, on the node's loopback address.
	TalosPort = 5170
	// MetricsPort is where the collector serves its own Prometheus metrics, on the node's IP.
	MetricsPort = 8890
	// HealthPort is where the collector answers its probes, on the node's IP.
	HealthPort = 13133
	// HostDir holds the collector's file checkpoints and queues on the node's data volume.
	HostDir = "/var/mnt/data/log-collector"
	// QueueBytes is the most a destination's queue holds on a node.
	QueueBytes = 512 << 20
)

// ChecksumAnnotation on the pod template is the checksum of the config and the Secrets, so a change rolls the pods.
const ChecksumAnnotation = "appliance.otilm.com/config-checksum"

// revisionAnnotationPrefix starts the pod annotation that holds a destination's Revision.
const revisionAnnotationPrefix = "appliance.otilm.com/log-destination-"

// Revision is what a collector runs of destination d whose Secret has the resource version secretVersion; a pod
// carries it in an annotation, so a test waits for the pods that run the destination as saved.
func Revision(d v1alpha1.LogDestination, secretVersion string) string {
	return ExporterID(d) + "@" + secretVersion
}

const labelName = "app.kubernetes.io/name"

// Destination is a log destination with the data of its Secret, by the keys v1alpha1.LogSecret*.
type Destination struct {
	v1alpha1.LogDestination
	Secret map[string][]byte
	// SecretVersion is the resource version of the destination's Secret; the collector restarts when it changes.
	SecretVersion string
}

// Inputs are what the collector is rendered from.
type Inputs struct {
	ApplianceName string
	Version       string
	// Image and InitImage are the pinned references of the collector and of busybox.
	Image     string
	InitImage string
	// Destinations are the destinations, in the spec's order, with content and CA defaulted.
	Destinations []Destination
	// TrustBundle is the appliance's trust bundle PEM; it may be empty.
	TrustBundle []byte
	Proxy       *v1alpha1.ProxySpec
	NoProxy     string
}

// Render returns the collector's ServiceAccount, Secret, ConfigMap and DaemonSet; its namespace comes with the
// manager.
func Render(in Inputs) ([]*unstructured.Unstructured, error) {
	if len(in.Destinations) == 0 {
		return nil, errors.New("the log collector needs a log destination")
	}
	for _, image := range []string{in.Image, in.InitImage} {
		if !strings.Contains(image, "@") {
			return nil, fmt.Errorf("image %q has no digest", image)
		}
	}
	files, err := secretFiles(in)
	if err != nil {
		return nil, err
	}
	config, err := collectorConfig(in)
	if err != nil {
		return nil, err
	}
	meta := metav1.ObjectMeta{Namespace: Namespace, Name: Name, Labels: labels()}
	objects := []runtime.Object{
		&corev1.ServiceAccount{
			TypeMeta:                     metav1.TypeMeta{APIVersion: "v1", Kind: "ServiceAccount"},
			ObjectMeta:                   meta,
			AutomountServiceAccountToken: ptr.To(false),
		},
		&corev1.Secret{
			TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Secret"},
			ObjectMeta: meta,
			Type:       corev1.SecretTypeOpaque,
			Data:       files,
		},
		&corev1.ConfigMap{
			TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "ConfigMap"},
			ObjectMeta: meta,
			Data:       map[string]string{configFile: string(config)},
		},
		daemonSet(in, checksum(config, in)),
	}
	out := make([]*unstructured.Unstructured, 0, len(objects))
	for _, obj := range objects {
		content, err := runtime.DefaultUnstructuredConverter.ToUnstructured(obj)
		if err != nil {
			return nil, err
		}
		u := &unstructured.Unstructured{Object: content}
		unstructured.RemoveNestedField(u.Object, "status")
		unstructured.RemoveNestedField(u.Object, "metadata", "creationTimestamp")
		unstructured.RemoveNestedField(u.Object, "spec", "template", "metadata", "creationTimestamp")
		out = append(out, u)
	}
	return out, nil
}

// containerName is the name of the collector's container in its pods.
const containerName = "collector"

func labels() map[string]string {
	return map[string]string{labelName: Name}
}

// checksum is the SHA-256 of the config, the trust bundle and the versions of the destinations' Secrets. It does not
// hash the credentials themselves: whoever can read the DaemonSet could otherwise test guesses of a weak password.
func checksum(config []byte, in Inputs) string {
	h := sha256.New()
	h.Write(config)
	h.Write(fmt.Appendf(nil, "\x00%d\x00", len(in.TrustBundle)))
	h.Write(in.TrustBundle)
	for _, d := range in.Destinations {
		h.Write(fmt.Appendf(nil, "\x00%s\x00%s", d.Name, d.SecretVersion))
	}
	return hex.EncodeToString(h.Sum(nil))
}

// podAnnotations are the checksum and the Revision of every destination.
func podAnnotations(in Inputs, sum string) map[string]string {
	out := map[string]string{ChecksumAnnotation: sum}
	for _, d := range in.Destinations {
		out[revisionAnnotationPrefix+d.Name] = Revision(d.LogDestination, d.SecretVersion)
	}
	return out
}

// queueCleanup is the init container's script: it removes the queue files of exporters that are no longer
// configured, so a renamed or removed destination's backlog does not keep its disk.
func queueCleanup(in Inputs) string {
	keep := make([]string, 0, len(in.Destinations))
	for _, d := range in.Destinations {
		keep = append(keep, queueFile(ExporterID(d.LogDestination)))
	}
	return fmt.Sprintf(`mkdir -p %s && cd %s && for f in *; do [ -e "$f" ] || continue; case "$f" in %s) ;; *) echo "removing queue $f"; rm -rf -- "$f" ;; esac; done`,
		queueDir, queueDir, strings.Join(keep, "|"))
}

// daemonSet runs the collector on every node in the host network, as root for the pods' log files but without
// capabilities, its config and Secret mounted read-only.
func daemonSet(in Inputs, sum string) *appsv1.DaemonSet {
	security := &corev1.SecurityContext{
		RunAsUser: ptr.To[int64](0), RunAsGroup: ptr.To[int64](0),
		AllowPrivilegeEscalation: ptr.To(false), ReadOnlyRootFilesystem: ptr.To(true),
		Capabilities: &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
	}
	field := func(name, path string) corev1.EnvVar {
		return corev1.EnvVar{Name: name, ValueFrom: &corev1.EnvVarSource{FieldRef: &corev1.ObjectFieldSelector{FieldPath: path}}}
	}
	env := []corev1.EnvVar{field("NODE_IP", "status.hostIP"), field("NODE_NAME", "spec.nodeName")}
	if p := in.Proxy; p != nil {
		if p.HTTP != "" {
			env = append(env, corev1.EnvVar{Name: "HTTP_PROXY", Value: p.HTTP})
		}
		if p.HTTPS != "" {
			env = append(env, corev1.EnvVar{Name: "HTTPS_PROXY", Value: p.HTTPS})
		}
		if in.NoProxy != "" {
			env = append(env, corev1.EnvVar{Name: "NO_PROXY", Value: in.NoProxy})
		}
	}
	hostPath := func(name, path string, kind corev1.HostPathType) corev1.Volume {
		return corev1.Volume{Name: name, VolumeSource: corev1.VolumeSource{HostPath: &corev1.HostPathVolumeSource{Path: path, Type: &kind}}}
	}
	data := corev1.VolumeMount{Name: "data", MountPath: HostDir}
	probe := func(period int32) *corev1.Probe {
		return &corev1.Probe{PeriodSeconds: period, ProbeHandler: corev1.ProbeHandler{
			HTTPGet: &corev1.HTTPGetAction{Path: "/", Port: intstr.FromInt32(HealthPort)},
		}}
	}
	return &appsv1.DaemonSet{
		TypeMeta:   metav1.TypeMeta{APIVersion: "apps/v1", Kind: "DaemonSet"},
		ObjectMeta: metav1.ObjectMeta{Namespace: Namespace, Name: Name, Labels: labels()},
		Spec: appsv1.DaemonSetSpec{
			Selector: &metav1.LabelSelector{MatchLabels: labels()},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels(), Annotations: podAnnotations(in, sum)},
				Spec: corev1.PodSpec{
					ServiceAccountName:           Name,
					AutomountServiceAccountToken: ptr.To(false),
					EnableServiceLinks:           ptr.To(false),
					HostNetwork:                  true,
					DNSPolicy:                    corev1.DNSClusterFirstWithHostNet,
					Tolerations:                  []corev1.Toleration{{Operator: corev1.TolerationOpExists}},
					SecurityContext: &corev1.PodSecurityContext{
						SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
					},
					InitContainers: []corev1.Container{{
						Name: "queue-cleanup", Image: in.InitImage,
						Command:         []string{"sh", "-c", queueCleanup(in)},
						SecurityContext: security, VolumeMounts: []corev1.VolumeMount{data},
					}},
					Containers: []corev1.Container{{
						Name: containerName, Image: in.Image,
						Args:           []string{"--config=" + configDir + "/" + configFile},
						Env:            env,
						ReadinessProbe: probe(10), LivenessProbe: probe(20),
						Resources: corev1.ResourceRequirements{
							Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("50m"), corev1.ResourceMemory: resource.MustParse("128Mi")},
							Limits:   corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("512Mi")},
						},
						SecurityContext: security,
						VolumeMounts: []corev1.VolumeMount{
							{Name: "pods", MountPath: podLogs, ReadOnly: true},
							data,
							{Name: "config", MountPath: configDir + "/" + configFile, SubPath: configFile, ReadOnly: true},
							{Name: "secret", MountPath: secretDir, ReadOnly: true},
						},
					}},
					Volumes: []corev1.Volume{
						hostPath("pods", podLogs, corev1.HostPathDirectory),
						hostPath("data", HostDir, corev1.HostPathDirectoryOrCreate),
						{Name: "config", VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{
							LocalObjectReference: corev1.LocalObjectReference{Name: Name},
						}}},
						{Name: "secret", VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
							SecretName: Name, DefaultMode: ptr.To[int32](0o400),
						}}},
					},
				},
			},
		},
	}
}
