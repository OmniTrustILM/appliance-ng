package support

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sort"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/metadata"

	"github.com/OmniTrustILM/appliance-ng/internal/logtail"
	"github.com/OmniTrustILM/appliance-ng/internal/platform"
)

// ErrBadWindow is returned by ParseWindow for a name that is not a window.
var ErrBadWindow = errors.New("unknown time window")

var windows = map[string]time.Duration{"1h": time.Hour, "6h": 6 * time.Hour, "24h": 24 * time.Hour}

// Window is how far back a bundle looks.
type Window struct {
	Name string
	// Since is the start of the window; nil for all of it.
	Since *time.Time
}

// ParseWindow returns the window called name, ending at now: 1h, 6h, 24h or all.
func ParseWindow(name string, now time.Time) (Window, error) {
	if name == "all" {
		return Window{Name: name}, nil
	}
	d, ok := windows[name]
	if !ok {
		return Window{}, fmt.Errorf("%w %q", ErrBadWindow, name)
	}
	since := now.Add(-d)
	return Window{Name: name, Since: &since}, nil
}

const redactedField = redacted

// kubernetesDir is the directory of a bundle that holds the Kubernetes objects.
const kubernetesDir = "kubernetes/"

type customResource struct {
	gvr  schema.GroupVersionResource
	kind string
}

// kubeCustomResources are the custom resources of the platform and its operators that a bundle holds.
var kubeCustomResources = []customResource{
	{schema.GroupVersionResource{Group: "otilm.com", Version: "v1alpha1", Resource: "platforms"}, "Platform"},
	{schema.GroupVersionResource{Group: "otilm.com", Version: "v1alpha1", Resource: "connectors"}, "Connector"},
	{schema.GroupVersionResource{Group: "postgresql.cnpg.io", Version: "v1", Resource: "clusters"}, "Cluster"},
	{schema.GroupVersionResource{Group: "postgresql.cnpg.io", Version: "v1", Resource: "poolers"}, "Pooler"},
	{schema.GroupVersionResource{Group: "cert-manager.io", Version: "v1", Resource: "certificates"}, "Certificate"},
	{schema.GroupVersionResource{Group: "traefik.io", Version: "v1alpha1", Resource: "ingressroutes"}, "IngressRoute"},
	{schema.GroupVersionResource{Group: "traefik.io", Version: "v1alpha1", Resource: "tlsoptions"}, "TLSOption"},
}

var configMapResource = schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}

// KubeSource reads the cluster through a view-only identity. It never reads Secrets, and of ConfigMaps only
// their names.
type KubeSource struct {
	Kube     kubernetes.Interface
	Dynamic  dynamic.Interface
	Metadata metadata.Interface
}

type objectSet struct {
	file       string
	namespaced bool
	list       func(ctx context.Context) ([]map[string]any, error)
}

// CollectObjects adds the cluster's objects within the window to the archive. A part that cannot be read is
// recorded as an error in the archive.
func (k KubeSource) CollectObjects(ctx context.Context, a *Archive, w Window) {
	for _, set := range k.objectSets(w) {
		if ctx.Err() != nil {
			a.Error("kubernetes", ctx.Err())
			return
		}
		items, err := set.list(ctx)
		if err != nil {
			a.Error(set.file, err)
			continue
		}
		if set.file == "pods" {
			addPodSummary(a, items)
		}
		writeObjects(a, set, items)
	}
	k.collectConfigMapNames(ctx, a)
}

func (k KubeSource) objectSets(w Window) []objectSet {
	core, apps := k.Kube.CoreV1(), k.Kube.AppsV1()
	sets := []objectSet{
		{"nodes", false, listed("nodes", core.Nodes().List, func(l *corev1.NodeList) []corev1.Node { return l.Items })},
		{"pods", true, listed("pods", core.Pods(metav1.NamespaceAll).List, func(l *corev1.PodList) []corev1.Pod { return l.Items })},
		{"events", true, listed("events", core.Events(metav1.NamespaceAll).List, func(l *corev1.EventList) []corev1.Event {
			return eventsIn(l.Items, w)
		})},
		{"deployments", true, listed("deployments", apps.Deployments(metav1.NamespaceAll).List,
			func(l *appsv1.DeploymentList) []appsv1.Deployment { return l.Items })},
		{"statefulsets", true, listed("statefulsets", apps.StatefulSets(metav1.NamespaceAll).List,
			func(l *appsv1.StatefulSetList) []appsv1.StatefulSet { return l.Items })},
		{"daemonsets", true, listed("daemonsets", apps.DaemonSets(metav1.NamespaceAll).List,
			func(l *appsv1.DaemonSetList) []appsv1.DaemonSet { return l.Items })},
		{"services", true, listed("services", core.Services(metav1.NamespaceAll).List,
			func(l *corev1.ServiceList) []corev1.Service { return l.Items })},
		{"persistentvolumeclaims", true, listed("persistentvolumeclaims", core.PersistentVolumeClaims(metav1.NamespaceAll).List,
			func(l *corev1.PersistentVolumeClaimList) []corev1.PersistentVolumeClaim { return l.Items })},
		{"pvs", false, listed("persistentvolumes", core.PersistentVolumes().List,
			func(l *corev1.PersistentVolumeList) []corev1.PersistentVolume { return l.Items })},
	}
	for _, cr := range kubeCustomResources {
		sets = append(sets, objectSet{cr.gvr.Resource, true, listed(cr.gvr.Resource, k.Dynamic.Resource(cr.gvr).Namespace(metav1.NamespaceAll).List,
			func(l *unstructured.UnstructuredList) []unstructured.Unstructured { return l.Items })})
	}
	return sets
}

// listed returns the function that lists the objects called what with list, and converts the items it keeps of them.
func listed[L any, T any](what string, list func(context.Context, metav1.ListOptions) (L, error), items func(L) []T) func(context.Context) ([]map[string]any, error) {
	return func(ctx context.Context) ([]map[string]any, error) {
		l, err := list(ctx, metav1.ListOptions{})
		if err != nil {
			return nil, fmt.Errorf("list %s: %w", what, err)
		}
		return toMaps(items(l))
	}
}

// eventsIn returns the events of the window w.
func eventsIn(events []corev1.Event, w Window) []corev1.Event {
	var inWindow []corev1.Event
	for _, e := range events {
		if w.Since == nil || !EventTime(e).Before(*w.Since) {
			inWindow = append(inWindow, e)
		}
	}
	return inWindow
}

// collectConfigMapNames lists the ConfigMaps by their metadata only, so that no data is ever read.
func (k KubeSource) collectConfigMapNames(ctx context.Context, a *Archive) {
	l, err := k.Metadata.Resource(configMapResource).Namespace(metav1.NamespaceAll).List(ctx, metav1.ListOptions{})
	if err != nil {
		a.Error("configmaps", fmt.Errorf("list configmaps: %w", err))
		return
	}
	byNamespace := map[string][]string{}
	for _, cm := range l.Items {
		byNamespace[cm.Namespace] = append(byNamespace[cm.Namespace], cm.Name)
	}
	for _, ns := range sortedKeys(byNamespace) {
		names := byNamespace[ns]
		sort.Strings(names)
		addJSON(a, kubernetesDir+ns+"/configmaps.json", names)
	}
}

func writeObjects(a *Archive, set objectSet, items []map[string]any) {
	if !set.namespaced {
		addJSON(a, kubernetesDir+set.file+".json", items)
		return
	}
	byNamespace := map[string][]map[string]any{}
	for _, item := range items {
		ns, _, _ := unstructured.NestedString(item, "metadata", "namespace")
		byNamespace[ns] = append(byNamespace[ns], item)
	}
	for _, ns := range sortedKeys(byNamespace) {
		addJSON(a, kubernetesDir+ns+"/"+set.file+".json", byNamespace[ns])
	}
}

func addJSON(a *Archive, name string, v any) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false)
	err := enc.Encode(v)
	if err == nil {
		err = a.Add(name, buf.Bytes())
	}
	if err != nil {
		a.Error(name, err)
	}
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// toMaps converts typed objects to generic maps with the noise and the secrets taken out.
func toMaps[T any](items []T) ([]map[string]any, error) {
	out := make([]map[string]any, 0, len(items))
	for i := range items {
		m, err := runtime.DefaultUnstructuredConverter.ToUnstructured(&items[i])
		if err != nil {
			return nil, fmt.Errorf("convert object: %w", err)
		}
		out = append(out, cleanObject(m))
	}
	return out, nil
}

// cleanObject drops what only adds noise or may carry a secret from an object: managed fields, the last applied
// configuration, the value of every environment entry named like a secret and any inline data.
func cleanObject(m map[string]any) map[string]any {
	unstructured.RemoveNestedField(m, "metadata", "managedFields")
	unstructured.RemoveNestedField(m, "metadata", "annotations", "kubectl.kubernetes.io/last-applied-configuration")
	redactInline(m)
	return m
}

func redactInline(v any) {
	switch x := v.(type) {
	case map[string]any:
		redactSecretValue(x)
		for key, child := range x {
			if (key == "data" || key == "stringData") && child != nil {
				x[key] = redactedField
				continue
			}
			redactInline(child)
		}
	case []any:
		for _, child := range x {
			redactInline(child)
		}
	}
}

// redactSecretValue redacts the value of an entry, such as an environment variable or an HTTP header, whose name is
// that of a secret.
func redactSecretValue(entry map[string]any) {
	if name, ok := entry["name"].(string); ok && (IsSecretKey(name) || isCookieHeader(name)) {
		if _, has := entry["value"]; has {
			entry["value"] = redactedField
		}
	}
}

func isCookieHeader(name string) bool {
	return strings.EqualFold(name, "Cookie") || strings.EqualFold(name, "Set-Cookie")
}

// EventTime is when an event last happened: the last observation of its series, else its last timestamp, else its
// event time, else its creation.
func EventTime(e corev1.Event) time.Time {
	switch {
	case e.Series != nil && !e.Series.LastObservedTime.IsZero():
		return e.Series.LastObservedTime.Time
	case !e.LastTimestamp.IsZero():
		return e.LastTimestamp.Time
	case !e.EventTime.IsZero():
		return e.EventTime.Time
	default:
		return e.CreationTimestamp.Time
	}
}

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

// addPodSummary writes the phase of every pod and the state of its containers, read from the pod objects.
func addPodSummary(a *Archive, items []map[string]any) {
	summaries := make([]podSummary, 0, len(items))
	for _, item := range items {
		var pod corev1.Pod
		if err := runtime.DefaultUnstructuredConverter.FromUnstructured(item, &pod); err != nil {
			a.Error("pods", fmt.Errorf("read pod: %w", err))
			continue
		}
		summaries = append(summaries, summarize(pod))
	}
	addJSON(a, kubernetesDir+"pods.json", summaries)
}

func summarize(pod corev1.Pod) podSummary {
	s := podSummary{Namespace: pod.Namespace, Name: pod.Name, Phase: pod.Status.Phase, Reason: pod.Status.Reason}
	for _, c := range append(append([]corev1.ContainerStatus{}, pod.Status.InitContainerStatuses...), pod.Status.ContainerStatuses...) {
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
	return s
}

// CollectLogs adds the current and previous log of every container within the window, the most recently active pods
// first so that the total cap keeps the newest logs. It skips the platform namespace unless includeILM is set, and
// the pods of nodes that are not ready.
func (k KubeSource) CollectLogs(ctx context.Context, a *Archive, w Window, includeILM bool) {
	l, err := k.Kube.CoreV1().Pods(metav1.NamespaceAll).List(ctx, metav1.ListOptions{})
	if err != nil {
		a.Error("logs", fmt.Errorf("list pods: %w", err))
		return
	}
	notReady := k.notReadyNodes(ctx, a, l.Items)
	var pods []corev1.Pod
	for _, pod := range l.Items {
		if (includeILM || pod.Namespace != platform.Namespace) && !notReady[pod.Spec.NodeName] {
			pods = append(pods, pod)
		}
	}
	sortByActivity(pods, time.Now())
	for _, pod := range pods {
		if !k.collectPodLogs(ctx, a, w, pod) {
			return
		}
	}
}

// sortByActivity sorts pods by when they were last active, the most recent first, and then by creation.
func sortByActivity(pods []corev1.Pod, now time.Time) {
	active := make(map[string]time.Time, len(pods))
	for _, pod := range pods {
		active[pod.Namespace+"/"+pod.Name] = lastActivity(pod, now)
	}
	sort.SliceStable(pods, func(i, j int) bool {
		ai, aj := active[pods[i].Namespace+"/"+pods[i].Name], active[pods[j].Namespace+"/"+pods[j].Name]
		if !ai.Equal(aj) {
			return ai.After(aj)
		}
		return pods[i].CreationTimestamp.After(pods[j].CreationTimestamp.Time)
	})
}

// collectPodLogs adds the logs of every container of pod, and the previous log of each that restarted. It returns
// false once ctx ends, recording that as an error.
func (k KubeSource) collectPodLogs(ctx context.Context, a *Archive, w Window, pod corev1.Pod) bool {
	restarts := map[string]int32{}
	for _, c := range append(append([]corev1.ContainerStatus{}, pod.Status.InitContainerStatuses...), pod.Status.ContainerStatuses...) {
		restarts[c.Name] = c.RestartCount
	}
	for _, c := range append(append([]corev1.Container{}, pod.Spec.InitContainers...), pod.Spec.Containers...) {
		if ctx.Err() != nil {
			a.Error("logs", ctx.Err())
			return false
		}
		k.collectLog(ctx, a, w, pod, c.Name, false)
		if restarts[c.Name] > 0 {
			k.collectLog(ctx, a, w, pod, c.Name, true)
		}
	}
	return true
}

// notReadyNodes returns the nodes of pods that are not ready or no longer exist, and records each as one error.
// When the nodes cannot be listed, none is skipped.
func (k KubeSource) notReadyNodes(ctx context.Context, a *Archive, pods []corev1.Pod) map[string]bool {
	l, err := k.Kube.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		a.Error("logs", fmt.Errorf("list nodes: %w", err))
		return nil
	}
	ready := map[string]bool{}
	for _, n := range l.Items {
		for _, c := range n.Status.Conditions {
			if c.Type == corev1.NodeReady && c.Status == corev1.ConditionTrue {
				ready[n.Name] = true
			}
		}
	}
	notReady := map[string]bool{}
	for _, pod := range pods {
		name := pod.Spec.NodeName
		if name == "" || ready[name] || notReady[name] {
			continue
		}
		notReady[name] = true
		a.Error("logs", fmt.Errorf("node %s is not ready; the logs of its pods are skipped", name))
	}
	return notReady
}

// lastActivity is when a pod last did anything: now if one of its containers runs, else when the last one
// finished.
func lastActivity(pod corev1.Pod, now time.Time) time.Time {
	last := pod.CreationTimestamp.Time
	for _, c := range append(append([]corev1.ContainerStatus{}, pod.Status.InitContainerStatuses...), pod.Status.ContainerStatuses...) {
		switch {
		case c.State.Running != nil:
			return now
		case c.State.Terminated != nil && c.State.Terminated.FinishedAt.After(last):
			last = c.State.Terminated.FinishedAt.Time
		case c.LastTerminationState.Terminated != nil && c.LastTerminationState.Terminated.FinishedAt.After(last):
			last = c.LastTerminationState.Terminated.FinishedAt.Time
		}
	}
	return last
}

func (k KubeSource) collectLog(ctx context.Context, a *Archive, w Window, pod corev1.Pod, container string, previous bool) {
	name := fmt.Sprintf("logs/%s/%s/%s.log", pod.Namespace, pod.Name, container)
	if previous {
		name = fmt.Sprintf("logs/%s/%s/%s.previous.log", pod.Namespace, pod.Name, container)
	}
	if a.cut {
		// The total cap was reached: the log is recorded as left out without being read.
		if err := a.AddLog(name, nil, w.Since, true); err != nil {
			a.Error(name, err)
		}
		return
	}
	opts := &corev1.PodLogOptions{Container: container, Previous: previous}
	if w.Since != nil {
		since := metav1.NewTime(*w.Since)
		opts.SinceTime = &since
	}
	tail, truncated, err := ReadLogTail(ctx, k.Kube, pod.Namespace, pod.Name, opts, MaxFileBytes+LogContextBytes)
	if err != nil {
		a.Error(name, err)
		return
	}
	if err := a.AddLog(name, tail, w.Since, truncated); err != nil {
		a.Error(name, err)
		return
	}
	slog.Debug("support log collected", "log", name, "bytes", len(tail), "truncated", truncated)
}

// ReadLogTail reads the log of a pod with opts and returns its last limit bytes, and whether it dropped any. The
// stream is stopped once it sends nothing for callTimeout, so that a slow but live log is read to its end.
func ReadLogTail(ctx context.Context, kube kubernetes.Interface, ns, pod string, opts *corev1.PodLogOptions, limit int) (
	tail []byte, truncated bool, err error,
) {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	idle := time.AfterFunc(callTimeout, func() { cancel(errLogIdle) })
	defer idle.Stop()
	stream, err := kube.CoreV1().Pods(ns).GetLogs(pod, opts).Stream(ctx)
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = stream.Close() }()
	tail, truncated, err = readTail(idleReader{r: stream, idle: idle}, limit)
	if err != nil {
		if cause := context.Cause(ctx); errors.Is(cause, errLogIdle) {
			err = cause
		}
		return nil, false, err
	}
	return tail, truncated, nil
}

// errLogIdle stops a log stream that sent nothing for callTimeout.
var errLogIdle = errors.New("the log stream sent nothing for too long")

// idleReader restarts the idle timer of a log stream whenever it reads data.
type idleReader struct {
	r    io.Reader
	idle *time.Timer
}

func (i idleReader) Read(p []byte) (int, error) {
	n, err := i.r.Read(p)
	if n > 0 {
		i.idle.Reset(callTimeout)
	}
	return n, err
}

// readTail reads r to its end and returns the last limit bytes of it, and whether it dropped any. It holds no more than
// limit bytes of the log at a time.
func readTail(r io.Reader, limit int) (tail []byte, truncated bool, err error) {
	t := logtail.New(limit)
	if _, err := io.Copy(t, r); err != nil {
		return nil, false, fmt.Errorf("read log: %w", err)
	}
	return t.Bytes(), t.Truncated(), nil
}
