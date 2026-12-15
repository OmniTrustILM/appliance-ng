package logship

import (
	"bufio"
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	kubefake "k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/OmniTrustILM/appliance-ng/api/v1alpha1"
)

// roundTrip answers a request with a function.
type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// metricsBy answers each node address with its exposition, and fails for the others.
func metricsBy(bodies map[string]string) *http.Client {
	return &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		host, _, _ := net.SplitHostPort(r.URL.Host)
		body, ok := bodies[host]
		if !ok {
			return nil, syscall.ECONNREFUSED
		}
		status := http.StatusOK
		if body == "500" {
			status = http.StatusInternalServerError
		}
		return &http.Response{StatusCode: status, Status: http.StatusText(status), Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
}

func node(name, ip string) *corev1.Node {
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Status:     corev1.NodeStatus{Addresses: []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: ip}}},
	}
}

// siem is the destination of shippingAppliance.
var siem = v1alpha1.LogDestination{Name: "siem", Protocol: v1alpha1.LogProtocolSyslog, Endpoint: "siem:6514"}

func shippingAppliance() *v1alpha1.Appliance {
	return &v1alpha1.Appliance{
		ObjectMeta: metav1.ObjectMeta{Name: v1alpha1.ApplianceName},
		Spec:       v1alpha1.ApplianceSpec{Logging: &v1alpha1.LoggingSpec{Destinations: []v1alpha1.LogDestination{siem}}},
	}
}

func exposition(sent, failed, dropped, queued int) string {
	id := `exporter="` + ExporterID(siem) + `"`
	return strings.Join([]string{
		"# HELP otelcol_exporter_sent_log_records Number of log records sent.",
		"# TYPE otelcol_exporter_sent_log_records counter",
		"otelcol_exporter_sent_log_records{" + id + `,otel_scope_name="x"} ` + strconv.Itoa(sent),
		"otelcol_exporter_send_failed_log_records_total{" + id + "} " + strconv.Itoa(failed),
		"otelcol_exporter_enqueue_failed_log_records{" + id + "} " + strconv.Itoa(dropped),
		"otelcol_exporter_queue_size{" + id + `,data_type="logs"} ` + strconv.Itoa(queued),
		"otelcol_exporter_queue_capacity{" + id + "} 5e+08",
		"otelcol_process_uptime 12",
		`otelcol_exporter_sent_log_records{exporter="otlp_http/other"} 9`,
	}, "\n")
}

func newMonitor(t *testing.T, objs []client.Object, bodies map[string]string) (*Monitor, *time.Time) {
	t.Helper()
	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)
	_ = v1alpha1.AddToScheme(scheme)
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	m := &Monitor{
		Reader: fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).Build(),
		Kube:   kubefake.NewSimpleClientset(),
		HTTP:   metricsBy(bodies), Log: slog.New(slog.DiscardHandler),
		Now: func() time.Time { return now }, Interval: time.Second,
	}
	return m, &now
}

func TestMonitorStates(t *testing.T) {
	bodies := map[string]string{"10.0.0.1": exposition(0, 0, 0, 0)}
	m, now := newMonitor(t, []client.Object{shippingAppliance(), node("a", "10.0.0.1"), node("b", "10.0.0.2")}, bodies)
	ctx := context.Background()

	m.Scrape(ctx)
	if st := m.Status("siem"); st.State != StatePending || st.Nodes != 2 || st.NodesReporting != 1 {
		t.Fatalf("first scrape %+v, want pending with one of two nodes reporting", st)
	}
	bodies["10.0.0.1"] = exposition(5, 0, 0, 100)
	*now = now.Add(time.Minute)
	m.Scrape(ctx)
	if st := m.Status("siem"); st.State != StateDelivering || !st.LastDelivered.Equal(*now) || st.QueuedBytes != 100 {
		t.Fatalf("after sending %+v, want delivering", st)
	}
	bodies["10.0.0.1"] = exposition(5, 3, 7, 4000)
	m.Scrape(ctx)
	st := m.Status("siem")
	if st.State != StateFailing || st.Dropped != 7 || st.QueuedBytes != 4000 {
		t.Fatalf("after failures %+v, want failing with drops", st)
	}
	// Nothing either way keeps failing; a restarted collector whose counters start over delivers again.
	m.Scrape(ctx)
	if m.Status("siem").State != StateFailing {
		t.Fatal("an idle scrape ends the failure")
	}
	bodies["10.0.0.1"] = exposition(1, 0, 0, 0)
	m.Scrape(ctx)
	if st := m.Status("siem"); st.State != StateDelivering {
		t.Fatalf("after a collector restart %+v, want delivering", st)
	}
	if st := m.Status("unknown"); st.State != StatePending {
		t.Fatalf("an unknown destination %+v", st)
	}
	bodies["10.0.0.1"] = "500"
	m.Scrape(ctx)
	if st := m.Status("siem"); st.NodesReporting != 0 {
		t.Fatalf("a failing metrics endpoint %+v", st)
	}
}

func TestMonitorWithoutDestinations(t *testing.T) {
	m, _ := newMonitor(t, []client.Object{node("a", "10.0.0.1")}, map[string]string{"10.0.0.1": exposition(1, 0, 0, 0)})
	m.Scrape(context.Background())
	if st := m.Status("siem"); st.State != StatePending || st.Nodes != 0 {
		t.Fatalf("status %+v, want nothing known", st)
	}
}

func TestMonitorRunStops(t *testing.T) {
	m, _ := newMonitor(t, nil, nil)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := m.Run(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestSendTest(t *testing.T) {
	bodies := map[string]string{"10.0.0.1": exposition(5, 0, 0, 0)}
	m, _ := newMonitor(t, []client.Object{shippingAppliance(), node("a", "10.0.0.1")}, bodies)
	ctx := context.Background()

	dialed := false
	m.Dial = func(context.Context, string, string) (net.Conn, error) {
		dialed = true
		return nil, io.ErrUnexpectedEOF
	}
	if err := m.SendTest(ctx, siem); err != ErrCollectorNotReady || dialed {
		t.Fatalf("before a scrape: %v, dialed %v", err, dialed)
	}

	m.Scrape(ctx)
	m.Dial = func(context.Context, string, string) (net.Conn, error) { return nil, syscall.ECONNREFUSED }
	if err := m.SendTest(ctx, siem); err != ErrCollectorNotReady {
		t.Fatalf("refused: %v", err)
	}
	m.Dial = func(context.Context, string, string) (net.Conn, error) { return nil, io.ErrUnexpectedEOF }
	if err := m.SendTest(ctx, siem); err == nil || err == ErrCollectorNotReady {
		t.Fatalf("other dial failure: %v", err)
	}

	server, peer := net.Pipe()
	got := make(chan string, 1)
	go func() {
		line, _ := bufio.NewReader(peer).ReadString('\n')
		got <- line
		_ = peer.Close()
	}()
	var addr string
	m.Dial = func(_ context.Context, _, a string) (net.Conn, error) { addr = a; return server, nil }
	if err := m.SendTest(ctx, siem); err != nil {
		t.Fatal(err)
	}
	if line := <-got; !strings.Contains(line, `"appliance.test":"siem"`) || addr != "127.0.0.1:5170" {
		t.Fatalf("sent %q to %s", line, addr)
	}
	if st := m.Status("siem"); st.TestSent.IsZero() || st.TestDelivered {
		t.Fatalf("before the next scrape %+v, want testing", st)
	}
	bodies["10.0.0.1"] = exposition(6, 0, 0, 0)
	m.Scrape(ctx)
	if st := m.Status("siem"); !st.TestDelivered {
		t.Fatalf("after the next scrape %+v, want the test delivered", st)
	}
}

// scrape is one scrape's counters of an exporter by node.
func scrape(id string, byNode map[string]counters) map[string]map[string]counters {
	out := map[string]map[string]counters{}
	for node, c := range byNode {
		out[node] = map[string]counters{id: c}
	}
	return out
}

func TestMonitorStartsOverWhenTheDestinationChanges(t *testing.T) {
	m, now := newMonitor(t, nil, nil)
	nodes := []string{"a"}
	m.update([]v1alpha1.LogDestination{siem}, nodes, scrape(ExporterID(siem), map[string]counters{"a": {sent: 5, dropped: 2}}), nil)
	if st := m.Status("siem"); st.State != StateDelivering || st.Dropped != 2 {
		t.Fatalf("before the change %+v, want delivering", st)
	}
	moved := siem
	moved.Endpoint = "other:6514"
	*now = now.Add(time.Minute)
	m.update([]v1alpha1.LogDestination{moved}, nodes, scrape(ExporterID(moved), map[string]counters{"a": {}}), nil)
	if st := m.Status("siem"); st.State != StatePending || st.Dropped != 0 || !st.LastDelivered.IsZero() {
		t.Fatalf("after an endpoint change %+v, want the old server's state gone", st)
	}
}

func TestMonitorKeepsTheCountersOfExistingNodes(t *testing.T) {
	m, _ := newMonitor(t, nil, nil)
	id := ExporterID(siem)
	dests := []v1alpha1.LogDestination{siem}
	m.update(dests, []string{"a", "b"}, scrape(id, map[string]counters{"a": {sent: 1, dropped: 2}, "b": {sent: 1, dropped: 3}}), nil)
	m.update(dests, []string{"a", "b"}, scrape(id, map[string]counters{"a": {sent: 1, dropped: 2}}), nil)
	if st := m.Status("siem"); st.Dropped != 5 || st.Nodes != 2 || st.NodesReporting != 1 {
		t.Fatalf("with node b unreached %+v, want its counters kept", st)
	}
	m.update(dests, []string{"a"}, scrape(id, map[string]counters{"a": {sent: 1, dropped: 2}}), nil)
	if st := m.Status("siem"); st.Dropped != 2 || st.Nodes != 1 {
		t.Fatalf("with node b gone %+v, want its counters dropped", st)
	}
}

func TestMonitorFailsWhenOneNodeFails(t *testing.T) {
	m, now := newMonitor(t, nil, nil)
	id := ExporterID(siem)
	dests, nodes := []v1alpha1.LogDestination{siem}, []string{"a", "b"}
	m.update(dests, nodes, scrape(id, map[string]counters{"a": {}, "b": {}}), nil)
	*now = now.Add(time.Minute)
	errs := map[string]map[string]string{"a": {id: "dial tcp: connection refused"}, "b": {id: "an old error"}}
	m.update(dests, nodes, scrape(id, map[string]counters{"a": {}, "b": {sent: 5}}), errs)
	st := m.Status("siem")
	if st.State != StateFailing || st.Error != "dial tcp: connection refused" || !st.LastDelivered.Equal(*now) {
		t.Fatalf("node a erring while b delivers %+v, want failing with a's error", st)
	}
	*now = now.Add(time.Minute)
	m.update(dests, nodes, scrape(id, map[string]counters{"a": {sendFailed: 1}, "b": {sent: 9}}), nil)
	if st := m.Status("siem"); st.State != StateFailing || st.Error != "dial tcp: connection refused" || !st.LastDelivered.Equal(*now) {
		t.Fatalf("node a's failed counter rising while b delivers %+v, want failing", st)
	}
	m.update(dests, nodes, scrape(id, map[string]counters{"a": {sent: 1, sendFailed: 1}, "b": {sent: 9}}), nil)
	if st := m.Status("siem"); st.State != StateDelivering {
		t.Fatalf("both nodes well %+v, want delivering", st)
	}
}

func TestSendTestNeedsEveryCollectorReady(t *testing.T) {
	m, _ := newMonitor(t, nil, nil)
	dialed := 0
	m.Dial = func(context.Context, string, string) (net.Conn, error) { dialed++; return nil, syscall.ECONNREFUSED }
	ctx := context.Background()
	id := ExporterID(siem)
	dests := []v1alpha1.LogDestination{siem}

	partial := scrape(id, map[string]counters{"a": {}})
	partial["b"] = map[string]counters{"syslog/siem-00000000": {}}
	m.update(dests, []string{"a", "b"}, partial, nil)
	if err := m.SendTest(ctx, siem); err != ErrCollectorNotReady || dialed != 0 {
		t.Fatalf("with node b on an older config: %v, dialed %d", err, dialed)
	}
	m.update(dests, []string{"a", "b", "c"}, scrape(id, map[string]counters{"a": {}, "b": {}}), nil)
	moved := siem
	moved.Endpoint = "other:6514"
	if err := m.SendTest(ctx, moved); err != ErrCollectorNotReady || dialed != 0 {
		t.Fatalf("for a destination changed since the scrape: %v, dialed %d", err, dialed)
	}
	if err := m.SendTest(ctx, siem); err != ErrCollectorNotReady || dialed != 1 {
		t.Fatalf("with every reached node ready: %v, dialed %d, want the collector dialed", err, dialed)
	}
	m.update(dests, []string{"a"}, nil, nil)
	if err := m.SendTest(ctx, siem); err != ErrCollectorNotReady || dialed != 1 {
		t.Fatalf("with no node reached: %v, dialed %d", err, dialed)
	}
}

func TestCollectorErrorsByNode(t *testing.T) {
	m, _ := newMonitor(t, nil, nil)
	pod := func(name, node string) *corev1.Pod {
		return &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Namespace: Namespace, Name: name, Labels: map[string]string{"app.kubernetes.io/name": Name}},
			Spec:       corev1.PodSpec{NodeName: node},
		}
	}
	kube := kubefake.NewSimpleClientset(pod("log-collector-a", "a"), pod("log-collector-b", "b"))
	// The fake log request does not name its pod, so each read logs another error of the same exporter.
	reads := 0
	kube.PrependReactor("get", "pods", func(a ktesting.Action) (bool, runtime.Object, error) {
		if a.GetSubresource() != "log" {
			return false, nil, nil
		}
		reads++
		line := `{"level":"error","otelcol.component.id":"syslog/x","error":"error ` + strconv.Itoa(reads) + `"}`
		return true, &runtime.Unknown{Raw: []byte(line + "\n")}, nil
	})
	m.Kube = kube
	got := m.collectorErrors(context.Background())
	if len(got) != 2 || len(got["a"]) != 1 || len(got["b"]) != 1 || got["a"]["syslog/x"] == "" ||
		got["b"]["syslog/x"] == "" || got["a"]["syslog/x"] == got["b"]["syslog/x"] {
		t.Fatalf("errors %v, want each pod's under its node", got)
	}
}

func TestParseMetrics(t *testing.T) {
	got, err := parseMetrics(strings.NewReader(exposition(5, 1, 2, 3) + "\nbroken{\nno_value\nbad{exporter=\"x\"} nan-ish\n"))
	if err != nil {
		t.Fatal(err)
	}
	if c := got[ExporterID(siem)]; c.sent != 5 || c.sendFailed != 1 || c.dropped != 2 || c.queued != 3 {
		t.Fatalf("counters %+v", c)
	}
	if got["otlp_http/other"].sent != 9 || len(got) != 2 {
		t.Fatalf("exporters %v", got)
	}
}

func TestMonitorFollowsCollectorErrors(t *testing.T) {
	bodies := map[string]string{"10.0.0.1": exposition(0, 0, 0, 0)}
	m, _ := newMonitor(t, []client.Object{shippingAppliance(), node("a", "10.0.0.1")}, bodies)
	kube := kubefake.NewSimpleClientset(&corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Namespace: Namespace, Name: "log-collector-x", Labels: map[string]string{"app.kubernetes.io/name": Name},
	}, Spec: corev1.PodSpec{NodeName: "a"}})
	var containers []string
	kube.PrependReactor("get", "pods", func(a ktesting.Action) (bool, runtime.Object, error) {
		if a.GetSubresource() != "log" {
			return false, nil, nil
		}
		containers = append(containers, a.(ktesting.GenericAction).GetValue().(*corev1.PodLogOptions).Container)
		line := `{"level":"error","otelcol.component.id":"` + ExporterID(siem) + `","error":"dial tcp: connection refused"}`
		return true, &runtime.Unknown{Raw: []byte(line + "\n")}, nil
	})
	m.Kube = kube
	ctx := context.Background()

	m.Scrape(ctx)
	if st := m.Status("siem"); st.State != StateFailing || st.Error != "dial tcp: connection refused" {
		t.Fatalf("a fresh error without delivery %+v, want failing", st)
	}
	if len(containers) != 1 || containers[0] != "collector" {
		t.Fatalf("logs read from containers %v, want collector", containers)
	}
	bodies["10.0.0.1"] = exposition(5, 0, 0, 0)
	m.Scrape(ctx)
	if st := m.Status("siem"); st.State != StateDelivering {
		t.Fatalf("an error with a delivery %+v, want delivering", st)
	}
}

func TestLastErrors(t *testing.T) {
	logs := strings.Join([]string{
		`{"level":"error","msg":"Exporting failed","otelcol.component.id":"syslog/siem","error":"dial tcp: connection refused"}`,
		`not json`,
		`{"level":"info","msg":"Everything is ready"}`,
		`{"level":"warn","otelcol.component.id":"syslog/siem","error":"tls: certificate signed by unknown authority"}`,
		`{"level":"warn","otelcol.component.id":"otlp_grpc/x","error":"` + strings.Repeat("e", 400) + `"}`,
	}, "\n")
	out := map[string]string{}
	lastErrors(strings.NewReader(logs), out)
	if out["syslog/siem"] != "tls: certificate signed by unknown authority" || len(out["otlp_grpc/x"]) > maxErrorLength+4 {
		t.Fatalf("errors %v", out)
	}
}

func TestLastErrorsDropTheServerMessage(t *testing.T) {
	for name, tc := range map[string]struct{ line, want string }{
		"otlp/http": {
			`{"otelcol.component.id":"otlp_http/x","error":"Permanent error: error exporting items, request to https://otel/v1/logs responded with HTTP Status Code 401, Message=bad token s3cr3t, Details=[]"}`,
			"Permanent error: error exporting items, request to https://otel/v1/logs responded with HTTP Status Code 401",
		},
		"otlp/grpc": {
			`{"otelcol.component.id":"otlp_grpc/x","error":"rpc error: code = Unauthenticated desc = bad token s3cr3t"}`,
			"rpc error: code = Unauthenticated",
		},
		"long server message": {
			`{"otelcol.component.id":"otlp_grpc/x","error":"rpc error: code = Unavailable desc = ` + strings.Repeat("e", 400) + `"}`,
			"rpc error: code = Unavailable",
		},
	} {
		out := map[string]string{}
		lastErrors(strings.NewReader(tc.line), out)
		if len(out) != 1 {
			t.Fatalf("%s: errors %v", name, out)
		}
		for _, got := range out {
			if got != tc.want {
				t.Errorf("%s: %q, want %q", name, got, tc.want)
			}
		}
	}
}
