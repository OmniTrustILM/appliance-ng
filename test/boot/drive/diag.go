package main

import (
	"bytes"
	"context"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"

	"github.com/OmniTrustILM/appliance-ng/internal/platform"
)

// cmdDiag gathers the state behind a failed connector registration or a platform that never becomes ready.
const cmdDiag = "diag"

const (
	// diagTimeout bounds diag, which runs while the boot test fails.
	diagTimeout = 5 * time.Minute
	// diagLogLimit bounds how much of a container's log is kept.
	diagLogLimit = 8 << 20
)

var (
	tlsOptions   = schema.GroupVersionResource{Group: "traefik.io", Version: "v1alpha1", Resource: "tlsoptions"}
	certificates = schema.GroupVersionResource{Group: "cert-manager.io", Version: "v1", Resource: "certificates"}
	// adminCertificateNames are the Certificates of the administrator CA and of the administrator's certificate.
	adminCertificateNames = []string{"admin-ca-certificate", "admin-certificate"}
	// diagNamespaces are those of Traefik, cert-manager and the ILM operator, whose pods' logs diag keeps.
	diagNamespaces = []string{"traefik", "cert-manager", platform.OperatorNamespace}
	// keycloakPodPrefix starts the names of the managed Keycloak's pods, the only ILM pods whose logs diag keeps: the
	// others may print credentials the leak check of the boot test does not know.
	keycloakPodPrefix = platform.Name + "-keycloak-"
)

// acceptableCAs prints the CAs a server accepts client certificates from, once for each distinct set.
type acceptableCAs struct {
	// known are the CA certificates drive holds, whose subject key IDs are printed for the subjects they match.
	known []*x509.Certificate
	mu    sync.Mutex
	seen  map[string]bool
}

func (a *acceptableCAs) log(names [][]byte) {
	parts := make([]string, len(names))
	for i, name := range names {
		parts[i] = hex.EncodeToString(name)
	}
	set := strings.Join(parts, ",")
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.seen[set] {
		return
	}
	if a.seen == nil {
		a.seen = map[string]bool{}
	}
	a.seen[set] = true
	fmt.Printf("drive: the server accepts client certificates of %d CA(s)\n", len(names))
	for _, name := range names {
		fmt.Printf("drive: accepted CA %s\n", describeCA(name, a.known))
	}
}

// describeCA returns the subject of the DER-encoded distinguished name and the subject key ID of the local CA among
// known matched by that subject. A name holds no key ID, so the server's CA may be another one with the same subject.
func describeCA(name []byte, known []*x509.Certificate) string {
	subject := "an unparseable subject"
	var rdn pkix.RDNSequence
	if rest, err := asn1.Unmarshal(name, &rdn); err == nil && len(rest) == 0 {
		var n pkix.Name
		n.FillFromRDNSequence(&rdn)
		subject = n.String()
	}
	for _, cert := range known {
		if bytes.Equal(cert.RawSubject, name) && len(cert.SubjectKeyId) > 0 {
			return subject + ", local-ca-ski=" + hex.EncodeToString(cert.SubjectKeyId) + " (matched by subject)"
		}
	}
	return subject + ", no local CA with this subject"
}

// errorHistory keeps each distinct error a wait saw with the time it first saw it.
type errorHistory struct {
	now   func() time.Time
	first map[string]time.Time
	order []string
}

func newErrorHistory() *errorHistory {
	return &errorHistory{now: time.Now, first: map[string]time.Time{}}
}

// record returns f, noting each error it returns.
func (h *errorHistory) record(f func() error) func() error {
	return func() error {
		err := f()
		if err == nil {
			return nil
		}
		if _, ok := h.first[err.Error()]; !ok {
			h.first[err.Error()] = h.now()
			h.order = append(h.order, err.Error())
		}
		return err
	}
}

// print prints each distinct error with the time it was first seen, in that order.
func (h *errorHistory) print() {
	for _, msg := range h.order {
		fmt.Printf("drive: error first seen %s: %s\n", h.first[msg].UTC().Format(time.RFC3339), msg)
	}
}

// diag signs in, before setup is complete too when given --ca-file, issues a one-hour view kubeconfig into o.out and saves into o.dir what the edge's client-certificate
// check depends on: the TLSOption, the administrator Certificates and the logs of Traefik, cert-manager and the ILM
// operator. It reads no Secret and prints no file's content.
func diag(ctx context.Context, o options) error {
	c, err := setupClient(ctx, o)
	if err != nil {
		return err
	}
	if err := c.signIn(ctx, o); err != nil {
		return err
	}
	kubeconfig, err := c.viewKubeconfig(ctx, o.out)
	if err != nil {
		return err
	}
	cfg, err := o.forwarded().restConfig(kubeconfig)
	if err != nil {
		return err
	}
	cs, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return errors.New("not a usable kubeconfig")
	}
	dyn, err := dynamic.NewForConfig(cfg)
	if err != nil {
		return errors.New("not a usable kubeconfig")
	}
	return collectRegistration(ctx, cs, dyn, o.dir)
}

// viewKubeconfig issues a one-hour view kubeconfig and writes it to out, readable by the owner only.
func (c *client) viewKubeconfig(ctx context.Context, out string) ([]byte, error) {
	step("issue a view kubeconfig")
	var kubeconfig []byte
	if err := c.call(ctx, http.MethodPost, "/appliance/api/v1/access/kubeconfig",
		map[string]any{"role": "view", "hours": 1}, &kubeconfig); err != nil {
		return nil, err
	}
	return kubeconfig, writeSecret(out, kubeconfig)
}

// collectRegistration writes the TLSOption of the edge, the administrator Certificates, a summary of every pod and the
// logs of the pods in diagNamespaces and of Keycloak into dir. It goes on after a failure and returns them all.
func collectRegistration(ctx context.Context, cs kubernetes.Interface, dyn dynamic.Interface, dir string) error {
	step("registration diagnostics")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	errs := []error{saveObject(ctx, dyn, tlsOptions, platform.TLSOptionName, filepath.Join(dir, "tlsoption-"+platform.TLSOptionName+".json"))}
	for _, name := range adminCertificateNames {
		errs = append(errs, saveObject(ctx, dyn, certificates, name, filepath.Join(dir, "certificate-"+name+".json")))
	}
	errs = append(errs, savePods(ctx, cs, filepath.Join(dir, "pods.json")))
	for _, ns := range diagNamespaces {
		errs = append(errs, saveLogs(ctx, cs, ns, dir, ""))
	}
	errs = append(errs, saveLogs(ctx, cs, platform.Namespace, dir, keycloakPodPrefix))
	fmt.Printf("drive: registration diagnostics in %s\n", dir)
	return errors.Join(errs...)
}

// saveObject writes the object name of resource in the ILM namespace to path as JSON, without its managed fields.
func saveObject(ctx context.Context, dyn dynamic.Interface, resource schema.GroupVersionResource, name, path string) error {
	obj, err := dyn.Resource(resource).Namespace(platform.Namespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("get %s %s: %w", resource.Resource, name, err)
	}
	unstructured.RemoveNestedField(obj.Object, "metadata", "managedFields")
	data, err := json.MarshalIndent(obj.Object, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, data, 0o600)
}

// podSummary is what a pod's status says about why it is not running.
type podSummary struct {
	Namespace  string             `json:"namespace"`
	Name       string             `json:"name"`
	Phase      corev1.PodPhase    `json:"phase"`
	Reason     string             `json:"reason,omitempty"`
	Containers []containerSummary `json:"containers,omitempty"`
}

type containerSummary struct {
	Name     string `json:"name"`
	Ready    bool   `json:"ready"`
	Restarts int32  `json:"restarts"`
	Waiting  string `json:"waiting,omitempty"`
	Stopped  string `json:"stopped,omitempty"`
}

// savePods writes to path the phase of every pod in every namespace and the state of its containers.
func savePods(ctx context.Context, cs kubernetes.Interface, path string) error {
	pods, err := cs.CoreV1().Pods(metav1.NamespaceAll).List(ctx, metav1.ListOptions{})
	if err != nil {
		return fmt.Errorf("list the pods: %w", err)
	}
	summaries := make([]podSummary, 0, len(pods.Items))
	for _, pod := range pods.Items {
		s := podSummary{Namespace: pod.Namespace, Name: pod.Name, Phase: pod.Status.Phase, Reason: pod.Status.Reason}
		for _, c := range append(pod.Status.InitContainerStatuses, pod.Status.ContainerStatuses...) {
			container := containerSummary{Name: c.Name, Ready: c.Ready, Restarts: c.RestartCount}
			if w := c.State.Waiting; w != nil {
				container.Waiting = strings.TrimSpace(w.Reason + ": " + w.Message)
			}
			t := c.State.Terminated
			if t == nil {
				t = c.LastTerminationState.Terminated
			}
			if t != nil {
				container.Stopped = fmt.Sprintf("%s (exit %d)", t.Reason, t.ExitCode)
			}
			s.Containers = append(s.Containers, container)
		}
		summaries = append(summaries, s)
	}
	data, err := json.MarshalIndent(summaries, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, data, 0o600)
}

// saveLogs writes the log of every container of the pods in ns whose names start with prefix into dir, one file each.
func saveLogs(ctx context.Context, cs kubernetes.Interface, ns, dir, prefix string) error {
	pods, err := cs.CoreV1().Pods(ns).List(ctx, metav1.ListOptions{})
	if err != nil {
		return fmt.Errorf("list the pods in %s: %w", ns, err)
	}
	var errs []error
	for _, pod := range pods.Items {
		if !strings.HasPrefix(pod.Name, prefix) {
			continue
		}
		for _, container := range pod.Spec.Containers {
			path := filepath.Join(dir, ns+"."+pod.Name+"."+container.Name+".log")
			errs = append(errs, saveLog(ctx, cs, pod, container.Name, path))
		}
	}
	return errors.Join(errs...)
}

func saveLog(ctx context.Context, cs kubernetes.Interface, pod corev1.Pod, container, path string) error {
	limit := int64(diagLogLimit)
	opts := &corev1.PodLogOptions{Container: container, LimitBytes: &limit}
	stream, err := cs.CoreV1().Pods(pod.Namespace).GetLogs(pod.Name, opts).Stream(ctx)
	if err != nil {
		return fmt.Errorf("read the log of %s/%s: %w", pod.Namespace, pod.Name, err)
	}
	defer func() { _ = stream.Close() }()
	log, err := io.ReadAll(io.LimitReader(stream, diagLogLimit))
	if err != nil {
		return fmt.Errorf("read the log of %s/%s: %w", pod.Namespace, pod.Name, err)
	}
	return os.WriteFile(path, log, 0o600)
}
