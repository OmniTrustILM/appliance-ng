package support

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"filippo.io/age"
	"k8s.io/apimachinery/pkg/runtime"
	clienttesting "k8s.io/client-go/testing"

	"github.com/OmniTrustILM/appliance-ng/api/v1alpha1"
	"github.com/OmniTrustILM/appliance-ng/internal/audit"
	"github.com/OmniTrustILM/appliance-ng/internal/talos"
)

type fakeAudit struct{ entries []audit.Entry }

func (f fakeAudit) Range(from, to time.Time, fn func(audit.Entry) error) error {
	for _, e := range f.entries {
		if !e.Time.Before(from) && e.Time.Before(to) {
			if err := fn(e); err != nil {
				return err
			}
		}
	}
	return nil
}

// clock is a settable time source.
type clock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *clock) Add(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// testDeps returns dependencies whose Kubernetes cluster has one pod whose log is podLog.
func testDeps(t *testing.T, podLog string) CollectorDeps {
	t.Helper()
	now := time.Now()
	k, cs := newSource([]runtime.Object{testPod("cert-manager", "cm-1", now, running("core"))}, nil)
	cs.PrependReactor("get", "pods", func(a clienttesting.Action) (bool, runtime.Object, error) {
		if a.GetSubresource() != "log" {
			return false, nil, nil
		}
		return true, &runtime.Unknown{Raw: []byte(podLog)}, nil
	})
	return CollectorDeps{
		Dir: t.TempDir(),
		Now: time.Now,
		Name: func(context.Context) (string, error) {
			return "ilm", nil
		},
		Appliance: func(context.Context) (*v1alpha1.Appliance, error) {
			return &v1alpha1.Appliance{Spec: v1alpha1.ApplianceSpec{Cluster: v1alpha1.ClusterSpec{
				Nodes: []v1alpha1.ClusterNode{{HostName: "ilm"}},
			}}}, nil
		},
		Versions: func(context.Context) (map[string]string, error) {
			return map[string]string{"appliance": "0.1.0"}, nil
		},
		Known: func(context.Context) ([][]byte, error) { return nil, nil },
		Kube:  func(context.Context) (KubeSource, error) { return k, nil },
		Talos: diagnosticsOf(&fakeDiagnostics{node: "ilm"}),
		Audit: fakeAudit{entries: []audit.Entry{
			{Time: now.Add(-time.Hour), User: "admin", Action: "login", Result: "success"},
			{Time: now.Add(-48 * time.Hour), User: "admin", Action: "old", Result: "success"},
		}},
	}
}

// waitFor polls cond until it holds or a few seconds pass.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func waitSettled(t *testing.T, c *Collector) Status {
	t.Helper()
	waitFor(t, "the bundle to finish", func() bool { return c.Status().State != StateRunning })
	return c.Status()
}

func readBundle(t *testing.T, c *Collector, decrypt age.Identity) (map[string]string, Manifest) {
	t.Helper()
	f, _, _, err := c.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	var r io.Reader = f
	if decrypt != nil {
		if r, err = age.Decrypt(f, decrypt); err != nil {
			t.Fatal(err)
		}
	}
	gz, err := gzip.NewReader(r)
	if err != nil {
		t.Fatal(err)
	}
	root := strings.TrimSuffix(strings.TrimSuffix(c.Status().FileName, ".age"), ".tar.gz") + "/"
	files := map[string]string{}
	tr := tar.NewReader(gz)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(h.Name, root) {
			t.Errorf("%s is outside %s", h.Name, root)
		}
		body, err := io.ReadAll(tr)
		if err != nil {
			t.Fatal(err)
		}
		files[h.Name] = string(body)
	}
	var m Manifest
	if err := json.Unmarshal([]byte(files[root+"manifest.json"]), &m); err != nil {
		t.Fatalf("manifest: %v", err)
	}
	return files, m
}

// inBundle returns the body of the file whose path in the archive ends with name.
func inBundle(files map[string]string, name string) (string, bool) {
	for k, v := range files {
		if strings.HasSuffix(k, "/"+name) {
			return v, true
		}
	}
	return "", false
}

func TestCollectorProducesBundle(t *testing.T) {
	c := NewCollector(testDeps(t, "core started\n"))
	if err := c.Start(context.Background(), Options{Window: "24h"}); err != nil {
		t.Fatal(err)
	}
	st := waitSettled(t, c)
	if st.State != StateReady || st.SizeBytes <= 0 || st.Progress != 100 || st.Error != "" {
		t.Fatalf("status = %+v, want ready with a size", st)
	}
	if !strings.HasPrefix(st.FileName, "appliance-support-ilm-") || !strings.HasSuffix(st.FileName, ".tar.gz") {
		t.Errorf("file name %q", st.FileName)
	}
	files, m := readBundle(t, c, nil)
	for _, name := range []string{"appliance/appliance.json", "audit/appliance-audit.jsonl", "kubernetes/cert-manager/pods.json", "logs/cert-manager/cm-1/core.log", "talos/ilm/services.yaml"} {
		if _, ok := inBundle(files, name); !ok {
			t.Errorf("%s missing; have %v", name, keys(files))
		}
	}
	if body, _ := inBundle(files, "appliance/appliance.json"); !strings.Contains(body, `"hostName": "ilm"`) {
		t.Errorf("appliance.json = %s", body)
	}
	body, _ := inBundle(files, "audit/appliance-audit.jsonl")
	if !strings.Contains(body, `"action":"login"`) || strings.Contains(body, `"action":"old"`) {
		t.Errorf("audit = %s, want the entries of the window only", body)
	}
	if m.Appliance != "ilm" || m.Window != "24h" || m.From == nil || m.Versions["appliance"] != "0.1.0" || m.Encrypted {
		t.Errorf("manifest = %+v", m)
	}
	if len(m.Errors) != 0 {
		t.Errorf("errors: %v", m.Errors)
	}
}

func TestCollectorReportsSteps(t *testing.T) {
	d := testDeps(t, "x\n")
	var c *Collector
	var mu sync.Mutex
	var seen []Status
	note := func() {
		st := c.Status()
		mu.Lock()
		defer mu.Unlock()
		if n := len(seen); n == 0 || seen[n-1].Step != st.Step {
			seen = append(seen, st)
		}
	}
	appliance, kube, talosSrc := d.Appliance, d.Kube, d.Talos
	d.Appliance = func(ctx context.Context) (*v1alpha1.Appliance, error) { note(); return appliance(ctx) }
	d.Kube = func(ctx context.Context) (KubeSource, error) {
		note()
		k, err := kube(ctx)
		k.Kube.(interface {
			PrependReactor(string, string, clienttesting.ReactionFunc)
		}).PrependReactor("get", "pods", func(a clienttesting.Action) (bool, runtime.Object, error) {
			if a.GetSubresource() == "log" {
				note()
			}
			return false, nil, nil
		})
		return k, err
	}
	d.Talos = func(ctx context.Context) ([]string, func(string) talos.Diagnostics, error) {
		note()
		return talosSrc(ctx)
	}
	d.Audit = auditFunc(func(time.Time, time.Time, func(audit.Entry) error) error { note(); return nil })
	c = NewCollector(d)
	if err := c.Start(context.Background(), Options{Window: "all"}); err != nil {
		t.Fatal(err)
	}
	final := waitSettled(t, c)
	want := []struct {
		step     Step
		progress int
	}{{StepAppliance, 10}, {StepAudit, 20}, {StepKubernetes, 30}, {StepTalos, 50}, {StepLogs, 70}}
	mu.Lock()
	defer mu.Unlock()
	if len(seen) != len(want) {
		t.Fatalf("steps = %+v, want %+v", seen, want)
	}
	for i, w := range want {
		if seen[i].State != StateRunning || seen[i].Step != w.step || seen[i].Progress != w.progress {
			t.Errorf("step %d = %s %s %d, want running %s %d", i, seen[i].State, seen[i].Step, seen[i].Progress, w.step, w.progress)
		}
	}
	if final.State != StateReady || final.Progress != 100 {
		t.Errorf("final = %+v", final)
	}
}

type auditFunc func(from, to time.Time, fn func(audit.Entry) error) error

func (f auditFunc) Range(from, to time.Time, fn func(audit.Entry) error) error {
	return f(from, to, fn)
}

func TestCollectorBusy(t *testing.T) {
	d := testDeps(t, "x\n")
	release := make(chan struct{})
	appliance := d.Appliance
	d.Appliance = func(ctx context.Context) (*v1alpha1.Appliance, error) { <-release; return appliance(ctx) }
	c := NewCollector(d)
	if err := c.Start(context.Background(), Options{}); err != nil {
		t.Fatal(err)
	}
	if err := c.Start(context.Background(), Options{}); !errors.Is(err, ErrBusy) {
		t.Errorf("second Start = %v, want ErrBusy", err)
	}
	if err := c.Delete(); !errors.Is(err, ErrBusy) {
		t.Errorf("Delete while running = %v, want ErrBusy", err)
	}
	if _, _, _, err := c.Open(); !errors.Is(err, ErrNoBundle) {
		t.Errorf("Open while running = %v, want ErrNoBundle", err)
	}
	if st := c.Status(); st.Options.Window != "24h" {
		t.Errorf("default window = %q, want 24h", st.Options.Window)
	}
	close(release)
	if st := waitSettled(t, c); st.State != StateReady {
		t.Fatalf("status = %+v", st)
	}
}

func TestCollectorBadWindow(t *testing.T) {
	c := NewCollector(testDeps(t, "x\n"))
	if err := c.Start(context.Background(), Options{Window: "2d"}); !errors.Is(err, ErrBadWindow) {
		t.Errorf("Start = %v, want ErrBadWindow", err)
	}
	if st := c.Status(); st.State != StateNone {
		t.Errorf("state = %s, want none", st.State)
	}
}

func TestCollectorEncrypts(t *testing.T) {
	id, err := age.GenerateHybridIdentity()
	if err != nil {
		t.Fatal(err)
	}
	d := testDeps(t, "x\n")
	d.Recipient = id.Recipient()
	c := NewCollector(d)
	if !c.Status().EncryptAvailable {
		t.Error("EncryptAvailable is false with a recipient")
	}
	if err := c.Start(context.Background(), Options{Window: "1h", Encrypt: true}); err != nil {
		t.Fatal(err)
	}
	st := waitSettled(t, c)
	if st.State != StateReady || !strings.HasSuffix(st.FileName, ".tar.gz.age") {
		t.Fatalf("status = %+v", st)
	}
	_, m := readBundle(t, c, id)
	if !m.Encrypted {
		t.Error("manifest does not record the encryption")
	}
}

func TestCollectorNoRecipient(t *testing.T) {
	c := NewCollector(testDeps(t, "x\n"))
	if c.Status().EncryptAvailable {
		t.Error("EncryptAvailable without a recipient")
	}
	if err := c.Start(context.Background(), Options{Encrypt: true}); !errors.Is(err, ErrNoRecipient) {
		t.Errorf("Start = %v, want ErrNoRecipient", err)
	}
}

// failingFile writes up to left bytes to the file and then fails as a full disk does.
type failingFile struct {
	f    *os.File
	left int
}

func (w *failingFile) Write(p []byte) (int, error) {
	if len(p) > w.left {
		n, _ := w.f.Write(p[:w.left])
		w.left = 0
		return n, syscall.ENOSPC
	}
	w.left -= len(p)
	return w.f.Write(p)
}

func (w *failingFile) Close() error { return w.f.Close() }

func TestCollectorWriteFailure(t *testing.T) {
	d := testDeps(t, strings.Repeat("log line\n", 10000))
	d.Create = func(path string) (io.WriteCloser, error) {
		f, err := os.Create(path)
		if err != nil {
			return nil, err
		}
		return &failingFile{f: f, left: 200}, nil
	}
	c := NewCollector(d)
	if err := c.Start(context.Background(), Options{}); err != nil {
		t.Fatal(err)
	}
	st := waitSettled(t, c)
	if st.State != StateFailed || !strings.Contains(st.Error, "no space left") {
		t.Errorf("status = %+v, want failed with the write error", st)
	}
	if entries, _ := os.ReadDir(d.Dir); len(entries) != 0 {
		t.Errorf("files left: %v", entries)
	}
	if _, _, _, err := c.Open(); !errors.Is(err, ErrNoBundle) {
		t.Errorf("Open = %v, want ErrNoBundle", err)
	}
	if err := c.Delete(); err != nil || c.Status().State != StateNone {
		t.Errorf("Delete of a failed bundle = %v, state %s", err, c.Status().State)
	}
}

func TestCollectorCreateFailure(t *testing.T) {
	d := testDeps(t, "x\n")
	d.Create = func(string) (io.WriteCloser, error) { return nil, syscall.EACCES }
	c := NewCollector(d)
	if err := c.Start(context.Background(), Options{}); err != nil {
		t.Fatal(err)
	}
	if st := waitSettled(t, c); st.State != StateFailed || st.Error == "" {
		t.Errorf("status = %+v", st)
	}
}

func TestCollectorSurvivesRequestContext(t *testing.T) {
	c := NewCollector(testDeps(t, "x\n"))
	ctx, cancel := context.WithCancel(context.Background())
	if err := c.Start(ctx, Options{}); err != nil {
		t.Fatal(err)
	}
	cancel()
	if st := waitSettled(t, c); st.State != StateReady {
		t.Errorf("status = %+v, want ready", st)
	}
}

func TestCollectorKubeResolvedPerStart(t *testing.T) {
	d := testDeps(t, "x\n")
	var calls atomic.Int32
	kube := d.Kube
	d.Kube = func(ctx context.Context) (KubeSource, error) { calls.Add(1); return kube(ctx) }
	c := NewCollector(d)
	for range 2 {
		if err := c.Start(context.Background(), Options{}); err != nil {
			t.Fatal(err)
		}
		waitSettled(t, c)
	}
	if calls.Load() != 2 {
		t.Errorf("Kube called %d times, want 2", calls.Load())
	}
	if entries, _ := os.ReadDir(d.Dir); len(entries) != 1 {
		t.Errorf("files = %v, want the newest bundle only", entries)
	}
}

func TestCollectorResolveErrorsContinue(t *testing.T) {
	d := testDeps(t, "x\n")
	d.Kube = func(context.Context) (KubeSource, error) { return KubeSource{}, errors.New("no token") }
	d.Talos = func(context.Context) ([]string, func(string) talos.Diagnostics, error) {
		return nil, nil, errors.New("no talos")
	}
	d.Versions = func(context.Context) (map[string]string, error) { return nil, errors.New("no versions") }
	d.Appliance = func(context.Context) (*v1alpha1.Appliance, error) { return nil, errors.New("no appliance") }
	d.Audit = auditFunc(func(time.Time, time.Time, func(audit.Entry) error) error { return errors.New("no audit") })
	c := NewCollector(d)
	if err := c.Start(context.Background(), Options{}); err != nil {
		t.Fatal(err)
	}
	if st := waitSettled(t, c); st.State != StateReady {
		t.Fatalf("status = %+v", st)
	}
	_, m := readBundle(t, c, nil)
	joined := strings.Join(m.Errors, "\n")
	for _, want := range []string{"no token", "no talos", "no versions", "no appliance", "no audit"} {
		if !strings.Contains(joined, want) {
			t.Errorf("errors %v lack %q", m.Errors, want)
		}
	}
}

func TestCollectorAdoptsAndCleans(t *testing.T) {
	d := testDeps(t, "x\n")
	finished := filepath.Join(d.Dir, "appliance-support-ilm-20261214T100000Z.tar.gz.age")
	older := filepath.Join(d.Dir, "appliance-support-ilm-20261213T100000Z.tar.gz")
	partial := filepath.Join(d.Dir, "appliance-support-ilm-20261214T110000Z.tar.gz.partial")
	for _, p := range []string{finished, older, partial} {
		if err := os.WriteFile(p, []byte("bundle"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	created := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	if err := os.Chtimes(finished, created, created); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(older, created.Add(-time.Hour), created.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	clk := &clock{now: created.Add(time.Hour)}
	d.Now = clk.Now
	c := NewCollector(d)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- c.Run(ctx) }()
	waitFor(t, "the finished bundle to be adopted", func() bool { return c.Status().State == StateReady })
	st := c.Status()
	if st.FileName != filepath.Base(finished) || !st.Created.Equal(created) || !st.Options.Encrypt || st.SizeBytes != 6 {
		t.Errorf("status = %+v", st)
	}
	if st.Options.Window != "" || st.Options.IncludeILMLogs {
		t.Errorf("adopted options = %+v, want only Encrypt", st.Options)
	}
	for _, p := range []string{partial, older} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Errorf("%s is still there: %v", filepath.Base(p), err)
		}
	}
	f, size, name, err := c.Open()
	if err != nil || size != 6 || name != filepath.Base(finished) {
		t.Errorf("Open = %v, %d, %q", err, size, name)
	} else {
		_ = f.Close()
	}
	cancel()
	if err := <-done; err != nil {
		t.Errorf("Run = %v", err)
	}
}

func TestCollectorExpires(t *testing.T) {
	d := testDeps(t, "x\n")
	clk := &clock{now: time.Now()}
	d.Now = clk.Now
	d.Interval = 2 * time.Millisecond
	c := NewCollector(d)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = c.Run(ctx) }()
	if err := c.Start(context.Background(), Options{}); err != nil {
		t.Fatal(err)
	}
	if st := waitSettled(t, c); st.State != StateReady {
		t.Fatalf("status = %+v", st)
	}
	clk.Add(BundleLifetime - time.Minute)
	time.Sleep(20 * time.Millisecond)
	if st := c.Status(); st.State != StateReady {
		t.Fatalf("expired early: %+v", st)
	}
	clk.Add(time.Minute)
	waitFor(t, "the bundle to expire", func() bool { return c.Status().State == StateNone })
	if entries, _ := os.ReadDir(d.Dir); len(entries) != 0 {
		t.Errorf("files left: %v", entries)
	}
}

func TestCollectorDelete(t *testing.T) {
	d := testDeps(t, "x\n")
	c := NewCollector(d)
	if err := c.Delete(); !errors.Is(err, ErrNoBundle) {
		t.Errorf("Delete without a bundle = %v, want ErrNoBundle", err)
	}
	if err := c.Start(context.Background(), Options{}); err != nil {
		t.Fatal(err)
	}
	waitSettled(t, c)
	if err := c.Delete(); err != nil {
		t.Fatal(err)
	}
	if st := c.Status(); st.State != StateNone || st.FileName != "" {
		t.Errorf("status = %+v", st)
	}
	if entries, _ := os.ReadDir(d.Dir); len(entries) != 0 {
		t.Errorf("files left: %v", entries)
	}
}

func TestKnownSecretsScrubbed(t *testing.T) {
	const secret = "Zq8vN3pL0wXr7Tk2"
	encoded := base64.StdEncoding.EncodeToString([]byte(secret))
	d := testDeps(t, "connecting with "+secret+"\nheader "+encoded+"\n")
	d.Known = func(context.Context) ([][]byte, error) { return [][]byte{[]byte(secret)}, nil }
	c := NewCollector(d)
	if err := c.Start(context.Background(), Options{}); err != nil {
		t.Fatal(err)
	}
	if st := waitSettled(t, c); st.State != StateReady {
		t.Fatalf("status = %+v", st)
	}
	files, _ := readBundle(t, c, nil)
	log, ok := inBundle(files, "logs/cert-manager/cm-1/core.log")
	if !ok || !strings.Contains(log, "connecting with") {
		t.Fatalf("log = %q", log)
	}
	for name, body := range files {
		if strings.Contains(body, secret) || strings.Contains(body, encoded) {
			t.Errorf("%s holds the known secret", name)
		}
	}
}

func TestCollectorKnownFailureFails(t *testing.T) {
	d := testDeps(t, "x\n")
	d.Known = func(context.Context) ([][]byte, error) { return nil, errors.New("cannot read") }
	c := NewCollector(d)
	if err := c.Start(context.Background(), Options{}); err != nil {
		t.Fatal(err)
	}
	if st := waitSettled(t, c); st.State != StateFailed || !strings.Contains(st.Error, "cannot read") {
		t.Errorf("status = %+v, want failed", st)
	}
	if entries, _ := os.ReadDir(d.Dir); len(entries) != 0 {
		t.Errorf("files left: %v", entries)
	}
}

func TestCollectorDepsValidate(t *testing.T) {
	if err := testDeps(t, "").Validate(); err != nil {
		t.Fatalf("complete dependencies: %v", err)
	}
	for name, clear := range map[string]func(*CollectorDeps){
		"Dir":       func(d *CollectorDeps) { d.Dir = "" },
		"Name":      func(d *CollectorDeps) { d.Name = nil },
		"Appliance": func(d *CollectorDeps) { d.Appliance = nil },
		"Versions":  func(d *CollectorDeps) { d.Versions = nil },
		"Known":     func(d *CollectorDeps) { d.Known = nil },
		"Kube":      func(d *CollectorDeps) { d.Kube = nil },
		"Talos":     func(d *CollectorDeps) { d.Talos = nil },
		"Audit":     func(d *CollectorDeps) { d.Audit = nil },
	} {
		t.Run(name, func(t *testing.T) {
			d := testDeps(t, "")
			clear(&d)
			if err := d.Validate(); err == nil || !strings.Contains(err.Error(), name) {
				t.Errorf("Validate = %v, want an error naming %s", err, name)
			}
		})
	}
}

func TestCollectorFailsABundleThatOutlivesItsDeadline(t *testing.T) {
	d := testDeps(t, "x\n")
	d.Timeout = 50 * time.Millisecond
	d.Kube = func(ctx context.Context) (KubeSource, error) {
		<-ctx.Done()
		return KubeSource{}, ctx.Err()
	}
	c := NewCollector(d)
	if err := c.Start(context.Background(), Options{Window: "all"}); err != nil {
		t.Fatal(err)
	}
	st := waitSettled(t, c)
	if st.State != StateFailed || !strings.Contains(st.Error, "did not finish within") {
		t.Errorf("status = %+v, want failed for taking too long", st)
	}
	if entries, _ := os.ReadDir(d.Dir); len(entries) != 0 {
		t.Errorf("files left behind: %v", entries)
	}
}

func TestCollectorLeavesTheBackupRecipientOut(t *testing.T) {
	const recipient = "age1backuprecipientkeyvalue"
	d := testDeps(t, "x\n")
	d.Appliance = func(context.Context) (*v1alpha1.Appliance, error) {
		return &v1alpha1.Appliance{Status: v1alpha1.ApplianceStatus{
			RecoveryKit: &v1alpha1.RecoveryKitStatus{Recipient: recipient, Issuance: "issuance-1"},
		}}, nil
	}
	c := NewCollector(d)
	if err := c.Start(context.Background(), Options{}); err != nil {
		t.Fatal(err)
	}
	if st := waitSettled(t, c); st.State != StateReady {
		t.Fatalf("status = %+v", st)
	}
	files, _ := readBundle(t, c, nil)
	body, _ := inBundle(files, "appliance/appliance.json")
	if strings.Contains(body, recipient) || strings.Contains(body, `"recipient"`) || !strings.Contains(body, "issuance-1") {
		t.Errorf("appliance.json = %s, want the kit without its recipient", body)
	}
}

func TestCollectorKeepsTheVersionsItKnowsWhenOneFails(t *testing.T) {
	d := testDeps(t, "x\n")
	d.Versions = func(context.Context) (map[string]string, error) {
		return map[string]string{"appliance": "0.1.0", "release": "2026.12"}, errors.New("reach the Talos API: refused")
	}
	c := NewCollector(d)
	if err := c.Start(context.Background(), Options{}); err != nil {
		t.Fatal(err)
	}
	if st := waitSettled(t, c); st.State != StateReady {
		t.Fatalf("status = %+v", st)
	}
	_, m := readBundle(t, c, nil)
	if m.Versions["appliance"] != "0.1.0" || m.Versions["release"] != "2026.12" {
		t.Errorf("versions = %v, want the manager's and the release's", m.Versions)
	}
	if !strings.Contains(strings.Join(m.Errors, "\n"), "refused") {
		t.Errorf("errors = %v, want the failed lookup", m.Errors)
	}
}

func TestCollectorRedactsTheErrorOfAFailedBundle(t *testing.T) {
	const secret = "Zq8vN3pL0wXr7Tk2"
	for name, set := range map[string]func(*CollectorDeps){
		"known": func(d *CollectorDeps) {
			d.Known = func(context.Context) ([][]byte, error) { return nil, errors.New("read Secret: password=" + secret) }
		},
		"create": func(d *CollectorDeps) {
			d.Known = func(context.Context) ([][]byte, error) { return [][]byte{[]byte(secret)}, nil }
			d.Create = func(string) (io.WriteCloser, error) { return nil, errors.New("open as " + secret) }
		},
	} {
		t.Run(name, func(t *testing.T) {
			d := testDeps(t, "x\n")
			set(&d)
			var logs strings.Builder
			d.Log = slog.New(slog.NewTextHandler(&logs, nil))
			c := NewCollector(d)
			if err := c.Start(context.Background(), Options{}); err != nil {
				t.Fatal(err)
			}
			st := waitSettled(t, c)
			if st.State != StateFailed || strings.Contains(st.Error, secret) || !strings.Contains(st.Error, "<redacted>") {
				t.Errorf("status = %+v, want failed with the secret redacted", st)
			}
			if strings.Contains(logs.String(), secret) {
				t.Errorf("the log holds the secret: %s", logs.String())
			}
		})
	}
}

func TestCollectorRemovesAnExpiredBundleAtStart(t *testing.T) {
	d := testDeps(t, "x\n")
	finished := filepath.Join(d.Dir, "appliance-support-ilm-20261214T100000Z.tar.gz")
	if err := os.WriteFile(finished, []byte("bundle"), 0o600); err != nil {
		t.Fatal(err)
	}
	created := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	if err := os.Chtimes(finished, created, created); err != nil {
		t.Fatal(err)
	}
	d.Now = func() time.Time { return created.Add(BundleLifetime + time.Minute) }
	d.Interval = time.Hour
	c := NewCollector(d)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = c.Run(ctx) }()
	waitFor(t, "the expired bundle to be removed", func() bool {
		_, err := os.Stat(finished)
		return os.IsNotExist(err)
	})
	if st := c.Status(); st.State != StateNone {
		t.Errorf("status = %+v, want none", st)
	}
}

func TestCollectorKeepsABundleItCannotRemove(t *testing.T) {
	d := testDeps(t, "x\n")
	c := NewCollector(d)
	if err := c.Start(context.Background(), Options{}); err != nil {
		t.Fatal(err)
	}
	st := waitSettled(t, c)
	// A directory that is not empty in place of the file makes its removal fail.
	path := filepath.Join(d.Dir, st.FileName)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(path, "inside"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := c.Delete(); err == nil {
		t.Error("Delete of a bundle that could not be removed returned no error")
	}
	if err := c.Start(context.Background(), Options{}); err == nil || errors.Is(err, ErrBusy) {
		t.Errorf("Start over a bundle that could not be removed = %v, want an error", err)
	}
	if got := c.Status(); got.State != StateReady || got.FileName != st.FileName {
		t.Errorf("status = %+v, want the bundle kept", got)
	}
	if err := os.Remove(filepath.Join(path, "inside")); err != nil {
		t.Fatal(err)
	}
	if err := c.Delete(); err != nil {
		t.Errorf("Delete once the bundle can be removed = %v", err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("the bundle is still there: %v", err)
	}
}

func TestCollectorStopsABundleWhenTheManagerStops(t *testing.T) {
	d := testDeps(t, "x\n")
	d.Known = func(ctx context.Context) ([][]byte, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	stale := filepath.Join(d.Dir, "appliance-support-ilm-20261214T100000Z.tar.gz.partial")
	if err := os.WriteFile(stale, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	c := NewCollector(d)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = c.Run(ctx) }()
	// Run has started once it removed the stale partial file.
	waitFor(t, "the collector to run", func() bool {
		_, err := os.Stat(stale)
		return os.IsNotExist(err)
	})
	if err := c.Start(context.Background(), Options{}); err != nil {
		t.Fatal(err)
	}
	cancel()
	if st := waitSettled(t, c); st.State != StateFailed {
		t.Errorf("status = %+v, want failed once the manager stopped", st)
	}
}

func TestCollectAuditStreamsTheHistory(t *testing.T) {
	// A few MB of short audit lines, each with many key-like fields: the memory collecting them takes must not grow with
	// the history. Other tests' goroutines may still allocate, so the bound leaves room for them.
	const entries, sampleEvery = 60000, 2000
	d := testDeps(t, "x\n")
	var base, peak uint64
	sample := func() uint64 {
		goruntime.GC()
		var ms goruntime.MemStats
		goruntime.ReadMemStats(&ms)
		return ms.HeapAlloc
	}
	written := 0
	d.Audit = auditFunc(func(_, _ time.Time, fn func(audit.Entry) error) error {
		base = sample()
		for i := range entries {
			if i%sampleEvery == 0 {
				peak = max(peak, sample())
			}
			e := audit.Entry{Time: time.Now(), User: "admin", Action: "a=1 b=2 c=3 d=4 e=5 f=6 g=7 h=8", Result: "ok"}
			line, _ := json.Marshal(e)
			written += len(line) + 1
			if err := fn(e); err != nil {
				return err
			}
		}
		return nil
	})
	a := NewArchive(io.Discard, "bundle", NewScrubber(nil))
	a.partBytes = 64 << 10
	NewCollector(d).collectAudit(a, Window{})
	if growth := int64(peak) - int64(base); growth > int64(written)/2 {
		t.Errorf("collecting %d bytes of audit history grew the heap by %d bytes", written, growth)
	}
	total := int64(0)
	for i, f := range a.files {
		total += f.SizeBytes
		if i > 0 && f.Name != fmt.Sprintf("audit/appliance-audit-%d.jsonl", i+1) || f.SizeBytes > a.partBytes {
			t.Errorf("part %d is %s of %d bytes", i, f.Name, f.SizeBytes)
		}
	}
	if total != int64(written) || a.files[0].Name != "audit/appliance-audit.jsonl" {
		t.Errorf("the audit history was written as %v, want all %d bytes in parts", a.files, written)
	}
}

func TestCollectorRecordsTheComponentsInDebug(t *testing.T) {
	d := testDeps(t, "core started\n")
	d.Appliance = func(context.Context) (*v1alpha1.Appliance, error) {
		a := &v1alpha1.Appliance{}
		a.Spec.SetDebug(v1alpha1.DebugILM, time.Now().Add(time.Hour))
		a.Spec.SetDebug(v1alpha1.DebugManager, time.Now().Add(-time.Hour))
		return a, nil
	}
	c := NewCollector(d)
	if err := c.Start(context.Background(), Options{Window: "1h"}); err != nil {
		t.Fatal(err)
	}
	if st := waitSettled(t, c); st.State != StateReady {
		t.Fatalf("state %v, want ready", st.State)
	}
	if _, m := readBundle(t, c, nil); len(m.DebugComponents) != 1 || m.DebugComponents[0] != v1alpha1.DebugILM {
		t.Errorf("debugComponents = %v, want only ilm", m.DebugComponents)
	}
}
