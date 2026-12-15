package main

import (
	"bufio"
	"compress/gzip"
	"context"
	"crypto/ecdsa"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"google.golang.org/protobuf/encoding/protowire"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"

	"github.com/OmniTrustILM/appliance-ng/internal/logship"
)

// Commands of log shipping: serve-logs runs the receivers, logship drives the destinations.
const (
	cmdServeLogs = "serve-logs"
	cmdLogship   = "logship"
)

// Actions of drive logship, in the order the boot test runs them.
const (
	logshipAdd     = "add"
	logshipOutage  = "outage"
	logshipRecover = "recover"
	logshipRemove  = "remove"
)

const (
	loggingPath     = "/appliance/api/v1/logging"
	destinationPath = loggingPath + "/destinations/"
	// The destinations: syslog with everything, OTLP/HTTP with the audit only.
	syslogDestination = "siem"
	otlpDestination   = "otel"
	// Files of the receivers' directory.
	logsCAFile    = "ca.pem"
	logsCAKeyFile = "ca.key"
	syslogLogFile = "syslog.log"
	otlpLogFile   = "otlp.jsonl"
	outageMarker  = "outage.marker"
	// auditMark is how the manager marks an audit entry on its stdout.
	auditMark = `"log.type":"audit"`
	// ilmAuditLogger marks ILM's audit records, which an audit destination receives too.
	ilmAuditLogger = "AuditLogServiceImpl"
	// testAttribute names the destination a test record is for.
	testAttribute = "appliance.test"
	// maxSyslogFrame bounds a syslog frame, maxOTLPBody an OTLP request once decompressed.
	maxSyslogFrame = 1 << 20
	maxOTLPBody    = 64 << 20
)

// logshipTimeout bounds each wait of drive logship.
var logshipTimeout = 10 * time.Minute

// podApps are syslog app names of containers' records, talosApps those of Talos services and the kernel.
var (
	podApps = []string{
		"appliance-manager", "kube-apiserver", "kube-controller-manager", "kube-scheduler", "coredns", "kube-proxy",
		"kube-flannel", "traefik", "postgresql", "cert-manager", "zot",
	}
	talosApps = []string{"machined", "kubelet", "etcd", "apid", "trustd", "containerd", "cri", "udevd", "kernel"}
)

// testText is the text of the test record of destination name.
func testText(name string) string {
	return "Test record from the appliance for log destination " + name
}

// logsCA returns the CA of the receivers' certificates in dir, generated into it on the first call, so that a
// restarted receiver presents a certificate the destinations still trust.
func logsCA(dir string) (*x509.Certificate, *ecdsa.PrivateKey, error) {
	certPEM, certErr := os.ReadFile(filepath.Join(dir, logsCAFile))
	keyPEM, keyErr := os.ReadFile(filepath.Join(dir, logsCAKeyFile))
	if certErr == nil && keyErr == nil {
		return parseCA(certPEM, keyPEM)
	}
	if !errors.Is(certErr, os.ErrNotExist) && certErr != nil {
		return nil, nil, certErr
	}
	ca, key, err := newCA("drive serve-logs CA")
	if err != nil {
		return nil, nil, err
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, nil, err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, nil, err
	}
	if err := writeSecret(filepath.Join(dir, logsCAKeyFile), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})); err != nil {
		return nil, nil, err
	}
	return ca, key, os.WriteFile(filepath.Join(dir, logsCAFile), pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ca.Raw}), 0o644)
}

func parseCA(certPEM, keyPEM []byte) (*x509.Certificate, *ecdsa.PrivateKey, error) {
	certBlock, _ := pem.Decode(certPEM)
	keyBlock, _ := pem.Decode(keyPEM)
	if certBlock == nil || keyBlock == nil {
		return nil, nil, errors.New("the receivers' CA files hold no PEM block")
	}
	ca, err := x509.ParseCertificate(certBlock.Bytes)
	if err != nil {
		return nil, nil, err
	}
	key, err := x509.ParsePKCS8PrivateKey(keyBlock.Bytes)
	if err != nil {
		return nil, nil, err
	}
	ecKey, ok := key.(*ecdsa.PrivateKey)
	if !ok {
		return nil, nil, errors.New("the receivers' CA key is not an ECDSA key")
	}
	return ca, ecKey, nil
}

// appender appends lines to a file; it is safe for concurrent use.
type appender struct {
	mu   sync.Mutex
	file *os.File
}

func openAppender(path string) (*appender, error) {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return nil, err
	}
	return &appender{file: f}, nil
}

func (a *appender) line(s string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	_, _ = a.file.WriteString(s + "\n")
}

func (a *appender) Close() { _ = a.file.Close() }

// logReceivers are the running TLS syslog and OTLP/HTTP receivers.
type logReceivers struct {
	syslogAddr, otlpAddr string
	closers              []func()
}

func (r *logReceivers) Close() {
	for _, c := range r.closers {
		c()
	}
}

// serveLogs runs the receivers until the process is told to stop. The bearer token comes from --token-file, or is
// generated into it; it is never printed.
func serveLogs(ctx context.Context, o options) error {
	token, err := credential(o.tokenFile)
	if err != nil {
		return err
	}
	ca, caKey, err := logsCA(o.dir)
	if err != nil {
		return err
	}
	cert, err := issueLeaf(ca, caKey, o.guestHost)
	if err != nil {
		return err
	}
	r, err := startLogReceivers(o.syslogListen, o.otlpListen, o.dir, cert, token)
	if err != nil {
		return err
	}
	defer r.Close()
	fmt.Printf("drive: syslog listening on %s\n", r.syslogAddr)
	fmt.Printf("drive: otlp listening on %s\n", r.otlpAddr)
	ctx, stop := signal.NotifyContext(ctx, syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	<-ctx.Done()
	return nil
}

// startLogReceivers starts the syslog receiver at syslogListen and the OTLP/HTTP receiver at otlpListen, both with
// cert, appending what they receive to their files in dir. The caller closes them.
func startLogReceivers(syslogListen, otlpListen, dir string, cert tls.Certificate, token string) (*logReceivers, error) {
	tlsConfig := &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12}
	r := &logReceivers{}
	syslogOut, err := openAppender(filepath.Join(dir, syslogLogFile))
	if err != nil {
		return nil, err
	}
	r.closers = append(r.closers, syslogOut.Close)
	ln, err := tls.Listen("tcp", syslogListen, tlsConfig)
	if err != nil {
		r.Close()
		return nil, err
	}
	r.syslogAddr = ln.Addr().String()
	r.closers = append(r.closers, func() { _ = ln.Close() })
	go acceptSyslog(ln, syslogOut)

	otlpOut, err := openAppender(filepath.Join(dir, otlpLogFile))
	if err != nil {
		r.Close()
		return nil, err
	}
	r.closers = append(r.closers, otlpOut.Close)
	otlpLn, err := net.Listen("tcp", otlpListen)
	if err != nil {
		r.Close()
		return nil, err
	}
	r.otlpAddr = otlpLn.Addr().String()
	srv := &http.Server{Handler: otlpHandler(token, otlpOut), ReadHeaderTimeout: 30 * time.Second, TLSConfig: tlsConfig}
	r.closers = append([]func(){func() { _ = srv.Close() }}, r.closers...)
	go func() { _ = srv.ServeTLS(otlpLn, "", "") }()
	return r, nil
}

func acceptSyslog(ln net.Listener, out *appender) {
	for {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		go func() {
			defer func() { _ = conn.Close() }()
			r := bufio.NewReader(conn)
			for {
				frame, err := readSyslogFrame(r)
				if err != nil {
					return
				}
				out.line(strings.ReplaceAll(frame, "\n", `\n`))
			}
		}()
	}
}

// readSyslogFrame reads one octet-counted frame (RFC 6587) from r, or a line when r does not count octets.
func readSyslogFrame(r *bufio.Reader) (string, error) {
	first, err := r.Peek(1)
	if err != nil {
		return "", err
	}
	if first[0] < '0' || first[0] > '9' {
		line, err := r.ReadString('\n')
		if line == "" {
			return "", err
		}
		return strings.TrimRight(line, "\r\n"), nil
	}
	count, err := r.ReadString(' ')
	if err != nil {
		return "", err
	}
	n, err := strconv.Atoi(strings.TrimSuffix(count, " "))
	if err != nil || n <= 0 || n > maxSyslogFrame {
		return "", fmt.Errorf("bad frame length %q", strings.TrimSpace(count))
	}
	frame := make([]byte, n)
	if _, err := io.ReadFull(r, frame); err != nil {
		return "", err
	}
	return strings.TrimRight(string(frame), "\n"), nil
}

// syslogAppName returns the APP-NAME of an RFC 5424 message: <PRI>VERSION TIMESTAMP HOSTNAME APP-NAME ...
func syslogAppName(msg string) string {
	fields := strings.SplitN(msg, " ", 5)
	if len(fields) < 5 {
		return ""
	}
	return fields[3]
}

// otlpHandler accepts OTLP/HTTP log exports with the bearer token and appends each record as a JSON line to out.
func otlpHandler(token string, out *appender) http.Handler {
	want := []byte("Bearer " + token)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/logs" {
			http.NotFound(w, r)
			return
		}
		if subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), want) != 1 {
			fmt.Println("drive: otlp refused a request without the bearer token")
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		body := io.Reader(r.Body)
		if r.Header.Get("Content-Encoding") == "gzip" {
			gz, err := gzip.NewReader(r.Body)
			if err != nil {
				http.Error(w, "bad gzip", http.StatusBadRequest)
				return
			}
			body = gz
		}
		data, err := io.ReadAll(io.LimitReader(body, maxOTLPBody))
		if err != nil {
			http.Error(w, "bad body", http.StatusBadRequest)
			return
		}
		records, err := decodeLogs(data)
		if err != nil {
			fmt.Printf("drive: otlp refused a request that is not an export of logs: %v\n", err)
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		for _, rec := range records {
			line, _ := json.Marshal(rec) // strings and maps of strings always encode
			out.line(string(line))
		}
		w.Header().Set("Content-Type", "application/x-protobuf")
		w.WriteHeader(http.StatusOK)
	})
}

// otlpRecord is a log record of an OTLP export, its values as text.
type otlpRecord struct {
	Body       string            `json:"body"`
	Attributes map[string]string `json:"attributes,omitempty"`
	Resource   map[string]string `json:"resource,omitempty"`
}

// protoField is one field of a protobuf message: its number, and its bytes or its varint.
type protoField struct {
	num    protowire.Number
	typ    protowire.Type
	bytes  []byte
	varint uint64
}

// eachField calls f with every field of the protobuf message b.
func eachField(b []byte, f func(protoField) error) error {
	for len(b) > 0 {
		num, typ, n := protowire.ConsumeTag(b)
		if n < 0 {
			return protowire.ParseError(n)
		}
		b = b[n:]
		field := protoField{num: num, typ: typ}
		switch typ {
		case protowire.BytesType:
			field.bytes, n = protowire.ConsumeBytes(b)
		case protowire.VarintType:
			field.varint, n = protowire.ConsumeVarint(b)
		case protowire.Fixed64Type:
			field.varint, n = protowire.ConsumeFixed64(b)
		default:
			n = protowire.ConsumeFieldValue(num, typ, b)
		}
		if n < 0 {
			return protowire.ParseError(n)
		}
		b = b[n:]
		if err := f(field); err != nil {
			return err
		}
	}
	return nil
}

// bytesField calls f with the bytes of the fields num of message b.
func bytesField(b []byte, num protowire.Number, f func([]byte) error) error {
	return eachField(b, func(field protoField) error {
		if field.num != num || field.typ != protowire.BytesType {
			return nil
		}
		return f(field.bytes)
	})
}

// decodeLogs returns the records of an ExportLogsServiceRequest: resource_logs (1) > scope_logs (2) >
// log_records (2), each with its body (5), its attributes (6) and its resource's attributes (1 > 1).
func decodeLogs(data []byte) ([]otlpRecord, error) {
	var records []otlpRecord
	err := bytesField(data, 1, func(resourceLogs []byte) error {
		resource := map[string]string{}
		if err := bytesField(resourceLogs, 1, func(r []byte) error { return attributes(r, 1, resource) }); err != nil {
			return err
		}
		return bytesField(resourceLogs, 2, func(scopeLogs []byte) error {
			return bytesField(scopeLogs, 2, func(record []byte) error {
				rec := otlpRecord{Attributes: map[string]string{}, Resource: resource}
				err := eachField(record, func(field protoField) error {
					switch {
					case field.num == 5 && field.typ == protowire.BytesType:
						v, err := anyValue(field.bytes)
						rec.Body = v
						return err
					case field.num == 6 && field.typ == protowire.BytesType:
						return keyValue(field.bytes, rec.Attributes)
					}
					return nil
				})
				records = append(records, rec)
				return err
			})
		})
	})
	return records, err
}

// attributes adds the KeyValues of the fields num of message b to into.
func attributes(b []byte, num protowire.Number, into map[string]string) error {
	return bytesField(b, num, func(kv []byte) error { return keyValue(kv, into) })
}

// keyValue adds a KeyValue, key (1) and AnyValue (2), to into.
func keyValue(b []byte, into map[string]string) error {
	var key, value string
	err := eachField(b, func(field protoField) error {
		switch {
		case field.num == 1 && field.typ == protowire.BytesType:
			key = string(field.bytes)
		case field.num == 2 && field.typ == protowire.BytesType:
			v, err := anyValue(field.bytes)
			value = v
			return err
		}
		return nil
	})
	into[key] = value
	return err
}

// anyValue returns an AnyValue as text: a string (1), bool (2), int (3) or double (4); others are named only.
func anyValue(b []byte) (string, error) {
	var out string
	err := eachField(b, func(field protoField) error {
		switch field.num {
		case 1:
			out = string(field.bytes)
		case 2:
			out = strconv.FormatBool(field.varint != 0)
		case 3:
			out = strconv.FormatInt(int64(field.varint), 10)
		case 4:
			out = strconv.FormatFloat(math.Float64frombits(field.varint), 'g', -1, 64)
		default:
			out = "<structured>"
		}
		return nil
	})
	return out, err
}

// received is what the receivers hold, read from their files.
type received struct {
	syslog []string
	otlp   []otlpRecord
}

func readReceived(dir string) (received, error) {
	var r received
	data, err := os.ReadFile(filepath.Join(dir, syslogLogFile))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return r, err
	}
	for _, line := range strings.Split(string(data), "\n") {
		if line != "" {
			r.syslog = append(r.syslog, line)
		}
	}
	data, err = os.ReadFile(filepath.Join(dir, otlpLogFile))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return r, err
	}
	for _, line := range strings.Split(string(data), "\n") {
		if line == "" {
			continue
		}
		var rec otlpRecord
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			return r, fmt.Errorf("%s: %w", otlpLogFile, err)
		}
		r.otlp = append(r.otlp, rec)
	}
	return r, nil
}

// syslogFind returns the first syslog message for which match holds, and whether there is one.
func (r received) syslogFind(match func(app, msg string) bool) (string, bool) {
	for _, msg := range r.syslog {
		if match(syslogAppName(msg), msg) {
			return msg, true
		}
	}
	return "", false
}

// otlpFind returns the first OTLP record for which match holds, and whether there is one.
func (r received) otlpFind(match func(otlpRecord) bool) (otlpRecord, bool) {
	for _, rec := range r.otlp {
		if match(rec) {
			return rec, true
		}
	}
	return otlpRecord{}, false
}

// isAudit tells whether a record's text is an audit record of the appliance or of ILM.
func isAudit(text string) bool {
	return strings.Contains(text, auditMark) || strings.Contains(text, ilmAuditLogger)
}

// logCheck is one condition on what the receivers and GET /logging show; detail describes what met it.
type logCheck struct {
	name string
	met  func(received, loggingState) (detail string, ok bool)
}

// wrongRecord returns a description of a record at a receiver that must never have it, or "".
func wrongRecord(r received) string {
	if _, ok := r.syslogFind(func(_, msg string) bool { return strings.Contains(msg, testText(otlpDestination)) }); ok {
		return "the syslog receiver holds the test record of " + otlpDestination
	}
	if _, ok := r.otlpFind(func(rec otlpRecord) bool { return rec.Attributes[testAttribute] == syslogDestination }); ok {
		return "the OTLP receiver holds the test record of " + syslogDestination
	}
	if rec, ok := r.otlpFind(func(rec otlpRecord) bool {
		return rec.Attributes[testAttribute] == "" && !isAudit(rec.Body)
	}); ok {
		return fmt.Sprintf("the OTLP receiver, audit only, holds a record that is not an audit record, of component %q",
			rec.Attributes["component"])
	}
	return ""
}

// auditOf matches the audit record of an action whose text holds marker.
func auditOf(action, marker string) func(string) bool {
	return func(text string) bool {
		return strings.Contains(text, auditMark) && strings.Contains(text, `"action":"`+action+`"`) &&
			strings.Contains(text, marker)
	}
}

// deliveryChecks are the conditions the add action waits for before it makes the audit entries of auditChecks.
func deliveryChecks() []logCheck {
	return []logCheck{
		{"the syslog receiver has the test record of " + syslogDestination, func(r received, _ loggingState) (string, bool) {
			msg, ok := r.syslogFind(func(_, msg string) bool { return strings.Contains(msg, testText(syslogDestination)) })
			return "app " + syslogAppName(msg), ok
		}},
		{"the OTLP receiver has the test record of " + otlpDestination, func(r received, _ loggingState) (string, bool) {
			_, ok := r.otlpFind(func(rec otlpRecord) bool { return rec.Attributes[testAttribute] == otlpDestination })
			return "", ok
		}},
		{"the syslog receiver has a container's record", func(r received, _ loggingState) (string, bool) {
			msg, ok := r.syslogFind(func(app, msg string) bool { return slices.Contains(podApps, app) && !isAudit(msg) })
			return "app " + syslogAppName(msg), ok
		}},
		{"the syslog receiver has a Talos record", func(r received, _ loggingState) (string, bool) {
			msg, ok := r.syslogFind(func(app, _ string) bool { return slices.Contains(talosApps, app) })
			return "app " + syslogAppName(msg), ok
		}},
		{"GET /logging shows both destinations delivering", bothDelivering},
	}
}

// auditChecks are the conditions the add action waits for last: the appliance's audit records reached both receivers.
func auditChecks() []logCheck {
	destinationAudit := auditOf("logging-destination-set", "")
	return []logCheck{
		{"the syslog receiver has the appliance's audit record logging-destination-set", func(r received, _ loggingState) (string, bool) {
			_, ok := r.syslogFind(func(_, msg string) bool { return destinationAudit(msg) })
			return "", ok
		}},
		{"the OTLP receiver has the appliance's audit record logging-destination-set", func(r received, _ loggingState) (string, bool) {
			_, ok := r.otlpFind(func(rec otlpRecord) bool { return destinationAudit(rec.Body) })
			return "", ok
		}},
	}
}

func bothDelivering(_ received, st loggingState) (string, bool) {
	var details []string
	for _, name := range []string{syslogDestination, otlpDestination} {
		d, ok := st.destination(name)
		if !ok || d.Status.State != "delivering" || d.Status.LastDelivered == "" {
			return "", false
		}
		details = append(details, name+" last delivered "+d.Status.LastDelivered)
	}
	return strings.Join(details, ", "), true
}

// recoveryChecks are the conditions the recover action waits for: the audit entries made in the outage, whose
// text holds marker, arrived at both receivers.
func recoveryChecks(marker string) []logCheck {
	debugOn := auditOf("logging-debug-on", marker)
	return []logCheck{
		{"the syslog receiver has the audit record made in the outage", func(r received, _ loggingState) (string, bool) {
			_, ok := r.syslogFind(func(_, msg string) bool { return debugOn(msg) })
			return "", ok
		}},
		{"the OTLP receiver has the audit record made in the outage", func(r received, _ loggingState) (string, bool) {
			_, ok := r.otlpFind(func(rec otlpRecord) bool { return debugOn(rec.Body) })
			return "", ok
		}},
		{"GET /logging shows both destinations delivering", bothDelivering},
	}
}

// outageChecks are the conditions the outage action waits for: both destinations fail or buffer.
func outageChecks() []logCheck {
	return []logCheck{{"GET /logging shows both destinations failing or buffering", func(_ received, st loggingState) (string, bool) {
		var details []string
		for _, name := range []string{syslogDestination, otlpDestination} {
			d, ok := st.destination(name)
			if !ok || d.Status.State != "failing" && d.Status.QueuedBytes == 0 {
				return "", false
			}
			details = append(details, fmt.Sprintf("%s %s, %d bytes queued", name, d.Status.State, d.Status.QueuedBytes))
		}
		return strings.Join(details, ", "), true
	}}}
}

// loggingState is the part of GET /logging drive reads.
type loggingState struct {
	Components []struct {
		Component  string `json:"component"`
		DebugUntil string `json:"debugUntil"`
	} `json:"components"`
	Destinations []destinationState `json:"destinations"`
}

type destinationState struct {
	Name           string `json:"name"`
	CredentialsSet bool   `json:"credentialsSet"`
	Status         struct {
		State          string `json:"state"`
		LastDelivered  string `json:"lastDelivered"`
		Dropped        int64  `json:"dropped"`
		QueuedBytes    int64  `json:"queuedBytes"`
		Error          string `json:"error"`
		Nodes          int    `json:"nodes"`
		NodesReporting int    `json:"nodesReporting"`
		TestDelivered  *bool  `json:"testDelivered"`
	} `json:"status"`
}

func (s loggingState) destination(name string) (destinationState, bool) {
	for _, d := range s.Destinations {
		if d.Name == name {
			return d, true
		}
	}
	return destinationState{}, false
}

// summary describes the destinations' states on one line, without their errors' text beyond its start.
func (s loggingState) summary() string {
	var parts []string
	for _, d := range s.Destinations {
		st := d.Status
		part := fmt.Sprintf("%s %s (nodes %d/%d, queued %d, dropped %d", d.Name, st.State, st.NodesReporting, st.Nodes,
			st.QueuedBytes, st.Dropped)
		if st.TestDelivered != nil {
			part += fmt.Sprintf(", test delivered %t", *st.TestDelivered)
		}
		if st.Error != "" {
			part += ", error: " + st.Error
		}
		parts = append(parts, part+")")
	}
	if len(parts) == 0 {
		return "no destination"
	}
	return strings.Join(parts, "; ")
}

// logshipSession is a signed-in client with the secrets the answers may not hold.
type logshipSession struct {
	c       *client
	o       options
	token   string
	secrets []knownSecret
	last    string
}

// logging reads GET /logging, fails when the answer holds the token and prints the destinations when they changed.
func (s *logshipSession) logging(ctx context.Context) (loggingState, error) {
	var raw []byte
	var st loggingState
	if err := s.c.call(ctx, http.MethodGet, loggingPath, nil, &raw); err != nil {
		return st, err
	}
	if found := leaksIn(raw, s.secrets); len(found) > 0 {
		return st, stopError{fmt.Errorf("GET /logging holds %s", strings.Join(found, ", "))}
	}
	if err := json.Unmarshal(raw, &st); err != nil {
		return st, fmt.Errorf("GET /logging: %w", err)
	}
	if summary := st.summary(); summary != s.last {
		fmt.Printf("drive: logging: %s\n", summary)
		s.last = summary
	}
	return st, nil
}

// stopError is an error after which poll does not try again.
type stopError struct{ err error }

func (e stopError) Error() string { return e.err.Error() }

// poll calls f every pollInterval until it succeeds, fails with a stopError or timeout passes, and returns its last
// error.
func poll(ctx context.Context, timeout time.Duration, f func() error) error {
	deadline := time.Now().Add(timeout)
	for {
		err := f()
		var stop stopError
		if errors.As(err, &stop) {
			return stop.err
		}
		if err == nil || time.Now().After(deadline) {
			return err
		}
		if err := sleep(ctx, pollInterval); err != nil {
			return err
		}
	}
}

// waitChecks polls until every check is met within logshipTimeout, printing each once it is met. A record at the
// wrong receiver fails at once.
func (s *logshipSession) waitChecks(ctx context.Context, checks []logCheck) error {
	met := map[string]bool{}
	return poll(ctx, logshipTimeout, func() error {
		r, err := readReceived(s.o.dir)
		if err != nil {
			return err
		}
		if wrong := wrongRecord(r); wrong != "" {
			return stopError{errors.New(wrong)}
		}
		st, err := s.logging(ctx)
		if err != nil {
			return err
		}
		if missing := unmet(checks, met, r, st); len(missing) > 0 {
			return fmt.Errorf("not yet: %s; %d syslog and %d OTLP records received", strings.Join(missing, "; "),
				len(r.syslog), len(r.otlp))
		}
		return nil
	})
}

// unmet returns the names of the checks not met yet, recording in met and printing those met now.
func unmet(checks []logCheck, met map[string]bool, r received, st loggingState) []string {
	var missing []string
	for _, check := range checks {
		if met[check.name] {
			continue
		}
		detail, ok := check.met(r, st)
		if !ok {
			missing = append(missing, check.name)
			continue
		}
		met[check.name] = true
		if detail != "" {
			detail = " (" + detail + ")"
		}
		fmt.Printf("drive: logship check passed: %s%s\n", check.name, detail)
	}
	return missing
}

// validateLogship checks the flags of drive logship's action besides those of the sign-in.
func (o options) validateLogship() error {
	switch {
	case !slices.Contains([]string{logshipAdd, logshipOutage, logshipRecover, logshipRemove}, o.action):
		return errors.New("the action is add, outage, recover or remove")
	case o.dir == "" || o.guestHost == "" || o.tokenFile == "" || o.kitFile == "" || o.passphraseFile == "":
		return errors.New("--dir, --guest-host, --token-file, --kit and --passphrase-file are required")
	}
	return nil
}

// logshipCommand runs one action of the log shipping check against the receivers of drive serve-logs, whose files
// are in --dir.
func logshipCommand(ctx context.Context, o options) error {
	token, err := readSecret(o.tokenFile)
	if err != nil {
		return fmt.Errorf("read the bearer token: %w", err)
	}
	c, err := managerClient(ctx, o)
	if err != nil {
		return err
	}
	if err := c.signIn(ctx, o); err != nil {
		return err
	}
	s := &logshipSession{c: c, o: o, token: token, secrets: []knownSecret{{"the bearer token", token}}}
	switch o.action {
	case logshipAdd:
		err = s.add(ctx)
	case logshipOutage:
		err = s.outage(ctx)
	case logshipRecover:
		err = s.recover(ctx)
	default:
		err = s.remove(ctx)
	}
	if err != nil {
		captureLogship(o)
	}
	return err
}

// captureLogship saves the logs of the collector's and the manager's pods into the directory diag in --dir, for a
// failed action.
func captureLogship(o options) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	dir := filepath.Join(o.dir, "diag")
	k, err := openKit(o)
	if err == nil {
		err = os.MkdirAll(dir, 0o700)
	}
	var cs *kubernetes.Clientset
	if err == nil {
		cs, err = o.forwarded().clientset(k.Kubeconfig)
	}
	if err == nil {
		err = errors.Join(saveLogs(ctx, cs, logship.Namespace, dir, logship.Name), saveLogs(ctx, cs, managerNamespace, dir, "appliance-manager"))
	}
	if err != nil {
		fmt.Printf("drive: could not save every log of the collector and the manager: %v\n", err)
		return
	}
	fmt.Printf("drive: saved the logs of the collector and the manager into %s\n", dir)
}

// add saves both destinations, sends a test record to each and waits until both receivers hold what they should.
// The collector starts reading the manager's log at its end, so the audit entries of the first saves may never
// arrive; add saves the syslog destination again, unchanged, once both deliver, and waits for that entry instead.
func (s *logshipSession) add(ctx context.Context) error {
	ca, err := os.ReadFile(filepath.Join(s.o.dir, logsCAFile))
	if err != nil {
		return fmt.Errorf("read the receivers' CA: %w", err)
	}
	_, syslogPort, err := net.SplitHostPort(s.o.syslogListen)
	if err != nil {
		return err
	}
	_, otlpPort, err := net.SplitHostPort(s.o.otlpListen)
	if err != nil {
		return err
	}
	destinations := []struct {
		name string
		body map[string]any
	}{
		{syslogDestination, map[string]any{
			"protocol": "syslog", "endpoint": net.JoinHostPort(s.o.guestHost, syslogPort), "content": "everything",
			"ca": "custom", "caCertificate": string(ca), "auth": "none",
		}},
		{otlpDestination, map[string]any{
			"protocol": "otlp-http", "endpoint": "https://" + net.JoinHostPort(s.o.guestHost, otlpPort), "content": "audit",
			"ca": "custom", "caCertificate": string(ca), "auth": "bearer", "token": s.token,
		}},
	}
	for _, d := range destinations {
		step(fmt.Sprintf("add log destination %s: %s to %s, %s", d.name, d.body["protocol"], d.body["endpoint"], d.body["content"]))
		if err := s.c.call(ctx, http.MethodPut, destinationPath+d.name, d.body, nil); err != nil {
			return err
		}
	}
	for _, d := range destinations {
		if err := s.sendTest(ctx, d.name); err != nil {
			return err
		}
	}
	step("wait until the receivers hold the records")
	if err := s.waitChecks(ctx, deliveryChecks()); err != nil {
		return err
	}
	resave := destinations[0]
	step("save log destination " + resave.name + " again, unchanged, for an audit entry the collector reads")
	if err := s.c.call(ctx, http.MethodPut, destinationPath+resave.name, resave.body, nil); err != nil {
		return err
	}
	if err := s.waitChecks(ctx, auditChecks()); err != nil {
		return err
	}
	st, err := s.logging(ctx)
	if err != nil {
		return err
	}
	if d, _ := st.destination(otlpDestination); !d.CredentialsSet {
		return errors.New("GET /logging does not show the token of " + otlpDestination + " as set")
	}
	return s.collectorConfigClean(ctx)
}

// sendTest sends a test record to destination name, again while the collector is not ready yet.
func (s *logshipSession) sendTest(ctx context.Context, name string) error {
	step("send a test record to " + name)
	return poll(ctx, logshipTimeout, func() error {
		err := s.c.call(ctx, http.MethodPost, destinationPath+name+"/test", nil, nil)
		var apiErr *apiError
		if errors.As(err, &apiErr) && apiErr.status == http.StatusConflict && apiErr.Code == "collector_not_ready" {
			return err
		}
		if err != nil {
			return stopError{err}
		}
		return nil
	})
}

// collectorConfigClean checks that no ConfigMap of the collector holds the token: the collector reads it from a file.
func (s *logshipSession) collectorConfigClean(ctx context.Context) error {
	k, err := openKit(s.o)
	if err != nil {
		return err
	}
	cs, err := s.o.forwarded().clientset(k.Kubeconfig)
	if err != nil {
		return err
	}
	maps, err := cs.CoreV1().ConfigMaps(logship.Namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return fmt.Errorf("list the collector's ConfigMaps: %w", err)
	}
	for _, m := range maps.Items {
		for key, value := range m.Data {
			if found := leaksIn([]byte(value), s.secrets); len(found) > 0 {
				return fmt.Errorf("ConfigMap %s key %s holds %s", m.Name, key, strings.Join(found, ", "))
			}
		}
	}
	fmt.Printf("drive: logship check passed: the collector's %d ConfigMap(s) hold no token\n", len(maps.Items))
	return nil
}

// outage makes audit entries while the receivers are stopped, keeps the value that marks them in --dir and waits
// until both destinations fail or buffer.
func (s *logshipSession) outage(ctx context.Context) error {
	step("turn debug logging of the manager on and off while the receivers are stopped")
	if err := s.c.call(ctx, http.MethodPut, loggingPath+"/debug/manager", map[string]string{"duration": "15m"}, nil); err != nil {
		return err
	}
	st, err := s.logging(ctx)
	if err != nil {
		return err
	}
	var marker string
	for _, c := range st.Components {
		if c.Component == "manager" && c.DebugUntil != "" {
			until, err := time.Parse(time.RFC3339, c.DebugUntil)
			if err != nil {
				return fmt.Errorf("GET /logging: debugUntil: %w", err)
			}
			marker = `"until":"` + until.UTC().Format(time.RFC3339) + `"`
		}
	}
	if marker == "" {
		return errors.New("GET /logging does not show the manager at debug level")
	}
	if err := s.c.call(ctx, http.MethodDelete, loggingPath+"/debug/manager", nil, nil); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(s.o.dir, outageMarker), []byte(marker), 0o600); err != nil {
		return err
	}
	fmt.Printf("drive: the audit entries made in the outage hold %s\n", marker)
	step("wait until both destinations fail or buffer")
	return s.waitChecks(ctx, outageChecks())
}

// recover waits until the audit entries made in the outage reached both receivers, which run again.
func (s *logshipSession) recover(ctx context.Context) error {
	marker, err := os.ReadFile(filepath.Join(s.o.dir, outageMarker))
	if err != nil {
		return fmt.Errorf("read the outage's marker: %w", err)
	}
	step("wait until the records buffered in the outage arrive")
	return s.waitChecks(ctx, recoveryChecks(string(marker)))
}

// remove deletes both destinations, waits until the collector's DaemonSet is gone and checks that neither the audit export nor
// the manager's logs hold the token.
func (s *logshipSession) remove(ctx context.Context) error {
	for _, name := range []string{syslogDestination, otlpDestination} {
		step("remove log destination " + name)
		if err := s.c.call(ctx, http.MethodDelete, destinationPath+name, nil, nil); err != nil {
			return err
		}
	}
	k, err := openKit(s.o)
	if err != nil {
		return err
	}
	cs, err := s.o.forwarded().clientset(k.Kubeconfig)
	if err != nil {
		return err
	}
	step("wait until the log collector is gone")
	err = poll(ctx, logshipTimeout, func() error {
		st, err := s.logging(ctx)
		if err != nil {
			return err
		}
		if len(st.Destinations) > 0 {
			return errors.New("GET /logging still lists " + st.summary())
		}
		_, err = cs.AppsV1().DaemonSets(logship.Namespace).Get(ctx, logship.Name, metav1.GetOptions{})
		switch {
		case err == nil:
			return fmt.Errorf("DaemonSet %s/%s is still there", logship.Namespace, logship.Name)
		case !apierrors.IsNotFound(err):
			return err
		}
		return nil
	})
	if err != nil {
		return err
	}
	fmt.Printf("drive: logship check passed: DaemonSet %s/%s is gone\n", logship.Namespace, logship.Name)
	for _, name := range []string{syslogLogFile, otlpLogFile} {
		data, err := os.ReadFile(filepath.Join(s.o.dir, name))
		if err != nil {
			return err
		}
		if found := leaksIn(data, s.secrets); len(found) > 0 {
			return fmt.Errorf("the records in %s hold %s", name, strings.Join(found, ", "))
		}
	}
	fmt.Println("drive: logship check passed: the records received hold no token")
	if err := s.c.checkAuditExport(ctx, s.o.dir, s.secrets); err != nil {
		return err
	}
	fmt.Println("drive: logship check passed: the audit export holds no token")
	return s.o.forwarded().checkManager(ctx, k.Kubeconfig, s.token)
}
