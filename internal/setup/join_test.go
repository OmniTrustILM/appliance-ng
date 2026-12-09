package setup

import (
	"context"
	"crypto/rand"
	"errors"
	"log/slog"
	"net/http"
	"net/netip"
	"runtime"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/OmniTrustILM/appliance-ng/internal/diskkey"
	"github.com/OmniTrustILM/appliance-ng/internal/machineconfig"
	"github.com/OmniTrustILM/appliance-ng/internal/talos"
)

const gb = 1000 * 1000 * 1000

func testInfo(context.Context) (NodeInfo, error) {
	nw, _ := testNetwork(context.Background())
	return NodeInfo{
		Release:  "0.2.0",
		Arch:     "arm64",
		Hardware: talos.Hardware{CPUs: 4, MemoryBytes: 8 << 30},
		Disks: []talos.Disk{
			{ID: "sys", DevPath: "/dev/vda", SizeBytes: 50 * gb, System: true},
			{ID: "ilm-data", DevPath: "/dev/vdb", SizeBytes: 100 * gb, Empty: true, Probed: true},
		},
		Network:           nw,
		PCRKeyFingerprint: "AA:BB",
	}, nil
}

// joinConfig is a machine configuration a cluster could send: it loads and names a cluster endpoint.
func joinConfig(t *testing.T) string {
	t.Helper()
	passphrase, err := diskkey.New()
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := machineconfig.Generate(machineconfig.Input{
		ClusterName: "ilm", NodeIP: "10.0.2.100", InstallerImage: "registry.example/installer:v1", Passphrase: passphrase,
	})
	if err != nil {
		t.Fatal(err)
	}
	return string(cfg)
}

// TestJoinInfoHasNoSecrets: the cluster reads the node after the setup code, and nothing it reads is secret.
func TestJoinInfoHasNoSecrets(t *testing.T) {
	s := newTestServer(t)
	b := s.browser(t)
	b.expect(http.MethodGet, "/appliance/api/v1/setup/join/info", nil, http.StatusUnauthorized)

	b.enterCode(s.display)
	rec := b.do(http.MethodGet, "/appliance/api/v1/setup/join/info", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET join info = %d: %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, want := range []string{`"release":"0.2.0"`, `"arch":"arm64"`, `"installed":false`, `"cpus":4`, `"memoryBytes":8589934592`,
		`"link":"eth0"`, `"address":"10.0.2.15/24"`, `"id":"ilm-data"`, `"data":true`, `"pcrKeyFingerprint":"AA:BB"`} {
		if !strings.Contains(body, want) {
			t.Errorf("join info %s lacks %s", body, want)
		}
	}
	for _, secret := range []string{s.display, strings.ReplaceAll(s.display, "-", ""), b.csrf, b.cookie.Value} {
		if strings.Contains(body, secret) || strings.Contains(s.log.String(), secret) {
			t.Errorf("the join info or the log holds a secret: %s", body)
		}
	}
}

// TestJoinInfoSingleDisk: without a disk of its own for the data volume, the system disk takes it.
func TestJoinInfoSingleDisk(t *testing.T) {
	s := newTestServer(t)
	s.wizard.deps.Info = func(ctx context.Context) (NodeInfo, error) {
		info, err := testInfo(ctx)
		info.Disks = info.Disks[:1]
		return info, err
	}
	b := s.browser(t)
	b.enterCode(s.display)
	rec := b.do(http.MethodGet, "/appliance/api/v1/setup/join/info", nil)
	if body := rec.Body.String(); rec.Code != http.StatusOK || !strings.Contains(body, `{"data":true,"devPath":"/dev/vda"`) {
		t.Errorf("GET join info = %d %s, want the system disk to take the data volume", rec.Code, body)
	}
}

func TestJoinInfoUnavailable(t *testing.T) {
	s := newTestServer(t)
	s.wizard.deps.Info = func(context.Context) (NodeInfo, error) { return NodeInfo{}, errors.New("machined unavailable") }
	b := s.browser(t)
	b.enterCode(s.display)
	b.expect(http.MethodGet, "/appliance/api/v1/setup/join/info", nil, http.StatusInternalServerError)
}

// TestSetupJoin: a join takes the setup code with the wizard's lock-out, applies the configuration with the join
// request once and closes the wizard.
func TestSetupJoin(t *testing.T) {
	s := newTestServer(t)
	b := s.browser(t)
	b.enterCode(s.display)
	config := joinConfig(t)

	b.expect(http.MethodPost, "/appliance/api/v1/setup/join", map[string]string{"code": s.display}, http.StatusBadRequest)
	out := b.expect(http.MethodPost, "/appliance/api/v1/setup/join", map[string]string{"code": "WRONG-CODE0", "config": config}, http.StatusUnauthorized)
	if out["code"] != "invalid_code" {
		t.Errorf("wrong code answered %v", out)
	}
	rec := b.do(http.MethodPost, "/appliance/api/v1/setup/join", map[string]string{"code": s.display, "config": "machine: [not a configuration"})
	if rec.Code != http.StatusBadRequest || strings.Contains(rec.Body.String(), "not a configuration") {
		t.Errorf("invalid configuration answered %d %s", rec.Code, rec.Body.String())
	}

	b.expect(http.MethodPost, "/appliance/api/v1/setup/join", map[string]string{"code": s.display, "config": config}, http.StatusAccepted)
	select {
	case in := <-s.applied:
		if !strings.Contains(string(in.Join), machineconfig.JoinPath) || in.Handover != nil {
			t.Errorf("applied %d bytes without the join request", len(in.Join))
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the configuration was not applied")
	}
	if strings.Contains(s.log.String(), "BEGIN") || strings.Contains(s.log.String(), s.display) {
		t.Errorf("the log holds the configuration or the code: %s", s.log.String())
	}

	b.expect(http.MethodPost, "/appliance/api/v1/setup/join", map[string]string{"code": s.display, "config": config}, http.StatusConflict)
	b.expect(http.MethodPut, "/appliance/api/v1/setup/mode", map[string]string{"mode": "new"}, http.StatusConflict)
	if step := b.step(); step != "applying" {
		t.Errorf("step %s after the join, want applying", step)
	}
}

func TestSetupJoinLocksOutGuesses(t *testing.T) {
	s := newTestServer(t)
	b := s.browser(t)
	b.enterCode(s.display)
	config := joinConfig(t)
	for range 5 {
		b.expect(http.MethodPost, "/appliance/api/v1/setup/join", map[string]string{"code": "WRONG-CODE0", "config": config}, http.StatusUnauthorized)
	}
	out := b.expect(http.MethodPost, "/appliance/api/v1/setup/join", map[string]string{"code": s.display, "config": config}, http.StatusUnauthorized)
	if out["retryAfter"] == nil {
		t.Errorf("the right code passed the lock-out: %v", out)
	}
	// The lock-out is the wizard's: a new session is refused too.
	other := s.browser(t)
	other.expect(http.MethodPost, "/appliance/api/v1/setup/code", map[string]string{"code": s.display}, http.StatusUnauthorized)
}

func TestSetupJoinRefusedOnceApplied(t *testing.T) {
	s := newTestServer(t)
	b := s.browser(t)
	b.enterCode(s.display)
	b.enrol()
	b.expect(http.MethodPut, "/appliance/api/v1/setup/node", staticNode(), http.StatusNoContent)
	b.expect(http.MethodPost, "/appliance/api/v1/setup/apply", nil, http.StatusAccepted)
	<-s.applied
	b.expect(http.MethodPost, "/appliance/api/v1/setup/join", map[string]string{"code": s.display, "config": joinConfig(t)}, http.StatusConflict)
}

// TestWizardReportsTheNode: the wizard reports the node at its address with the release it runs.
func TestWizardReportsTheNode(t *testing.T) {
	code, _ := NewCode(rand.Reader)
	newWizard := func() *Wizard {
		return &Wizard{
			Code: code, Version: "0.2.0", Console: fstest.MapFS{}, Log: slog.New(slog.DiscardHandler),
			Network:  func(context.Context, netip.Addr) (talos.Network, error) { return testNetwork(context.Background()) },
			Hardware: func(context.Context) (talos.Hardware, error) { return talos.Hardware{CPUs: 2, Installed: true}, nil },
			Disks: func(_ context.Context, selector string) ([]talos.Disk, error) {
				if selector != machineconfig.InstallDiskSelector {
					t.Errorf("disks listed with %q", selector)
				}
				return []talos.Disk{{DevPath: "/dev/vda"}}, nil
			},
		}
	}
	info, err := newWizard().info(netip.MustParseAddr("10.0.2.15"))(context.Background())
	if err != nil || info.Release != "0.2.0" || info.Arch != runtime.GOARCH || info.Hardware.CPUs != 2 || len(info.Disks) != 1 || info.Network.Link != "eth0" {
		t.Errorf("info %+v, %v", info, err)
	}
	for name, fail := range map[string]func(*Wizard){
		"network": func(w *Wizard) {
			w.Network = func(context.Context, netip.Addr) (talos.Network, error) { return talos.Network{}, errors.New("down") }
		},
		"hardware": func(w *Wizard) {
			w.Hardware = func(context.Context) (talos.Hardware, error) { return talos.Hardware{}, errors.New("down") }
		},
		"disks": func(w *Wizard) {
			w.Disks = func(context.Context, string) ([]talos.Disk, error) { return nil, errors.New("down") }
		},
	} {
		w := newWizard()
		fail(w)
		if _, err := w.info(netip.MustParseAddr("10.0.2.15"))(context.Background()); err == nil || !strings.Contains(err.Error(), name) {
			t.Errorf("info without the %s: %v", name, err)
		}
	}
}
