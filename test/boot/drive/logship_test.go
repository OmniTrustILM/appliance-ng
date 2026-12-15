package main

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/encoding/protowire"
)

func TestReadSyslogFrame(t *testing.T) {
	msg := "<165>1 2026-12-15T10:00:00Z ilm kubelet - - - started\nsecond line"
	input := fmt.Sprintf("%d %s", len(msg), msg) + "12 <165>1 x y z" + "<14>plain line\n"
	r := bufio.NewReader(strings.NewReader(input))
	for _, want := range []string{msg, "<165>1 x y z", "<14>plain line"} {
		got, err := readSyslogFrame(r)
		if err != nil || got != want {
			t.Fatalf("frame = %q, %v; want %q", got, err, want)
		}
	}
	if _, err := readSyslogFrame(r); err == nil {
		t.Fatal("read past the end")
	}
	if _, err := readSyslogFrame(bufio.NewReader(strings.NewReader("99999999 x"))); err == nil {
		t.Fatal("accepted a frame longer than the limit")
	}
	if _, err := readSyslogFrame(bufio.NewReader(strings.NewReader("20 short"))); err == nil {
		t.Fatal("accepted a truncated frame")
	}
}

func TestSyslogAppName(t *testing.T) {
	if got := syslogAppName("<165>1 2026-12-15T10:00:00Z ilm appliance-manager - - - {}"); got != "appliance-manager" {
		t.Fatalf("app = %q", got)
	}
	if got := syslogAppName("<165>1 short"); got != "" {
		t.Fatalf("app of a short message = %q", got)
	}
}

// otlpExport encodes an ExportLogsServiceRequest with one resource of resource attributes and records, each a body
// and string attributes.
func otlpExport(resource map[string]string, records ...otlpRecord) []byte {
	kv := func(k, v string) []byte {
		var value []byte
		value = protowire.AppendTag(value, 1, protowire.BytesType)
		value = protowire.AppendString(value, v)
		var b []byte
		b = protowire.AppendTag(b, 1, protowire.BytesType)
		b = protowire.AppendString(b, k)
		b = protowire.AppendTag(b, 2, protowire.BytesType)
		return protowire.AppendBytes(b, value)
	}
	var res []byte
	for k, v := range resource {
		res = protowire.AppendTag(res, 1, protowire.BytesType)
		res = protowire.AppendBytes(res, kv(k, v))
	}
	var scope []byte
	for _, r := range records {
		var rec []byte
		rec = protowire.AppendTag(rec, 1, protowire.Fixed64Type)
		rec = protowire.AppendFixed64(rec, 1)
		rec = protowire.AppendTag(rec, 2, protowire.VarintType)
		rec = protowire.AppendVarint(rec, 9)
		var body []byte
		body = protowire.AppendTag(body, 1, protowire.BytesType)
		body = protowire.AppendString(body, r.Body)
		rec = protowire.AppendTag(rec, 5, protowire.BytesType)
		rec = protowire.AppendBytes(rec, body)
		for k, v := range r.Attributes {
			rec = protowire.AppendTag(rec, 6, protowire.BytesType)
			rec = protowire.AppendBytes(rec, kv(k, v))
		}
		scope = protowire.AppendTag(scope, 2, protowire.BytesType)
		scope = protowire.AppendBytes(scope, rec)
	}
	var rl []byte
	rl = protowire.AppendTag(rl, 1, protowire.BytesType)
	rl = protowire.AppendBytes(rl, res)
	rl = protowire.AppendTag(rl, 2, protowire.BytesType)
	rl = protowire.AppendBytes(rl, scope)
	var out []byte
	out = protowire.AppendTag(out, 1, protowire.BytesType)
	return protowire.AppendBytes(out, rl)
}

func TestDecodeLogs(t *testing.T) {
	data := otlpExport(map[string]string{"host.name": "ilm"},
		otlpRecord{Body: `{"log.type":"audit"}`, Attributes: map[string]string{"component": "appliance-manager"}},
		otlpRecord{Body: "test", Attributes: map[string]string{testAttribute: "otel"}})
	records, err := decodeLogs(data)
	if err != nil {
		t.Fatal(err)
	}
	if len(records) != 2 || records[0].Body != `{"log.type":"audit"}` || records[0].Attributes["component"] != "appliance-manager" ||
		records[1].Attributes[testAttribute] != "otel" || records[1].Resource["host.name"] != "ilm" {
		t.Fatalf("records = %+v", records)
	}
	if _, err := decodeLogs([]byte{0x0a, 0x05, 0x01}); err == nil {
		t.Fatal("decoded a truncated message")
	}
}

func TestAnyValue(t *testing.T) {
	for _, c := range []struct {
		num  protowire.Number
		typ  protowire.Type
		val  uint64
		want string
	}{
		{2, protowire.VarintType, 1, "true"},
		{3, protowire.VarintType, 42, "42"},
		{4, protowire.Fixed64Type, 0x3ff8000000000000, "1.5"},
	} {
		var b []byte
		b = protowire.AppendTag(b, c.num, c.typ)
		if c.typ == protowire.VarintType {
			b = protowire.AppendVarint(b, c.val)
		} else {
			b = protowire.AppendFixed64(b, c.val)
		}
		if got, err := anyValue(b); err != nil || got != c.want {
			t.Fatalf("anyValue = %q, %v; want %q", got, err, c.want)
		}
	}
	b := protowire.AppendTag(nil, 6, protowire.BytesType)
	b = protowire.AppendBytes(b, nil)
	if got, _ := anyValue(b); got != "<structured>" {
		t.Fatalf("anyValue of a kvlist = %q", got)
	}
}

// startTestReceivers runs the receivers on loopback ports with a CA in a new directory and returns them, the
// directory and a TLS client configuration that trusts the CA.
func startTestReceivers(t *testing.T, token string) (*logReceivers, string, *tls.Config) {
	t.Helper()
	dir := t.TempDir()
	ca, key, err := logsCA(dir)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := issueLeaf(ca, key, "127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	r, err := startLogReceivers("127.0.0.1:0", "127.0.0.1:0", dir, cert, token)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(r.Close)
	roots := x509.NewCertPool()
	roots.AddCert(ca)
	return r, dir, &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}
}

func TestLogReceivers(t *testing.T) {
	r, dir, clientTLS := startTestReceivers(t, "s3cret")

	conn, err := tls.Dial("tcp", r.syslogAddr, clientTLS)
	if err != nil {
		t.Fatal(err)
	}
	msg := "<165>1 2026-12-15T10:00:00Z ilm log-shipping-test - - - " + testText(syslogDestination)
	if _, err := fmt.Fprintf(conn, "%d %s", len(msg), msg); err != nil {
		t.Fatal(err)
	}
	_ = conn.Close()

	client := &http.Client{Transport: &http.Transport{TLSClientConfig: clientTLS}, Timeout: 10 * time.Second}
	post := func(auth string, body []byte, gz bool) int {
		t.Helper()
		if gz {
			var buf bytes.Buffer
			w := gzip.NewWriter(&buf)
			_, _ = w.Write(body)
			_ = w.Close()
			body = buf.Bytes()
		}
		req, _ := http.NewRequest(http.MethodPost, "https://"+r.otlpAddr+"/v1/logs", bytes.NewReader(body))
		req.Header.Set("Authorization", auth)
		if gz {
			req.Header.Set("Content-Encoding", "gzip")
		}
		res, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = res.Body.Close()
		return res.StatusCode
	}
	export := otlpExport(nil, otlpRecord{Body: "test", Attributes: map[string]string{testAttribute: otlpDestination}})
	if got := post("Bearer wrong", export, true); got != http.StatusUnauthorized {
		t.Fatalf("a wrong token got %d", got)
	}
	if got := post("Bearer s3cret", []byte{0x0a, 0x05}, false); got != http.StatusBadRequest {
		t.Fatalf("a bad export got %d", got)
	}
	if got := post("Bearer s3cret", export, true); got != http.StatusOK {
		t.Fatalf("the export got %d", got)
	}

	var got received
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if got, err = readReceived(dir); err != nil {
			t.Fatal(err)
		}
		if len(got.syslog) == 1 && len(got.otlp) == 1 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if len(got.syslog) != 1 || got.syslog[0] != msg || len(got.otlp) != 1 || got.otlp[0].Attributes[testAttribute] != otlpDestination {
		t.Fatalf("received %+v", got)
	}
}

func TestLogsCAIsKept(t *testing.T) {
	dir := t.TempDir()
	first, _, err := logsCA(dir)
	if err != nil {
		t.Fatal(err)
	}
	again, _, err := logsCA(dir)
	if err != nil {
		t.Fatal(err)
	}
	if !first.Equal(again) {
		t.Fatal("a second start made another CA")
	}
	if info, err := os.Stat(filepath.Join(dir, logsCAKeyFile)); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("CA key mode: %v, %v", info, err)
	}
	if err := os.WriteFile(filepath.Join(dir, logsCAFile), []byte("junk"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := logsCA(dir); err == nil {
		t.Fatal("accepted a CA file without PEM")
	}
}

const auditLine = `{"time":"2026-12-15T10:00:00Z","level":"INFO","msg":"audit","log.type":"audit","audit":{"action":"logging-destination-set"}}`

func delivering(names ...string) loggingState {
	var st loggingState
	for _, n := range names {
		d := destinationState{Name: n}
		d.Status.State, d.Status.LastDelivered = "delivering", "2026-12-15T10:00:00Z"
		st.Destinations = append(st.Destinations, d)
	}
	return st
}

func runChecks(checks []logCheck, r received, st loggingState) []string {
	var missing []string
	for _, c := range checks {
		if _, ok := c.met(r, st); !ok {
			missing = append(missing, c.name)
		}
	}
	return missing
}

func TestDeliveryChecks(t *testing.T) {
	r := received{
		syslog: []string{
			"<165>1 t ilm log-shipping-test - - - " + testText(syslogDestination),
			"<165>1 t ilm coredns - - - [INFO] plugin/reload",
			"<165>1 t ilm kubelet - - - started",
			"<165>1 t ilm appliance-manager - - - " + auditLine,
		},
		otlp: []otlpRecord{
			{Body: "test", Attributes: map[string]string{testAttribute: otlpDestination}},
			{Body: auditLine},
		},
	}
	if missing := runChecks(deliveryChecks(), r, delivering(syslogDestination, otlpDestination)); len(missing) > 0 {
		t.Fatalf("missing %v", missing)
	}
	if wrong := wrongRecord(r); wrong != "" {
		t.Fatal(wrong)
	}
	if missing := runChecks(deliveryChecks(), received{}, delivering(syslogDestination)); len(missing) != 5 {
		t.Fatalf("missing %v", missing)
	}
	if missing := runChecks(auditChecks(), r, loggingState{}); len(missing) > 0 {
		t.Fatalf("missing %v", missing)
	}
	if missing := runChecks(auditChecks(), received{}, loggingState{}); len(missing) != 2 {
		t.Fatalf("missing %v", missing)
	}
}

func TestWrongRecord(t *testing.T) {
	for _, r := range []received{
		{syslog: []string{"<165>1 t ilm log-shipping-test - - - " + testText(otlpDestination)}},
		{otlp: []otlpRecord{{Body: "x", Attributes: map[string]string{testAttribute: syslogDestination}}}},
		{otlp: []otlpRecord{{Body: "plain container line", Attributes: map[string]string{"component": "coredns"}}}},
	} {
		if wrongRecord(r) == "" {
			t.Fatalf("%+v passed", r)
		}
	}
	ilm := received{otlp: []otlpRecord{{Body: `{"log":{"logger":"com.otilm.core.service.impl.AuditLogServiceImpl"}}`}}}
	if wrong := wrongRecord(ilm); wrong != "" {
		t.Fatal(wrong)
	}
}

func TestOutageAndRecoveryChecks(t *testing.T) {
	st := delivering(syslogDestination, otlpDestination)
	if missing := runChecks(outageChecks(), received{}, st); len(missing) != 1 {
		t.Fatal("delivering destinations count as failing")
	}
	st.Destinations[0].Status.State = "failing"
	st.Destinations[1].Status.QueuedBytes = 10
	if missing := runChecks(outageChecks(), received{}, st); len(missing) > 0 {
		t.Fatalf("missing %v", missing)
	}

	marker := `"until":"2026-12-15T10:15:00Z"`
	entry := `{"log.type":"audit","audit":{"action":"logging-debug-on","details":{"component":"manager",` + marker + `}}}`
	r := received{
		syslog: []string{"<165>1 t ilm appliance-manager - - - " + entry},
		otlp:   []otlpRecord{{Body: entry}},
	}
	if missing := runChecks(recoveryChecks(marker), r, delivering(syslogDestination, otlpDestination)); len(missing) > 0 {
		t.Fatalf("missing %v", missing)
	}
	plain := received{syslog: []string{"<165>1 t ilm appliance-manager - - - debug logging turned on " + marker}}
	if missing := runChecks(recoveryChecks(marker), plain, st); len(missing) != 3 {
		t.Fatalf("missing %v", missing)
	}
}

func TestLoggingSummary(t *testing.T) {
	if got := (loggingState{}).summary(); got != "no destination" {
		t.Fatal(got)
	}
	st := delivering(syslogDestination)
	delivered := true
	st.Destinations[0].Status.TestDelivered = &delivered
	st.Destinations[0].Status.Error = "connection refused"
	got := st.summary()
	if !strings.Contains(got, "siem delivering") || !strings.Contains(got, "test delivered true") ||
		!strings.Contains(got, "error: connection refused") {
		t.Fatal(got)
	}
}

func TestPoll(t *testing.T) {
	saved := pollInterval
	pollInterval = time.Millisecond
	t.Cleanup(func() { pollInterval = saved })
	calls := 0
	err := poll(context.Background(), time.Minute, func() error {
		calls++
		if calls < 3 {
			return errors.New("not yet")
		}
		return nil
	})
	if err != nil || calls != 3 {
		t.Fatalf("poll = %v after %d calls", err, calls)
	}
	stop := errors.New("wrong")
	calls = 0
	err = poll(context.Background(), time.Minute, func() error { calls++; return stopError{stop} })
	if !errors.Is(err, stop) || calls != 1 {
		t.Fatalf("poll = %v after %d calls", err, calls)
	}
	if err := poll(context.Background(), 0, func() error { return errors.New("never") }); err == nil {
		t.Fatal("poll passed after the timeout")
	}
}

func TestValidateLogship(t *testing.T) {
	o := options{action: logshipAdd, dir: "d", guestHost: "h", tokenFile: "t", kitFile: "k", passphraseFile: "p"}
	if err := o.validateLogship(); err != nil {
		t.Fatal(err)
	}
	o.action = "other"
	if o.validateLogship() == nil {
		t.Fatal("accepted an unknown action")
	}
	o.action, o.tokenFile = logshipRemove, ""
	if o.validateLogship() == nil {
		t.Fatal("accepted no --token-file")
	}
}

// logshipConsole fakes the console's logging API: GET /logging answers state, a test is refused as not ready
// notReady times, and debug logging of the manager sets debugUntil.
type logshipConsole struct {
	state    string
	notReady int
	calls    []string
}

func (c *logshipConsole) serve(t *testing.T) *client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c.calls = append(c.calls, r.Method+" "+r.URL.Path)
		switch {
		case r.Method == http.MethodGet && r.URL.Path == loggingPath:
			_, _ = w.Write([]byte(c.state))
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/test") && c.notReady > 0:
			c.notReady--
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(`{"code":"collector_not_ready"}`))
		case r.Method == http.MethodPut && r.URL.Path == loggingPath+"/debug/manager":
			c.state = `{"components":[{"component":"manager","debugUntil":"2026-12-15T10:15:00Z"}],"destinations":[]}`
			w.WriteHeader(http.StatusAccepted)
		case r.URL.Path == loggingPath+"/debug/missing":
			w.WriteHeader(http.StatusNotFound)
		default:
			w.WriteHeader(http.StatusAccepted)
		}
	}))
	t.Cleanup(srv.Close)
	return newClient(srv.URL, nil, "")
}

func fastPoll(t *testing.T) {
	t.Helper()
	savedInterval, savedTimeout := pollInterval, logshipTimeout
	pollInterval, logshipTimeout = time.Millisecond, 50*time.Millisecond
	t.Cleanup(func() { pollInterval, logshipTimeout = savedInterval, savedTimeout })
}

func TestLogshipSessionLogging(t *testing.T) {
	console := &logshipConsole{state: `{"destinations":[{"name":"otel","credentialsSet":true,"status":{"state":"pending"}}]}`}
	s := &logshipSession{c: console.serve(t), secrets: []knownSecret{{"the bearer token", "tok3n-value"}}}
	st, err := s.logging(context.Background())
	if err != nil || len(st.Destinations) != 1 || !st.Destinations[0].CredentialsSet {
		t.Fatalf("logging = %+v, %v", st, err)
	}
	console.state = `{"destinations":[{"name":"otel","token":"tok3n-value"}]}`
	_, err = s.logging(context.Background())
	var stop stopError
	if !errors.As(err, &stop) || strings.Contains(err.Error(), "tok3n-value") {
		t.Fatalf("a leaking answer gave %v", err)
	}
	console.state = "not json"
	if _, err := s.logging(context.Background()); err == nil {
		t.Fatal("decoded an answer that is not JSON")
	}
}

func TestLogshipSendTest(t *testing.T) {
	fastPoll(t)
	console := &logshipConsole{notReady: 2}
	s := &logshipSession{c: console.serve(t)}
	if err := s.sendTest(context.Background(), syslogDestination); err != nil {
		t.Fatal(err)
	}
	if len(console.calls) != 3 {
		t.Fatalf("calls %v", console.calls)
	}
	console.notReady = 1000
	if err := s.sendTest(context.Background(), syslogDestination); err == nil {
		t.Fatal("passed while the collector is never ready")
	}
}

func TestLogshipWaitChecks(t *testing.T) {
	fastPoll(t)
	dir := t.TempDir()
	console := &logshipConsole{state: `{"destinations":[]}`}
	s := &logshipSession{c: console.serve(t), o: options{dir: dir}}
	always := []logCheck{{"always", func(received, loggingState) (string, bool) { return "x", true }}}
	if err := s.waitChecks(context.Background(), always); err != nil {
		t.Fatal(err)
	}
	if err := s.waitChecks(context.Background(), outageChecks()); err == nil || !strings.Contains(err.Error(), "failing or buffering") {
		t.Fatalf("waitChecks = %v", err)
	}
	line := "<165>1 t ilm log-shipping-test - - - " + testText(otlpDestination) + "\n"
	if err := os.WriteFile(filepath.Join(dir, syslogLogFile), []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}
	console.calls = nil
	if err := s.waitChecks(context.Background(), always); err == nil || len(console.calls) > 0 {
		t.Fatalf("a misplaced test record gave %v after %d calls", err, len(console.calls))
	}
}

func TestLogshipOutageAndRecover(t *testing.T) {
	fastPoll(t)
	dir := t.TempDir()
	console := &logshipConsole{state: `{"components":[],"destinations":[]}`}
	s := &logshipSession{c: console.serve(t), o: options{dir: dir}}
	if err := s.outage(context.Background()); err == nil {
		t.Fatal("the outage passed with no destination failing")
	}
	marker, err := os.ReadFile(filepath.Join(dir, outageMarker))
	if err != nil || string(marker) != `"until":"2026-12-15T10:15:00Z"` {
		t.Fatalf("marker %q, %v", marker, err)
	}
	if !slices.Contains(console.calls, "DELETE "+loggingPath+"/debug/manager") {
		t.Fatalf("debug logging was not turned off: %v", console.calls)
	}
	if err := s.recover(context.Background()); err == nil || !strings.Contains(err.Error(), "made in the outage") {
		t.Fatalf("recover = %v", err)
	}
	if err := (&logshipSession{c: s.c, o: options{dir: t.TempDir()}}).recover(context.Background()); err == nil {
		t.Fatal("recovered without a marker")
	}
}
