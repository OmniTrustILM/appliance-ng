package support

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes"
	kubefake "k8s.io/client-go/kubernetes/fake"
	metadatafake "k8s.io/client-go/metadata/fake"
	"k8s.io/client-go/rest"
	clienttesting "k8s.io/client-go/testing"
)

func customObject(group, version, kind, namespace, name string, extra map[string]any) *unstructured.Unstructured {
	obj := map[string]any{
		"apiVersion": group + "/" + version,
		"kind":       kind,
		"metadata": map[string]any{
			"name": name, "namespace": namespace,
			"managedFields": []any{map[string]any{"manager": "kubectl"}},
		},
	}
	for k, v := range extra {
		obj[k] = v
	}
	return &unstructured.Unstructured{Object: obj}
}

func configMapMeta(namespace, name string) *metav1.PartialObjectMetadata {
	return &metav1.PartialObjectMetadata{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "ConfigMap"},
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
	}
}

func newSource(typed []runtime.Object, custom []runtime.Object, meta ...runtime.Object) (KubeSource, *kubefake.Clientset) {
	cs := kubefake.NewSimpleClientset(typed...)
	listKinds := map[schema.GroupVersionResource]string{}
	for _, r := range kubeCustomResources {
		listKinds[r.gvr] = r.kind + "List"
	}
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), listKinds, custom...)
	scheme := runtime.NewScheme()
	_ = metav1.AddMetaToScheme(scheme)
	return KubeSource{Kube: cs, Dynamic: dyn, Metadata: metadatafake.NewSimpleMetadataClient(scheme, meta...)}, cs
}

func runKube(t *testing.T, k KubeSource, w Window, includeILM bool, totalCap int64) (map[string]string, Manifest) {
	t.Helper()
	var buf bytes.Buffer
	a := NewArchive(&buf, "bundle", NewScrubber(nil))
	k.CollectObjects(context.Background(), a, w)
	if totalCap > 0 {
		a.maxTotal = a.total + totalCap
	}
	k.CollectLogs(context.Background(), a, w, includeILM)
	if err := a.Close(Manifest{}); err != nil {
		t.Fatal(err)
	}
	return readArchive(t, buf.Bytes())
}

func testPod(namespace, name string, created time.Time, statuses ...corev1.ContainerStatus) *corev1.Pod {
	var containers []corev1.Container
	for _, s := range statuses {
		containers = append(containers, corev1.Container{Name: s.Name})
	}
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: namespace, Name: name, CreationTimestamp: metav1.NewTime(created),
			ManagedFields: []metav1.ManagedFieldsEntry{{Manager: "kubelet"}},
		},
		Spec:   corev1.PodSpec{Containers: containers},
		Status: corev1.PodStatus{Phase: corev1.PodRunning, ContainerStatuses: statuses},
	}
}

func running(name string) corev1.ContainerStatus {
	return corev1.ContainerStatus{Name: name, Ready: true, State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}}
}

func finished(name string, at time.Time) corev1.ContainerStatus {
	return corev1.ContainerStatus{Name: name, State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{
		Reason: "Completed", FinishedAt: metav1.NewTime(at),
	}}}
}

func TestKubeCollectsObjectsAndLogs(t *testing.T) {
	now := time.Now()
	k, _ := newSource([]runtime.Object{
		testPod("ilm", "core-1", now, running("core")),
		&corev1.Event{ObjectMeta: metav1.ObjectMeta{Namespace: "ilm", Name: "ev", CreationTimestamp: metav1.NewTime(now)}, Message: "scheduled"},
		&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: "ilm", Name: "core"}},
		&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-1"}},
	}, []runtime.Object{
		customObject("otilm.com", "v1alpha1", "Platform", "ilm", "ilm", nil),
	})
	files, m := runKube(t, k, Window{Name: "all"}, true, 0)
	for _, name := range []string{
		"bundle/kubernetes/nodes.json", "bundle/kubernetes/pods.json", "bundle/kubernetes/ilm/pods.json",
		"bundle/kubernetes/ilm/events.json", "bundle/kubernetes/ilm/deployments.json",
		"bundle/kubernetes/ilm/platforms.json", "bundle/logs/ilm/core-1/core.log",
	} {
		if _, ok := files[name]; !ok {
			t.Errorf("%s is not in the archive; have %v", name, keys(files))
		}
	}
	for name, body := range files {
		if strings.Contains(body, "managedFields") {
			t.Errorf("%s keeps managedFields", name)
		}
	}
	if files["bundle/logs/ilm/core-1/core.log"] != "fake logs" {
		t.Errorf("log = %q", files["bundle/logs/ilm/core-1/core.log"])
	}
	if len(m.Errors) != 0 {
		t.Errorf("errors: %v", m.Errors)
	}
	var summary []podSummary
	if err := json.Unmarshal([]byte(files["bundle/kubernetes/pods.json"]), &summary); err != nil || len(summary) != 1 || summary[0].Name != "core-1" {
		t.Errorf("pod summary = %s (%v)", files["bundle/kubernetes/pods.json"], err)
	}
}

func keys(m map[string]string) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	return out
}

func TestKubeSkipsILMLogs(t *testing.T) {
	now := time.Now()
	k, _ := newSource([]runtime.Object{
		testPod("ilm", "core-1", now, running("core")),
		testPod("cert-manager", "cm-1", now, running("cm")),
	}, nil)
	files, _ := runKube(t, k, Window{Name: "all"}, false, 0)
	for name := range files {
		if strings.HasPrefix(name, "bundle/logs/ilm/") {
			t.Errorf("found %s", name)
		}
	}
	if _, ok := files["bundle/logs/cert-manager/cm-1/cm.log"]; !ok {
		t.Error("log of another namespace is missing")
	}
	if _, ok := files["bundle/kubernetes/ilm/pods.json"]; !ok {
		t.Error("objects of ilm are missing")
	}
}

func TestKubeNeverReadsSecrets(t *testing.T) {
	k, cs := newSource([]runtime.Object{
		testPod("ilm", "core-1", time.Now(), running("core")),
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "ilm", Name: "s"}, Data: map[string][]byte{"k": []byte("v")}},
		&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "ilm", Name: "c"}, Data: map[string]string{"k": "v"}},
	}, nil, configMapMeta("ilm", "c"))
	cs.PrependReactor("*", "*", func(a clienttesting.Action) (bool, runtime.Object, error) {
		r := a.GetResource().Resource
		if r == "secrets" || r == "configmaps" {
			t.Errorf("forbidden %s %s", a.GetVerb(), r)
		}
		return false, nil, nil
	})
	files, _ := runKube(t, k, Window{Name: "all"}, true, 0)
	if _, ok := files["bundle/kubernetes/ilm/configmaps.json"]; !ok {
		t.Error("configmap names were not collected")
	}
	for name, body := range files {
		if strings.Contains(name, "secrets") || strings.Contains(body, `"v"`) {
			t.Errorf("%s holds secret or configmap data", name)
		}
	}
}

func TestKubeConfigMapNamesOnly(t *testing.T) {
	k, _ := newSource(nil, nil, configMapMeta("ilm", "a"), configMapMeta("ilm", "b"), configMapMeta("kube-system", "c"))
	files, _ := runKube(t, k, Window{Name: "all"}, true, 0)
	var names []string
	if err := json.Unmarshal([]byte(files["bundle/kubernetes/ilm/configmaps.json"]), &names); err != nil {
		t.Fatalf("%v: %s", err, files["bundle/kubernetes/ilm/configmaps.json"])
	}
	if len(names) != 2 || names[0] != "a" || names[1] != "b" {
		t.Errorf("names = %v", names)
	}
	if strings.Contains(files["bundle/kubernetes/ilm/configmaps.json"], "metadata") {
		t.Error("configmaps.json holds more than names")
	}
}

func TestKubeRedactsEnvAndInlineData(t *testing.T) {
	pod := testPod("ilm", "core-1", time.Now(), running("core"))
	pod.Spec.Containers[0].Env = []corev1.EnvVar{
		{Name: "X_PASSWORD", Value: "hunter2hunter2"}, {Name: "PGPASSWORD", Value: "hunter3hunter3"},
		{Name: "RABBITMQ_DEFAULT_PASS", Value: "hunter4hunter4"}, {Name: "LOG_LEVEL", Value: "debug"},
	}
	k, _ := newSource([]runtime.Object{pod}, []runtime.Object{
		customObject("otilm.com", "v1alpha1", "Connector", "ilm", "c", map[string]any{
			"stringData": map[string]any{"pin": "123456789"}, "data": map[string]any{"k": "dmFsdWU="},
		}),
	})
	files, _ := runKube(t, k, Window{Name: "all"}, true, 0)
	pods := files["bundle/kubernetes/ilm/pods.json"]
	if strings.Contains(pods, "hunter") || !strings.Contains(pods, "debug") {
		t.Errorf("env handling wrong: %s", pods)
	}
	conn := files["bundle/kubernetes/ilm/connectors.json"]
	if strings.Contains(conn, "123456789") || strings.Contains(conn, "dmFsdWU=") || !strings.Contains(conn, redacted) {
		t.Errorf("inline data not redacted: %s", conn)
	}
}

func TestReadTailKeepsNewest(t *testing.T) {
	var in bytes.Buffer
	in.WriteString("first line\n")
	in.WriteString(strings.Repeat("x", 11<<20))
	in.WriteString("\nlast line\n")
	tail, truncated, err := readTail(&in, MaxFileBytes)
	if err != nil {
		t.Fatal(err)
	}
	if !truncated || len(tail) != MaxFileBytes {
		t.Fatalf("truncated=%v len=%d", truncated, len(tail))
	}
	if !bytes.HasSuffix(tail, []byte("last line\n")) || bytes.Contains(tail, []byte("first line")) {
		t.Error("tail does not keep the newest bytes")
	}
	short, truncated, err := readTail(strings.NewReader("abc"), 10)
	if err != nil || truncated || string(short) != "abc" {
		t.Errorf("short = %q %v %v", short, truncated, err)
	}
}

func TestKubeLogsUseSinceTimeNoLimit(t *testing.T) {
	k, cs := newSource([]runtime.Object{testPod("ilm", "core-1", time.Now(), running("core"))}, nil)
	var opts []*corev1.PodLogOptions
	cs.PrependReactor("get", "pods", func(a clienttesting.Action) (bool, runtime.Object, error) {
		if a.GetSubresource() == "log" {
			opts = append(opts, a.(clienttesting.GenericAction).GetValue().(*corev1.PodLogOptions))
		}
		return false, nil, nil
	})
	w, err := ParseWindow("1h", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	runKube(t, k, w, true, 0)
	if len(opts) != 1 {
		t.Fatalf("%d log requests", len(opts))
	}
	if opts[0].LimitBytes != nil || opts[0].SinceTime == nil || !opts[0].SinceTime.Time.Equal(*w.Since) {
		t.Errorf("options = %+v", opts[0])
	}
}

func TestKubeLogsNewestFirst(t *testing.T) {
	now := time.Now()
	k, cs := newSource([]runtime.Object{
		testPod("a", "oldest", now.Add(-time.Hour), finished("c", now.Add(-48*time.Hour))),
		testPod("a", "newest", now.Add(-2*time.Hour), running("c")),
		testPod("a", "middle", now.Add(-3*time.Hour), finished("c", now.Add(-time.Hour))),
	}, nil)
	var mu sync.Mutex
	var order []string
	cs.PrependReactor("get", "pods", func(a clienttesting.Action) (bool, runtime.Object, error) {
		if a.GetSubresource() == "log" {
			mu.Lock()
			order = append(order, a.(clienttesting.GenericAction).GetValue().(*corev1.PodLogOptions).Container)
			mu.Unlock()
		}
		return false, nil, nil
	})
	files, m := runKube(t, k, Window{Name: "all"}, true, int64(len("fake logs"))+1)
	if _, ok := files["bundle/logs/a/newest/c.log"]; !ok {
		t.Errorf("newest log was not kept: %v", keys(files))
	}
	if _, ok := files["bundle/logs/a/oldest/c.log"]; ok {
		t.Error("oldest log was kept")
	}
	if !m.TotalCut {
		t.Error("total cut not recorded")
	}
	// Once the total cap is reached, the logs left are recorded as cut without being read.
	if len(order) != 2 {
		t.Errorf("requests = %v", order)
	}
	var oldest *FileRecord
	for i := range m.Files {
		if m.Files[i].Name == "logs/a/oldest/c.log" {
			oldest = &m.Files[i]
		}
	}
	if oldest == nil || !oldest.Truncated || oldest.SizeBytes != 0 {
		t.Errorf("the manifest records the log left out as %+v", oldest)
	}
}

func TestParseWindow(t *testing.T) {
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	for name, since := range map[string]*time.Time{
		"1h": ptr(now.Add(-time.Hour)), "6h": ptr(now.Add(-6 * time.Hour)), "24h": ptr(now.Add(-24 * time.Hour)), "all": nil,
	} {
		w, err := ParseWindow(name, now)
		if err != nil || w.Name != name {
			t.Fatalf("%s: %+v %v", name, w, err)
		}
		if (since == nil) != (w.Since == nil) || (since != nil && !since.Equal(*w.Since)) {
			t.Errorf("%s: since = %v", name, w.Since)
		}
	}
	if _, err := ParseWindow("2d", now); !errors.Is(err, ErrBadWindow) {
		t.Errorf("err = %v", err)
	}
}

func ptr[T any](v T) *T { return &v }

func TestKubeListErrorRecorded(t *testing.T) {
	k, cs := newSource([]runtime.Object{
		testPod("ilm", "core-1", time.Now(), running("core")),
		&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: "ilm", Name: "core"}},
	}, nil)
	cs.PrependReactor("list", "deployments", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("boom")
	})
	files, m := runKube(t, k, Window{Name: "all"}, true, 0)
	if len(m.Errors) != 1 || !strings.Contains(m.Errors[0], "deployments") || !strings.Contains(m.Errors[0], "boom") {
		t.Errorf("errors = %v", m.Errors)
	}
	if _, ok := files["bundle/kubernetes/ilm/pods.json"]; !ok {
		t.Error("the rest was not collected")
	}
}

func TestKubeEventsFollowWindow(t *testing.T) {
	now := time.Now()
	k, _ := newSource([]runtime.Object{
		&corev1.Event{ObjectMeta: metav1.ObjectMeta{Namespace: "ilm", Name: "old", CreationTimestamp: metav1.NewTime(now.Add(-5 * time.Hour))}},
		&corev1.Event{ObjectMeta: metav1.ObjectMeta{Namespace: "ilm", Name: "new", CreationTimestamp: metav1.NewTime(now)}},
		&corev1.Event{ObjectMeta: metav1.ObjectMeta{Namespace: "ilm", Name: "recurring", CreationTimestamp: metav1.NewTime(now.Add(-5 * time.Hour))},
			Series: &corev1.EventSeries{Count: 9, LastObservedTime: metav1.NewMicroTime(now)}},
	}, nil)
	w, _ := ParseWindow("1h", now)
	files, _ := runKube(t, k, w, true, 0)
	ev := files["bundle/kubernetes/ilm/events.json"]
	if !strings.Contains(ev, `"new"`) || !strings.Contains(ev, `"recurring"`) || strings.Contains(ev, `"old"`) {
		t.Errorf("events = %s", ev)
	}
}

func node(name string, ready corev1.ConditionStatus) *corev1.Node {
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Status:     corev1.NodeStatus{Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: ready}}},
	}
}

func onNode(pod *corev1.Pod, name string) *corev1.Pod {
	pod.Spec.NodeName = name
	return pod
}

func TestKubeSkipsLogsOfPodsOnNodesThatAreNotReady(t *testing.T) {
	now := time.Now()
	k, cs := newSource([]runtime.Object{
		node("node-1", corev1.ConditionTrue), node("node-2", corev1.ConditionUnknown),
		onNode(testPod("a", "up", now, running("c")), "node-1"),
		onNode(testPod("a", "down-1", now, running("c")), "node-2"),
		onNode(testPod("a", "down-2", now, running("c")), "node-2"),
	}, nil)
	var mu sync.Mutex
	requests := 0
	cs.PrependReactor("get", "pods", func(a clienttesting.Action) (bool, runtime.Object, error) {
		if a.GetSubresource() == "log" {
			mu.Lock()
			requests++
			mu.Unlock()
		}
		return false, nil, nil
	})
	files, m := runKube(t, k, Window{Name: "all"}, true, 0)
	if requests != 1 {
		t.Errorf("%d log requests, want one, for the pod on the ready node", requests)
	}
	if _, ok := files["bundle/logs/a/up/c.log"]; !ok {
		t.Errorf("log of the pod on the ready node is missing: %v", keys(files))
	}
	var nodeErrors []string
	for _, e := range m.Errors {
		if strings.Contains(e, "node-2") {
			nodeErrors = append(nodeErrors, e)
		}
	}
	if len(nodeErrors) != 1 || !strings.Contains(nodeErrors[0], "not ready") {
		t.Errorf("errors %v, want one error naming the node that is not ready", m.Errors)
	}
}

func TestKubeLogStreamIsBounded(t *testing.T) {
	old := callTimeout
	callTimeout = 50 * time.Millisecond
	t.Cleanup(func() { callTimeout = old })
	pods := &corev1.PodList{Items: []corev1.Pod{*testPod("a", "stuck", time.Now(), running("c"))}}
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/pods":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(pods)
		case "/api/v1/nodes":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(&corev1.NodeList{})
		case "/api/v1/namespaces/a/pods/stuck/log":
			w.WriteHeader(http.StatusOK)
			w.(http.Flusher).Flush()
			select {
			case <-r.Context().Done():
			case <-release:
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	defer close(release)
	kube, err := kubernetes.NewForConfig(&rest.Config{Host: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	a := NewArchive(&buf, "bundle", NewScrubber(nil))
	done := make(chan struct{})
	go func() {
		KubeSource{Kube: kube}.CollectLogs(context.Background(), a, Window{Name: "all"}, true)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("a log stream that never ends held the bundle")
	}
	if err := a.Close(Manifest{}); err != nil {
		t.Fatal(err)
	}
	_, m := readArchive(t, buf.Bytes())
	if len(m.Errors) != 1 || !strings.Contains(m.Errors[0], "logs/a/stuck/c.log") {
		t.Errorf("errors %v, want the stuck log recorded", m.Errors)
	}
}

// logServer serves one pod whose log handler writes the log.
func logServer(t *testing.T, log http.HandlerFunc) kubernetes.Interface {
	t.Helper()
	pods := &corev1.PodList{Items: []corev1.Pod{*testPod("a", "p", time.Now(), running("c"))}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/pods":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(pods)
		case "/api/v1/nodes":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(&corev1.NodeList{})
		case "/api/v1/namespaces/a/pods/p/log":
			log(w, r)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	kube, err := kubernetes.NewForConfig(&rest.Config{Host: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	return kube
}

func collectServedLogs(t *testing.T, kube kubernetes.Interface) (map[string]string, Manifest) {
	t.Helper()
	var buf bytes.Buffer
	a := NewArchive(&buf, "bundle", NewScrubber(nil))
	KubeSource{Kube: kube}.CollectLogs(context.Background(), a, Window{Name: "all"}, true)
	if err := a.Close(Manifest{}); err != nil {
		t.Fatal(err)
	}
	return readArchive(t, buf.Bytes())
}

func TestKubeLogStreamTimesOutOnlyWhenIdle(t *testing.T) {
	old := callTimeout
	callTimeout = 100 * time.Millisecond
	t.Cleanup(func() { callTimeout = old })
	kube := logServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		for i := range 20 {
			_, _ = fmt.Fprintf(w, "line %d\n", i)
			w.(http.Flusher).Flush()
			select {
			case <-r.Context().Done():
				return
			case <-time.After(20 * time.Millisecond):
			}
		}
	})
	files, m := collectServedLogs(t, kube)
	got := files["bundle/logs/a/p/c.log"]
	for i := range 20 {
		if !strings.Contains(got, fmt.Sprintf("line %d\n", i)) {
			t.Fatalf("log = %q, errors %v; want every line of a slow but live stream", got, m.Errors)
		}
	}
}

func TestKubeLogOfOneCutLineIsDropped(t *testing.T) {
	for name, tail := range map[string]string{
		"no newline": "SECRETTAIL", "final newline": "SECRETTAI\n",
		"sequence items": "\n- SECRETTAIL\n  SECRETTAIL\n- SECRETTAIL\nnext: kept\n",
		"comment first":  "\n# comment\n\n- SECRETTAIL\nnext: kept\n",
	} {
		t.Run(name, func(t *testing.T) {
			kube := logServer(t, func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write(bytes.Repeat([]byte("y"), 2*MaxFileBytes))
				_, _ = w.Write([]byte(tail))
			})
			files, m := collectServedLogs(t, kube)
			if got := files["bundle/logs/a/p/c.log"]; strings.Contains(got, "SECRETTAI") {
				t.Errorf("the log keeps %d bytes of a line whose start was cut", len(got))
			}
			if rec := record(t, m, "logs/a/p/c.log"); !rec.Truncated {
				t.Error("the log is not marked truncated")
			}
		})
	}
}

func TestKubeRedactsProbeHeaders(t *testing.T) {
	pod := testPod("ilm", "core-1", time.Now(), running("core"))
	pod.Spec.Containers[0].LivenessProbe = &corev1.Probe{ProbeHandler: corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{
		Path: "/health", HTTPHeaders: []corev1.HTTPHeader{
			{Name: "Authorization", Value: "Basic dXNlcjpwYXNz"}, {Name: "Cookie", Value: "sid=probe-cookie-value"},
			{Name: "Accept", Value: "application/json"},
		},
	}}}
	k, _ := newSource([]runtime.Object{pod}, nil)
	files, _ := runKube(t, k, Window{Name: "all"}, true, 0)
	pods := files["bundle/kubernetes/ilm/pods.json"]
	if strings.Contains(pods, "dXNlcjpwYXNz") || strings.Contains(pods, "probe-cookie-value") || !strings.Contains(pods, "application/json") {
		t.Errorf("probe headers handled wrong: %s", pods)
	}
}

// arrayAcrossTheCut is a log whose newest MaxFileBytes start inside an unindented JSON array, its key before the cut.
func arrayAcrossTheCut() []byte {
	var log bytes.Buffer
	log.WriteString(strings.Repeat(strings.Repeat("y", 99)+"\n", 2000))
	log.WriteString("{\"credentials\": [\n")
	log.WriteString(strings.Repeat("\"ARRAYSECRET\",\n", 20000))
	log.WriteString("\"LAST\"],\n\"user\": \"admin\"}\n")
	log.WriteString(strings.Repeat(strings.Repeat("z", 99)+"\n", MaxFileBytes/100-1000))
	return log.Bytes()
}

func TestKubeLogCutInsideAnArrayKeepsNoneOfIt(t *testing.T) {
	log := arrayAcrossTheCut()
	kube := logServer(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(log)
	})
	files, _ := collectServedLogs(t, kube)
	if got := files["bundle/logs/a/p/c.log"]; strings.Contains(got, "ARRAYSECRET") || len(got) > MaxFileBytes {
		t.Errorf("the log keeps an item of an array whose key was cut away (%d bytes)", len(got))
	}
}

func TestReadLogTailPassesOptions(t *testing.T) {
	var query string
	kube := logServer(t, func(w http.ResponseWriter, r *http.Request) {
		query = r.URL.RawQuery
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("one\ntwo\nthree\n"))
	})
	tail, truncated, err := ReadLogTail(context.Background(), kube, "a", "p", &corev1.PodLogOptions{Container: "c", Previous: true}, 6)
	if err != nil {
		t.Fatal(err)
	}
	if string(tail) != "three\n" || !truncated {
		t.Errorf("tail = %q, truncated %v", tail, truncated)
	}
	if !strings.Contains(query, "container=c") || !strings.Contains(query, "previous=true") {
		t.Errorf("query = %q", query)
	}
	if _, _, err := ReadLogTail(context.Background(), kube, "a", "missing", &corev1.PodLogOptions{}, 6); err == nil {
		t.Error("the log of a missing pod was read")
	}
}
