package firstboot

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/OmniTrustILM/appliance-ng/internal/auth"
	"github.com/OmniTrustILM/appliance-ng/internal/machineconfig"
	"github.com/OmniTrustILM/appliance-ng/internal/setup"
	"github.com/OmniTrustILM/appliance-ng/internal/talos"
)

// bridgeFile returns a hand-over file with a setup certificate for 127.0.0.1 and the certificate's DER encoding.
func bridgeFile(t *testing.T, startedAt time.Time) ([]byte, []byte) {
	t.Helper()
	cert, _, err := setup.SelfSigned([]string{"127.0.0.1"})
	if err != nil {
		t.Fatal(err)
	}
	key, err := x509.MarshalPKCS8PrivateKey(cert.PrivateKey)
	if err != nil {
		t.Fatal(err)
	}
	h := setup.HandoverFile{Version: setup.HandoverVersion, StartedAt: startedAt, TLS: &setup.HandoverTLS{
		CertPEM: string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Certificate[0]})),
		KeyPEM:  string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: key})),
	}}
	data, err := json.Marshal(h)
	if err != nil {
		t.Fatal(err)
	}
	return data, cert.Certificate[0]
}

// testListener opens listeners on 127.0.0.1 and records them, so that a test can tell whether they were opened and
// closed.
type testListener struct {
	mu     sync.Mutex
	err    error
	opened []*recordedListener
	// onClose is called when a listener closes.
	onClose func()
}

type recordedListener struct {
	net.Listener
	owner  *testListener
	once   sync.Once
	closed bool
}

func (l *recordedListener) Close() error {
	l.once.Do(func() {
		l.owner.mu.Lock()
		l.closed = true
		onClose := l.owner.onClose
		l.owner.mu.Unlock()
		if onClose != nil {
			onClose()
		}
	})
	return l.Listener.Close()
}

func (tl *testListener) listen() (net.Listener, error) {
	tl.mu.Lock()
	defer tl.mu.Unlock()
	if tl.err != nil {
		tl.opened = append(tl.opened, nil)
		return nil, tl.err
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	rl := &recordedListener{Listener: ln, owner: tl}
	tl.opened = append(tl.opened, rl)
	return rl, nil
}

func (tl *testListener) calls() int {
	tl.mu.Lock()
	defer tl.mu.Unlock()
	return len(tl.opened)
}

func (tl *testListener) allClosed() bool {
	tl.mu.Lock()
	defer tl.mu.Unlock()
	for _, l := range tl.opened {
		if l != nil && !l.closed {
			return false
		}
	}
	return true
}

func (tl *testListener) addr(t *testing.T) string {
	t.Helper()
	tl.mu.Lock()
	defer tl.mu.Unlock()
	if len(tl.opened) == 0 || tl.opened[0] == nil {
		t.Fatal("no listener opened")
	}
	return tl.opened[0].Addr().String()
}

func discardLog() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// startBridge serves a bridge for store and the console files with a fresh certificate and returns a client that trusts it.
func startBridge(t *testing.T, store *StatusStore, startedAt time.Time, files fs.FS) (*http.Client, string, []byte) {
	t.Helper()
	file, der := bridgeFile(t, startedAt)
	tl := &testListener{}
	b, err := newBridge(file, store, files, tl.listen, discardLog())
	if err != nil || b == nil {
		t.Fatalf("newBridge = %v, %v, want a bridge", b, err)
	}
	t.Cleanup(b.Close)
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(cert)
	transport := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}}
	t.Cleanup(transport.CloseIdleConnections)
	return &http.Client{Transport: transport, Timeout: 5 * time.Second}, "https://" + tl.addr(t), der
}

func TestBridgeServesReadiness(t *testing.T) {
	store := NewStatusStore()
	store.set(StateBootstrapping, "", "checking etcd")
	client, base, der := startBridge(t, store, time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC), nil)

	resp, err := client.Get(base + auth.APIBase + "/readiness")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d, want 200", resp.StatusCode)
	}
	const want = `{"signIn":false,"stage":"bootstrapping","startedAt":"2026-12-14T10:00:00Z"}`
	if got := strings.TrimSpace(string(body)); got != want {
		t.Errorf("body %s, want %s", got, want)
	}
	for header, value := range map[string]string{
		"Content-Type": "application/json", "Cache-Control": "no-store", "X-Content-Type-Options": "nosniff",
	} {
		if got := resp.Header.Get(header); got != value {
			t.Errorf("%s %q, want %q", header, got, value)
		}
	}
	if peer := resp.TLS.PeerCertificates; len(peer) == 0 || !bytes.Equal(peer[0].Raw, der) {
		t.Error("served certificate is not the hand-over certificate")
	}
}

func TestBridgeOmitsAnUnknownStartTime(t *testing.T) {
	store := NewStatusStore()
	store.set(StateInstalling, "", "")
	client, base, _ := startBridge(t, store, time.Time{}, nil)

	resp, err := client.Get(base + auth.APIBase + "/readiness")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(resp.Body)
	if got := strings.TrimSpace(string(body)); got != `{"signIn":false,"stage":"installing"}` {
		t.Errorf("body %s, want no startedAt", got)
	}
}

func TestBridgeAnswersOtherAPIPathsWithNotFound(t *testing.T) {
	client, base, _ := startBridge(t, NewStatusStore(), time.Now(), nil)
	for _, path := range []string{auth.APIBase + "/status", auth.APIBase + "/setup/state"} {
		resp, err := client.Get(base + path)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Errorf("GET %s = %d, want 404", path, resp.StatusCode)
		}
		if !strings.Contains(string(body), `"not_found"`) {
			t.Errorf("GET %s body %s, want a not_found error", path, body)
		}
		for header, value := range map[string]string{
			"Content-Type": "application/json", "Cache-Control": "no-store", "X-Content-Type-Options": "nosniff",
		} {
			if got := resp.Header.Get(header); got != value {
				t.Errorf("GET %s %s %q, want %q", path, header, got, value)
			}
		}
	}
}

func TestBridgeServesTheInstallPage(t *testing.T) {
	files := fstest.MapFS{"index.html": {Data: []byte("<html>install</html>")}}
	client, base, _ := startBridge(t, NewStatusStore(), time.Now(), files)
	resp, err := client.Get(base + auth.BasePath + "/setup/")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "install") {
		t.Errorf("GET /appliance/setup/ = %d %q, want 200 with the index", resp.StatusCode, body)
	}
}

func TestBridgeFailsTheManagerHealthCheck(t *testing.T) {
	files := fstest.MapFS{"index.html": {Data: []byte("<html>install</html>")}}
	client, base, _ := startBridge(t, NewStatusStore(), time.Now(), files)
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Get(base + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("GET /healthz = %d, want 503", resp.StatusCode)
	}
}

func TestBridgeServesNoPagesWithoutFiles(t *testing.T) {
	client, base, _ := startBridge(t, NewStatusStore(), time.Now(), nil)
	resp, err := client.Get(base + auth.BasePath + "/setup/")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("GET /appliance/setup/ = %d, want 404", resp.StatusCode)
	}
}

func TestBridgeWithoutTLSDoesNotStart(t *testing.T) {
	tl := &testListener{}
	b, err := newBridge([]byte(`{"version":1}`), NewStatusStore(), nil, tl.listen, discardLog())
	if b != nil || err != nil {
		t.Errorf("newBridge = %v, %v, want nil, nil", b, err)
	}
	if tl.calls() != 0 {
		t.Error("listener opened for a file without a certificate")
	}
}

func TestBridgeCloseIsIdempotent(t *testing.T) {
	var nilBridge *bridge
	nilBridge.Close()

	file, _ := bridgeFile(t, time.Now())
	tl := &testListener{}
	b, err := newBridge(file, NewStatusStore(), nil, tl.listen, discardLog())
	if err != nil {
		t.Fatal(err)
	}
	b.Close()
	b.Close()
	if !tl.allClosed() {
		t.Error("listener still open after Close")
	}
}

func TestStageOf(t *testing.T) {
	tests := map[State]string{
		"":                     "installing",
		StateWaitingForAddress: "applying",
		StateSetup:             "applying",
		StateConfiguring:       "applying",
		StateInstalling:        "installing",
		StateBootstrapping:     "bootstrapping",
		StateHandover:          "handover",
		StateAddons:            "handover",
		StatePlatform:          "handover",
		StateReady:             "handover",
		StateJoined:            "handover",
	}
	for state, want := range tests {
		if got := stageOf(state); got != want {
			t.Errorf("stageOf(%q) = %q, want %q", state, got, want)
		}
	}
}

// bridgeRunner returns a runner for node that opens bridges on tl.
func TestBridgeOpensOnceTheNodeAnswers(t *testing.T) {
	file, _ := bridgeFile(t, time.Now())
	node := &fakeNode{handover: file, handoverErr: errors.New("machined is starting")}
	tl := &testListener{}
	r := bridgeRunner(node, tl)
	t.Cleanup(r.closeBridge)
	ctx := context.Background()

	r.tryBridge(ctx)
	if r.bridge != nil {
		t.Fatal("bridge opened without the hand-over file")
	}
	node.mu.Lock()
	node.handoverErr, node.markedErr = nil, errors.New("META is not readable")
	node.mu.Unlock()
	r.tryBridge(ctx)
	if r.bridge != nil {
		t.Fatal("bridge opened while the node may have been ready")
	}
	node.mu.Lock()
	node.markedErr = nil
	node.mu.Unlock()
	r.tryBridge(ctx)
	if r.bridge == nil {
		t.Fatal("bridge not opened once the node answered")
	}
}

func TestBridgeIsNotTriedAgainOnceSettled(t *testing.T) {
	file, _ := bridgeFile(t, time.Now())
	node := &fakeNode{handover: file, marked: true}
	r := bridgeRunner(node, &testListener{})
	r.tryBridge(context.Background())
	node.mu.Lock()
	node.marked = false
	node.mu.Unlock()
	r.tryBridge(context.Background())
	if r.bridge != nil {
		t.Error("bridge opened after the node was known to have been ready")
	}
}

func bridgeRunner(node *fakeNode, tl *testListener) *runner {
	return &runner{s: NewStatusStore(), d: Deps{
		Node: node, BridgeListen: tl.listen, Log: discardLog(), Manager: []byte(testManager),
		HostName: testHostName, ILMVersion: testILMVersion,
	}}
}

func TestOpenBridgeSkipsReadyNode(t *testing.T) {
	file, _ := bridgeFile(t, time.Now())
	tests := map[string]*fakeNode{
		"ready":      {marked: true},
		"unreadable": {markedErr: errors.New("META unreadable")},
	}
	for name, node := range tests {
		t.Run(name, func(t *testing.T) {
			tl := &testListener{}
			r := bridgeRunner(node, tl)
			r.openBridge(context.Background(), file)
			t.Cleanup(r.closeBridge)
			if tl.calls() != 0 || r.bridge != nil {
				t.Error("bridge opened on a node that may have been ready")
			}
		})
	}
}

func TestOpenBridgeOnce(t *testing.T) {
	file, _ := bridgeFile(t, time.Now())
	tl := &testListener{}
	r := bridgeRunner(&fakeNode{}, tl)
	t.Cleanup(r.closeBridge)
	r.openBridge(context.Background(), file)
	r.openBridge(context.Background(), file)
	if tl.calls() != 1 || r.bridge == nil {
		t.Errorf("listener opened %d times, want one open bridge", tl.calls())
	}
}

func TestBridgeBindFailureIsIgnored(t *testing.T) {
	file, _ := bridgeFile(t, time.Now())
	node := &fakeNode{stage: talos.StageMaintenance, stageAfter: talos.StageRunning, addrs: [][]netip.Prefix{globalAddr}}
	h := newHarness(node, nil)
	h.wizard.in.Handover = file
	tl := &testListener{err: errors.New("address in use")}
	h.deps.BridgeListen = tl.listen
	h.start(t)

	eventually(t, "the bootstrap", func() bool { return node.snapshot().bootstrapCalls > 0 })
	if tl.calls() == 0 {
		t.Error("the bridge never tried to listen")
	}
}

func TestRunOpensBridgeAfterWizardAndClosesItOnHandover(t *testing.T) {
	file, _ := bridgeFile(t, time.Now())
	node := &fakeNode{stage: talos.StageMaintenance, stageAfter: talos.StageRunning, addrs: [][]netip.Prefix{globalAddr},
		kubeconfig: []byte("kubeconfig")}
	h := newHarness(node, nil)
	h.wizard.in.Handover = file
	tl := &testListener{}
	h.deps.BridgeListen = tl.listen
	h.start(t)

	eventually(t, "the manager applied", func() bool { applied, _, _ := h.cluster.snapshot(); return len(applied) > 0 })
	h.stop(t)
	if tl.calls() != 1 || !tl.allClosed() {
		t.Errorf("listener opened %d times, closed %v; want opened once and closed", tl.calls(), tl.allClosed())
	}
}

func TestRunOpensBridgeFromTheHandoverFileOnStart(t *testing.T) {
	file, _ := bridgeFile(t, time.Now())
	node := &fakeNode{stage: talos.StageBooting, configured: true, handover: file, kubeconfig: []byte("kubeconfig"),
		addrs: [][]netip.Prefix{globalAddr}}
	h := newHarness(node, nil)
	tl := &testListener{}
	h.deps.BridgeListen = tl.listen
	h.start(t)

	eventually(t, "the manager applied", func() bool { applied, _, _ := h.cluster.snapshot(); return len(applied) > 0 })
	if tl.calls() != 1 || !tl.allClosed() {
		t.Errorf("listener opened %d times, closed %v; want opened once and closed", tl.calls(), tl.allClosed())
	}
}

// portCheckWizard fails the test when wizard part 1 runs while a bridge holds the setup port.
type portCheckWizard struct {
	*fakeWizard
	t  *testing.T
	tl *testListener
}

func (w portCheckWizard) Run(ctx context.Context, ip netip.Addr, show func([]string)) (machineconfig.Input, error) {
	if !w.tl.allClosed() {
		w.t.Error("wizard part 1 runs while the bridge holds the setup port")
	}
	return w.fakeWizard.Run(ctx, ip, show)
}

func TestRunFreesTheSetupPortWhenTheWizardRunsAgain(t *testing.T) {
	file, _ := bridgeFile(t, time.Now())
	node := &fakeNode{stage: talos.StageMaintenance, stageAfter: talos.StageRunning, addrs: [][]netip.Prefix{globalAddr},
		kubeconfig: []byte("kubeconfig"), applyErrs: []error{status.Error(codes.InvalidArgument, "invalid configuration")}}
	h := newHarness(node, nil)
	h.wizard.in.Handover = file
	tl := &testListener{}
	h.deps.BridgeListen = tl.listen
	h.deps.Wizard = portCheckWizard{fakeWizard: h.wizard, t: t, tl: tl}
	h.start(t)

	eventually(t, "the manager applied", func() bool { applied, _, _ := h.cluster.snapshot(); return len(applied) > 0 })
	h.stop(t)
	if tl.calls() != 2 || !tl.allClosed() {
		t.Errorf("listener opened %d times, closed %v; want opened for each answer and closed", tl.calls(), tl.allClosed())
	}
}

func TestBridgeReadinessNeverGoesBack(t *testing.T) {
	store := NewStatusStore()
	client, base, _ := startBridge(t, store, time.Time{}, nil)
	stage := func() string {
		t.Helper()
		resp, err := client.Get(base + auth.APIBase + "/readiness")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		var r readiness
		if err := json.NewDecoder(resp.Body).Decode(&r); err != nil {
			t.Fatal(err)
		}
		return r.Stage
	}
	for _, step := range []struct {
		state State
		want  string
	}{
		{"", "installing"},
		{StateBootstrapping, "bootstrapping"},
		{StateInstalling, "bootstrapping"},
		{StateHandover, "handover"},
	} {
		store.set(step.state, "", "")
		if got := stage(); got != step.want {
			t.Errorf("state %q: stage %s, want %s", step.state, got, step.want)
		}
	}
}
