package logship

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/OmniTrustILM/appliance-ng/api/v1alpha1"
)

// Metrics of the collector's exporters that the monitor reads.
const (
	metricSent          = "otelcol_exporter_sent_log_records"
	metricSendFailed    = "otelcol_exporter_send_failed_log_records"
	metricEnqueueFailed = "otelcol_exporter_enqueue_failed_log_records"
	metricQueueSize     = "otelcol_exporter_queue_size"
)

// Collector log fields that name the component and the error of a log line.
const (
	logFieldComponent = "otelcol.component.id"
	logFieldError     = "error"
)

// maxErrorLength bounds the error shown for a destination.
const maxErrorLength = 300

// serverMessageMarkers start the part of an exporter's error that the remote server wrote; a server may echo the
// credentials it was sent there, so the monitor drops that part.
var serverMessageMarkers = []string{", Message=", " desc = "}

// counters are an exporter's metrics on one node.
type counters struct {
	sent, sendFailed, dropped, queued float64
}

// destination is what the monitor keeps of a destination between scrapes.
type destination struct {
	// nodes are the counters per node of the last scrape that reached the node.
	nodes         map[string]counters
	lastDelivered time.Time
	failing       bool
	lastError     string
	testSent      time.Time
	// testBefore is the sum of records sent when the test record was sent; a larger sum delivers it.
	testBefore    float64
	testDelivered bool
}

// Monitor reads the collectors' metrics and error log lines on every node and keeps each destination's status. It
// runs on the leader, which also sends the test records into the collector on its own node.
type Monitor struct {
	Reader client.Reader
	Kube   kubernetes.Interface
	HTTP   *http.Client
	Log    *slog.Logger
	Now    func() time.Time
	// Interval is the time between two scrapes.
	Interval time.Duration
	// Dial reaches the collector's Talos input on this node.
	Dial func(ctx context.Context, network, address string) (net.Conn, error)

	mu           sync.Mutex
	destinations map[string]*destination
	nodeCount    int
	reporting    int
}

// Run scrapes every Interval until ctx ends.
func (m *Monitor) Run(ctx context.Context) error {
	t := time.NewTicker(m.Interval)
	defer t.Stop()
	for {
		m.Scrape(ctx)
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
		}
	}
}

// Scrape reads the metrics of every node's collector and the recent error lines of the collectors, for the
// destinations of the Appliance.
func (m *Monitor) Scrape(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, m.Interval)
	defer cancel()
	a := &v1alpha1.Appliance{}
	if err := m.Reader.Get(ctx, client.ObjectKey{Name: v1alpha1.ApplianceName}, a); err != nil || !a.Spec.ShipsLogs() {
		m.reset()
		return
	}
	nodes := &corev1.NodeList{}
	if err := m.Reader.List(ctx, nodes); err != nil {
		m.Log.Warn("could not list the nodes for the log collector status", "failure", err.Error())
		return
	}
	scraped := map[string]map[string]counters{}
	for _, n := range nodes.Items {
		addr := internalIP(&n)
		if addr == "" {
			continue
		}
		byExporter, err := m.scrapeNode(ctx, addr)
		if err != nil {
			m.Log.Debug("could not read the log collector metrics", "node", n.Name, "failure", err.Error())
			continue
		}
		scraped[n.Name] = byExporter
	}
	errs := m.collectorErrors(ctx)
	m.update(a.Spec.Logging.Destinations, len(nodes.Items), scraped, errs)
}

// reset forgets every destination.
func (m *Monitor) reset() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.destinations, m.nodeCount, m.reporting = nil, 0, 0
}

// update folds one scrape into the destinations' status.
func (m *Monitor) update(dests []v1alpha1.LogDestination, nodeCount int, scraped map[string]map[string]counters, errs map[string]string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.Now()
	kept := map[string]*destination{}
	for _, d := range dests {
		st := m.destinations[d.Name]
		if st == nil {
			st = &destination{nodes: map[string]counters{}}
		}
		kept[d.Name] = st
		id := ExporterID(d)
		var delivered, failed bool
		for node, byExporter := range scraped {
			c, ok := byExporter[id]
			if !ok {
				continue
			}
			before, seen := st.nodes[node]
			// A counter that went down belongs to a restarted collector: its whole value is new.
			if !seen || c.sent < before.sent || c.sendFailed < before.sendFailed {
				before = counters{}
			}
			delivered = delivered || c.sent > before.sent
			failed = failed || c.sendFailed > before.sendFailed
			st.nodes[node] = c
		}
		// An exporter retries without limit, so a down destination shows in its recent errors before its failed
		// counter moves. Without records or errors the state stays as it was.
		e, erred := errs[id]
		switch {
		case delivered:
			st.lastDelivered, st.failing = now, false
		case failed || erred:
			st.failing = true
		}
		if erred {
			st.lastError = e
		}
		if !st.testSent.IsZero() && !st.testDelivered && st.sent() > st.testBefore {
			st.testDelivered = true
		}
	}
	m.destinations, m.nodeCount, m.reporting = kept, nodeCount, len(scraped)
}

// sent is the sum of records sent over the nodes.
func (d *destination) sent() float64 {
	var sum float64
	for _, c := range d.nodes {
		sum += c.sent
	}
	return sum
}

// Status is how forwarding to destination name goes, over all nodes; pending until a scrape has seen it.
func (m *Monitor) Status(name string) Status {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := Status{State: StatePending, Nodes: m.nodeCount, NodesReporting: m.reporting}
	d := m.destinations[name]
	if d == nil {
		return out
	}
	for _, c := range d.nodes {
		out.Dropped += int64(c.dropped)
		out.QueuedBytes += int64(c.queued)
	}
	out.LastDelivered, out.TestSent, out.TestDelivered = d.lastDelivered, d.testSent, d.testDelivered
	switch {
	case d.failing:
		out.State, out.Error = StateFailing, d.lastError
	case !d.lastDelivered.IsZero():
		out.State = StateDelivering
	}
	return out
}

// SendTest writes a test record for destination name into the collector on this node.
func (m *Monitor) SendTest(ctx context.Context, name string) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	conn, err := m.Dial(ctx, "tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(TalosPort)))
	if errors.Is(err, syscall.ECONNREFUSED) {
		return ErrCollectorNotReady
	}
	if err != nil {
		return fmt.Errorf("reach the log collector: %w", err)
	}
	defer func() { _ = conn.Close() }()
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}
	if _, err := conn.Write(TestRecord(name)); err != nil {
		return fmt.Errorf("send the test record: %w", err)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.destinations == nil {
		m.destinations = map[string]*destination{}
	}
	d := m.destinations[name]
	if d == nil {
		d = &destination{nodes: map[string]counters{}}
		m.destinations[name] = d
	}
	d.testSent, d.testBefore, d.testDelivered = m.Now(), d.sent(), false
	return nil
}

// scrapeNode reads the exporter counters from the collector metrics on the node at addr.
func (m *Monitor) scrapeNode(ctx context.Context, addr string) (map[string]counters, error) {
	url := "http://" + net.JoinHostPort(addr, strconv.Itoa(MetricsPort)) + "/metrics"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := m.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("metrics answered %s", resp.Status)
	}
	return parseMetrics(io.LimitReader(resp.Body, 4<<20))
}

// parseMetrics returns the exporter counters of a Prometheus text exposition, by exporter.
func parseMetrics(r io.Reader) (map[string]counters, error) {
	out := map[string]counters{}
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		name, labels, value, ok := metricLine(sc.Text())
		if !ok {
			continue
		}
		exporter := label(labels, "exporter")
		if exporter == "" {
			continue
		}
		c := out[exporter]
		switch name {
		case metricSent:
			c.sent += value
		case metricSendFailed:
			c.sendFailed += value
		case metricEnqueueFailed:
			c.dropped += value
		case metricQueueSize:
			c.queued += value
		default:
			continue
		}
		out[exporter] = c
	}
	return out, sc.Err()
}

// metricLine splits a sample line into its name, its labels and its value; a "_total" suffix is dropped from the
// name.
func metricLine(line string) (name, labels string, value float64, ok bool) {
	if line == "" || line[0] == '#' {
		return "", "", 0, false
	}
	var rest string
	if i := strings.IndexByte(line, '{'); i >= 0 {
		j := strings.LastIndexByte(line, '}')
		if j < i {
			return "", "", 0, false
		}
		name, labels, rest = line[:i], line[i+1:j], line[j+1:]
	} else {
		var found bool
		if name, rest, found = strings.Cut(line, " "); !found {
			return "", "", 0, false
		}
	}
	fields := strings.Fields(rest)
	if len(fields) == 0 {
		return "", "", 0, false
	}
	v, err := strconv.ParseFloat(fields[0], 64)
	if err != nil {
		return "", "", 0, false
	}
	return strings.TrimSuffix(name, "_total"), labels, v, true
}

// label is the value of the label key in labels, written as Prometheus does.
func label(labels, key string) string {
	for _, part := range strings.Split(labels, ",") {
		k, v, ok := strings.Cut(strings.TrimSpace(part), "=")
		if ok && k == key {
			return strings.Trim(v, `"`)
		}
	}
	return ""
}

// collectorErrors returns the last error each exporter logged in the collectors' recent log lines.
func (m *Monitor) collectorErrors(ctx context.Context) map[string]string {
	out := map[string]string{}
	pods, err := m.Kube.CoreV1().Pods(Namespace).List(ctx, listCollectors())
	if err != nil {
		m.Log.Debug("could not list the log collectors", "failure", err.Error())
		return out
	}
	since := int64((2 * m.Interval).Seconds())
	for _, p := range pods.Items {
		stream, err := m.Kube.CoreV1().Pods(Namespace).GetLogs(p.Name, &corev1.PodLogOptions{Container: containerName, SinceSeconds: &since}).Stream(ctx)
		if err != nil {
			continue
		}
		lastErrors(io.LimitReader(stream, 4<<20), out)
		_ = stream.Close()
	}
	return out
}

// lastErrors records in out the error of every collector log line that names a component and an error, the later
// ones replacing the earlier.
func lastErrors(r io.Reader, out map[string]string) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		var line map[string]any
		if json.Unmarshal(sc.Bytes(), &line) != nil {
			continue
		}
		id, _ := line[logFieldComponent].(string)
		msg, _ := line[logFieldError].(string)
		if id == "" || msg == "" {
			continue
		}
		for _, marker := range serverMessageMarkers {
			msg, _, _ = strings.Cut(msg, marker)
		}
		if len(msg) > maxErrorLength {
			msg = msg[:maxErrorLength] + "…"
		}
		out[id] = msg
	}
}

// listCollectors selects the collector pods.
func listCollectors() metav1.ListOptions {
	return metav1.ListOptions{LabelSelector: labelName + "=" + Name}
}

// internalIP is the node's internal address.
func internalIP(n *corev1.Node) string {
	for _, a := range n.Status.Addresses {
		if a.Type == corev1.NodeInternalIP {
			return a.Address
		}
	}
	return ""
}
