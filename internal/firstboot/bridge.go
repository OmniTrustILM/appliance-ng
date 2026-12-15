package firstboot

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/OmniTrustILM/appliance-ng/internal/auth"
	"github.com/OmniTrustILM/appliance-ng/internal/console"
	"github.com/OmniTrustILM/appliance-ng/internal/setup"
)

// bridgeShutdownTimeout is how long the bridge waits for open requests when it closes.
const bridgeShutdownTimeout = 5 * time.Second

// bridge answers the setup readiness on the setup port with the setup certificate while first boot installs the node,
// from when wizard part 1 frees the port until the Appliance Manager takes it over.
type bridge struct {
	srv  *http.Server
	log  *slog.Logger
	done chan struct{}
	once sync.Once
}

// readiness is what the bridge answers; it matches the Appliance Manager's readiness before sign-in.
type readiness struct {
	SignIn    bool      `json:"signIn"`
	Stage     string    `json:"stage"`
	StartedAt time.Time `json:"startedAt,omitzero"`
}

// newBridge serves the readiness of store and, when files is not nil, the console pages on the listener listen opens,
// with the setup certificate of the hand-over file, so that a reloaded install page still loads. It returns nil when
// the file holds no certificate. Errors never quote the file: it holds the hand-over.
func newBridge(file []byte, store *StatusStore, files fs.FS, listen func() (net.Listener, error), log *slog.Logger) (*bridge, error) {
	var h setup.HandoverFile
	if err := json.Unmarshal(file, &h); err != nil {
		return nil, errors.New("read the hand-over file failed")
	}
	if h.TLS == nil {
		return nil, nil
	}
	cert, err := tls.X509KeyPair([]byte(h.TLS.CertPEM), []byte(h.TLS.KeyPEM))
	if err != nil {
		return nil, errors.New("read the setup certificate failed")
	}
	ln, err := listen()
	if err != nil {
		return nil, fmt.Errorf("listen: %w", err)
	}
	startedAt := h.StartedAt.UTC()
	stages := &stageLatch{}
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+auth.APIBase+"/readiness", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		stage := stages.forward(stageOf(store.Get().State))
		_ = json.NewEncoder(w).Encode(readiness{Stage: stage, StartedAt: startedAt})
	})
	// Every other API path answers 404, so that none of them falls through to the pages.
	mux.HandleFunc(auth.APIBase+"/", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		auth.WriteError(w, http.StatusNotFound, "not_found", "The appliance is installing.")
	})
	// The manager's probes ask this path on the same port: they must fail until the manager serves it itself.
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "installing", http.StatusServiceUnavailable)
	})
	if files != nil {
		console.Mount(mux, files)
	}
	// The status server's timeouts, with a private mux that serves the readiness and the pages.
	srv := NewServer("", store)
	srv.Handler = mux
	srv.TLSConfig = &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12}
	// Browsers that do not trust the self-signed certificate yet fail their handshakes; those are logged at debug level.
	srv.ErrorLog = slog.NewLogLogger(log.Handler(), slog.LevelDebug)
	b := &bridge{srv: srv, log: log, done: make(chan struct{})}
	go func() {
		defer close(b.done)
		if err := srv.ServeTLS(ln, "", ""); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Warn("setup readiness server stopped", "error", err)
		}
	}()
	log.Info("serving the setup readiness", "address", ln.Addr().String())
	return b, nil
}

// Close stops the bridge and frees its port. It is safe to call more than once and on a nil bridge.
func (b *bridge) Close() {
	if b == nil {
		return
	}
	b.once.Do(func() {
		ctx, cancel := context.WithTimeout(context.Background(), bridgeShutdownTimeout)
		defer cancel()
		if err := b.srv.Shutdown(ctx); err != nil {
			_ = b.srv.Close()
		}
		<-b.done
		b.log.Info("stopped serving the setup readiness")
	})
}

// installStages are the stages the readiness reports, in the order the install passes them.
var installStages = []string{"applying", "installing", "bootstrapping", "handover"}

// stageLatch keeps the furthest stage the readiness reported during this boot. While Kubernetes starts, Talos can
// report another stage or fail a check, and the first-boot state then falls back to installing for a moment.
type stageLatch struct {
	mu       sync.Mutex
	furthest int
}

// forward returns stage, or the furthest stage reported before when stage comes earlier in the install.
func (l *stageLatch) forward(stage string) string {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.furthest = max(l.furthest, slices.Index(installStages, stage))
	return installStages[l.furthest]
}

// stageOf returns the install stage the readiness reports for the first-boot state s.
func stageOf(s State) string {
	switch s {
	case StateWaitingForAddress, StateSetup, StateConfiguring:
		return "applying"
	case "", StateInstalling:
		// The bridge serves only after the install reboot: a state not known yet is still the install.
		return "installing"
	case StateBootstrapping:
		return "bootstrapping"
	default:
		return "handover"
	}
}

// openBridge serves the setup readiness from the hand-over file on a node that has never been ready, unless it serves
// it already, closed it for good, or has no listener for it. A failure is logged: the setup goes on without it. It
// reports settled false only when it could not tell whether the node has been ready, so that a caller tries again.
func (r *runner) openBridge(ctx context.Context, file []byte) (settled bool) {
	if r.bridge != nil || r.bridgeClosed || r.d.BridgeListen == nil || file == nil {
		return true
	}
	wasReady, err := r.d.Node.WasReady(ctx)
	if err != nil {
		r.d.Log.Debug("not serving the setup readiness yet: cannot tell whether the node was ready", "error", err)
		return false
	}
	if wasReady {
		return true
	}
	b, err := newBridge(file, r.s, r.d.ConsoleFiles, r.d.BridgeListen, r.d.Log)
	if err != nil {
		r.d.Log.Warn("could not serve the setup readiness", "error", err)
		return true
	}
	r.bridge = b
	return true
}

// tryBridge opens the bridge from the hand-over file after the install reboot. It tries again on each call until the
// file and the node's readiness could be read, since the node may not answer right after the reboot.
func (r *runner) tryBridge(ctx context.Context) {
	if r.bridgeSettled {
		return
	}
	file, err := r.handoverFile(ctx)
	if err != nil {
		r.d.Log.Debug("not serving the setup readiness yet", "error", err)
		return
	}
	r.bridgeSettled = r.openBridge(ctx, file)
}

// stopBridge stops the bridge and frees the setup port; a later openBridge may serve it again.
func (r *runner) stopBridge() {
	r.bridge.Close()
	r.bridge = nil
}

// closeBridge stops the bridge for the rest of the process, so that the Appliance Manager gets the setup port.
func (r *runner) closeBridge() {
	r.stopBridge()
	r.bridgeClosed = true
}
