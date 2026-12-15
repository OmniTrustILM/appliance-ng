package support

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"filippo.io/age"

	"github.com/OmniTrustILM/appliance-ng/api/v1alpha1"
	"github.com/OmniTrustILM/appliance-ng/internal/audit"
)

// BundleLifetime is how long a finished bundle is kept.
const BundleLifetime = 24 * time.Hour

// collectTimeout is the longest a bundle is collected for; it ends before the token of the bundle's view-only
// identity expires.
const collectTimeout = 45 * time.Minute

const (
	defaultWindow   = "24h"
	filePrefix      = "appliance-support-"
	archiveSuffix   = ".tar.gz"
	encryptedSuffix = ".age"
	partialSuffix   = ".partial"
	fileTimeLayout  = "20060102T150405Z"
)

var (
	// ErrBusy is returned while a bundle is being collected.
	ErrBusy = errors.New("a support bundle is being collected")
	// ErrNoBundle is returned when there is no finished bundle.
	ErrNoBundle = errors.New("no support bundle")
	// ErrNoRecipient is returned for an encrypted bundle when the manager has no support key.
	ErrNoRecipient = errors.New("encryption for support is not available")
)

// Options are what the operator asked a bundle to hold.
type Options struct {
	Window         string
	IncludeILMLogs bool
	Encrypt        bool
}

// State is the state of the support bundle.
type State string

// States of the support bundle.
const (
	StateNone    State = "none"
	StateRunning State = "running"
	StateReady   State = "ready"
	StateFailed  State = "failed"
)

// Step is the part of a bundle being collected.
type Step string

// Steps of a bundle in their order; progressOf gives the progress each starts at.
const (
	StepAppliance  Step = "appliance"
	StepAudit      Step = "audit"
	StepKubernetes Step = "kubernetes"
	StepTalos      Step = "talos"
	StepLogs       Step = "logs"
)

var progressOf = map[Step]int{StepAppliance: 10, StepAudit: 20, StepKubernetes: 30, StepTalos: 50, StepLogs: 70}

// Status is the state of the support bundle of this manager.
type Status struct {
	State            State
	Step             Step
	Progress         int
	Created          time.Time
	SizeBytes        int64
	FileName         string
	Error            string
	Options          Options
	EncryptAvailable bool
}

// CollectorDeps are what a Collector reads and where it writes.
type CollectorDeps struct {
	// Dir holds the bundle file and nothing else.
	Dir string
	Now func() time.Time
	Log *slog.Logger
	// Interval is how often the bundle is checked for expiry; zero means one minute.
	Interval time.Duration
	// Create opens a file for writing; nil means os.Create.
	Create func(path string) (io.WriteCloser, error)
	// Name is the appliance name a bundle file is named after.
	Name      func(ctx context.Context) (string, error)
	Appliance func(ctx context.Context) (*v1alpha1.Appliance, error)
	Versions  func(ctx context.Context) (map[string]string, error)
	// Known returns the secret values the scrubber removes; they are held in memory only.
	Known func(ctx context.Context) ([][]byte, error)
	// Kube is called for every bundle, so that each uses a fresh view-only identity.
	Kube  func(ctx context.Context) (KubeSource, error)
	Talos TalosSource
	Audit interface {
		Range(from, to time.Time, fn func(audit.Entry) error) error
	}
	// Recipient is the support key bundles are encrypted to; nil means encryption is unavailable.
	Recipient age.Recipient
	// Timeout is the longest a bundle is collected for; zero means collectTimeout.
	Timeout time.Duration
}

// Validate returns an error naming a dependency the collector calls that is not set: a nil one would panic in the
// goroutine that collects a bundle and take the manager down with it.
func (d CollectorDeps) Validate() error {
	missing := map[string]bool{
		"Dir": d.Dir == "", "Name": d.Name == nil, "Appliance": d.Appliance == nil, "Versions": d.Versions == nil,
		"Known": d.Known == nil, "Kube": d.Kube == nil, "Talos": d.Talos == nil, "Audit": d.Audit == nil,
	}
	for _, name := range []string{"Dir", "Name", "Appliance", "Versions", "Known", "Kube", "Talos", "Audit"} {
		if missing[name] {
			return fmt.Errorf("the support bundle collector has no %s", name)
		}
	}
	return nil
}

// Collector collects one support bundle at a time in the background and keeps it for BundleLifetime.
type Collector struct {
	d CollectorDeps

	mu      sync.Mutex
	stop    <-chan struct{}
	status  Status
	path    string
	partial string
}

// NewCollector returns a Collector with no bundle.
func NewCollector(d CollectorDeps) *Collector {
	if d.Now == nil {
		d.Now = time.Now
	}
	if d.Log == nil {
		d.Log = slog.Default()
	}
	if d.Interval <= 0 {
		d.Interval = time.Minute
	}
	if d.Create == nil {
		d.Create = func(path string) (io.WriteCloser, error) { return os.Create(path) }
	}
	if d.Timeout <= 0 {
		d.Timeout = collectTimeout
	}
	return &Collector{d: d, status: Status{State: StateNone}}
}

// Start begins a bundle and returns; the bundle outlives ctx and stops when Run does. A finished bundle is replaced;
// one that cannot be removed is kept and nothing is started.
func (c *Collector) Start(ctx context.Context, o Options) error {
	if o.Window == "" {
		o.Window = defaultWindow
	}
	now := c.d.Now()
	w, err := ParseWindow(o.Window, now)
	if err != nil {
		return err
	}
	if o.Encrypt && c.d.Recipient == nil {
		return ErrNoRecipient
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.status.State == StateRunning {
		return ErrBusy
	}
	if err := c.removeLocked(); err != nil {
		return err
	}
	c.status = Status{State: StateRunning, Step: StepAppliance, Progress: progressOf[StepAppliance], Created: now, Options: o}
	c.d.Log.Info("support bundle started", "window", o.Window, "includeIlmLogs", o.IncludeILMLogs, "encrypt", o.Encrypt)
	bundle, cancel := context.WithCancel(context.WithoutCancel(ctx))
	go func(stop <-chan struct{}) {
		select {
		case <-stop:
			cancel()
		case <-bundle.Done():
		}
	}(c.stop)
	go func() {
		defer cancel()
		c.collect(bundle, o, w, now)
	}()
	return nil
}

// Status returns the state of the bundle.
func (c *Collector) Status() Status {
	c.mu.Lock()
	defer c.mu.Unlock()
	st := c.status
	st.EncryptAvailable = c.d.Recipient != nil
	return st
}

// Open opens the finished bundle for reading.
func (c *Collector) Open() (f *os.File, size int64, name string, err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.status.State != StateReady {
		return nil, 0, "", ErrNoBundle
	}
	f, err = os.Open(c.path)
	if err != nil {
		return nil, 0, "", fmt.Errorf("open the support bundle: %w", err)
	}
	return f, c.status.SizeBytes, c.status.FileName, nil
}

// Delete removes the bundle, or forgets a failed one. A bundle that cannot be removed is kept.
func (c *Collector) Delete() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	switch c.status.State {
	case StateRunning:
		return ErrBusy
	case StateNone:
		return ErrNoBundle
	}
	if err := c.removeLocked(); err != nil {
		return err
	}
	c.status = Status{State: StateNone}
	c.d.Log.Info("support bundle deleted")
	return nil
}

// Run removes the partial files of interrupted bundles, adopts a finished one and deletes the bundle once it
// expires. Bundles started after Run stop when ctx ends.
func (c *Collector) Run(ctx context.Context) error {
	c.mu.Lock()
	c.stop = ctx.Done()
	c.adoptLocked()
	c.mu.Unlock()
	c.expire()
	t := time.NewTicker(c.d.Interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
			c.expire()
		}
	}
}

// expire deletes the bundle once it is older than BundleLifetime; one that cannot be removed is tried again at the
// next check.
func (c *Collector) expire() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.status.State != StateReady || c.d.Now().Sub(c.status.Created) < BundleLifetime {
		return
	}
	if c.removeLocked() != nil {
		return
	}
	c.d.Log.Info("support bundle expired", "file", c.status.FileName)
	c.status = Status{State: StateNone}
}

// adoptLocked serves the newest finished bundle of Dir and removes every other bundle file, except the partial
// file of a bundle being collected.
func (c *Collector) adoptLocked() {
	entries, err := os.ReadDir(c.d.Dir)
	if err != nil {
		c.d.Log.Warn("cannot read the support bundle directory", "error", err)
		return
	}
	newest, stale := c.sortOutLocked(entries)
	for _, path := range stale {
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			c.d.Log.Warn("cannot remove a stale support bundle file", "file", filepath.Base(path), "error", err)
		}
	}
	if newest == nil {
		return
	}
	name := newest.Name()
	c.path = filepath.Join(c.d.Dir, name)
	c.status = Status{
		State: StateReady, Progress: 100, Created: newest.ModTime(), SizeBytes: newest.Size(), FileName: name,
		Options: Options{Encrypt: strings.HasSuffix(name, encryptedSuffix)},
	}
	c.d.Log.Info("support bundle adopted", "file", name)
}

// sortOutLocked returns the newest finished bundle of entries that may be adopted, and the paths of the other bundle
// files, which are stale; the partial file and the bundle being served are neither.
func (c *Collector) sortOutLocked(entries []os.DirEntry) (newest os.FileInfo, stale []string) {
	for _, e := range entries {
		name := e.Name()
		path := filepath.Join(c.d.Dir, name)
		if !strings.HasPrefix(name, filePrefix) || path == c.partial || path == c.path {
			continue
		}
		info, err := e.Info()
		if err != nil || strings.HasSuffix(name, partialSuffix) || !finishedName(name) || c.status.State != StateNone {
			stale = append(stale, path)
			continue
		}
		if newest != nil && !info.ModTime().After(newest.ModTime()) {
			stale = append(stale, path)
			continue
		}
		if newest != nil {
			stale = append(stale, filepath.Join(c.d.Dir, newest.Name()))
		}
		newest = info
	}
	return newest, stale
}

func finishedName(name string) bool {
	return strings.HasSuffix(name, archiveSuffix) || strings.HasSuffix(name, archiveSuffix+encryptedSuffix)
}

// removeLocked deletes the finished bundle file, if any. A file that cannot be removed stays the bundle.
func (c *Collector) removeLocked() error {
	if c.path == "" {
		return nil
	}
	if err := os.Remove(c.path); err != nil && !os.IsNotExist(err) {
		c.d.Log.Warn("cannot remove the support bundle", "file", filepath.Base(c.path), "error", err)
		return fmt.Errorf("remove the support bundle: %w", err)
	}
	c.path = ""
	return nil
}

func (c *Collector) setStep(s Step) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.status.Step, c.status.Progress = s, progressOf[s]
}

func (c *Collector) collect(ctx context.Context, o Options, w Window, created time.Time) {
	ctx, cancel := context.WithTimeout(ctx, c.d.Timeout)
	defer cancel()
	path, scrub, err := c.write(ctx, o, w, created)
	if err != nil && errors.Is(ctx.Err(), context.DeadlineExceeded) {
		err = fmt.Errorf("the support bundle did not finish within %s and was stopped: %w", c.d.Timeout, err)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.partial = ""
	if err != nil {
		// The error can quote what a source answered, so it is scrubbed as the bundle's errors are.
		msg, _ := scrub.Scrub([]byte(err.Error()))
		c.status.State, c.status.Error = StateFailed, string(msg)
		c.d.Log.Error("support bundle failed", "step", c.status.Step, "error", c.status.Error)
		return
	}
	info, err := os.Stat(path)
	if err != nil {
		_ = os.Remove(path)
		c.status.State, c.status.Error = StateFailed, err.Error()
		c.d.Log.Error("support bundle failed", "error", err)
		return
	}
	c.path = path
	c.status.State, c.status.Step, c.status.Progress = StateReady, "", 100
	c.status.FileName, c.status.SizeBytes = filepath.Base(path), info.Size()
	c.d.Log.Info("support bundle ready", "file", c.status.FileName, "bytes", info.Size())
}

// write collects the bundle into a partial file and renames it when complete. On an error the partial file is
// removed. It returns the scrubber of the bundle, which knows the secret values once they are read.
func (c *Collector) write(ctx context.Context, o Options, w Window, created time.Time) (string, *Scrubber, error) {
	scrub := NewScrubber(nil)
	name, err := c.d.Name(ctx)
	if err != nil {
		return "", scrub, fmt.Errorf("read the appliance name: %w", err)
	}
	known, err := c.d.Known(ctx)
	if err != nil {
		return "", scrub, fmt.Errorf("read the secrets to remove: %w", err)
	}
	scrub = NewScrubber(known)
	path := filepath.Join(c.d.Dir, bundleRoot(name, created)+archiveSuffix)
	if o.Encrypt {
		path += encryptedSuffix
	}
	partial := path + partialSuffix
	c.mu.Lock()
	c.partial = partial
	c.mu.Unlock()
	f, err := c.d.Create(partial)
	if err != nil {
		return "", scrub, fmt.Errorf("create the support bundle: %w", err)
	}
	if err := c.fill(ctx, f, o, w, name, created, scrub); err != nil {
		_ = f.Close()
		if rmErr := os.Remove(partial); rmErr != nil && !os.IsNotExist(rmErr) {
			c.d.Log.Warn("cannot remove a partial support bundle", "file", filepath.Base(partial), "error", rmErr)
		}
		return "", scrub, err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(partial)
		return "", scrub, fmt.Errorf("write the support bundle: %w", err)
	}
	if err := os.Rename(partial, path); err != nil {
		_ = os.Remove(partial)
		return "", scrub, fmt.Errorf("finish the support bundle: %w", err)
	}
	return path, scrub, nil
}

// bundleRoot is the name of a bundle's file, without its suffixes, and of the directory its files lie below.
func bundleRoot(name string, created time.Time) string {
	return filePrefix + name + "-" + created.UTC().Format(fileTimeLayout)
}

// fill writes the archive to f, encrypted if asked. A write error ends it. The node's logs are collected before the
// containers' logs, so that the archive's total cap keeps them.
func (c *Collector) fill(ctx context.Context, f io.Writer, o Options, w Window, name string, created time.Time, scrub *Scrubber) error {
	out := &stickyWriter{w: f}
	var enc io.WriteCloser
	var dst io.Writer = out
	if o.Encrypt {
		var err error
		if enc, err = age.Encrypt(out, c.d.Recipient); err != nil {
			return fmt.Errorf("start encryption: %w", err)
		}
		dst = enc
	}
	a := NewArchive(dst, bundleRoot(name, created), scrub)
	m := Manifest{
		Appliance: name, Created: created.UTC(), Window: w.Name, From: w.Since,
		IncludeILMLogs: o.IncludeILMLogs, Encrypted: o.Encrypt,
	}
	var kube *KubeSource
	for _, step := range []func(){
		func() { c.collectAppliance(ctx, a, &m) },
		func() { c.collectAudit(a, w) },
		func() { kube = c.collectKubernetes(ctx, a, w) },
		func() { c.collectTalos(ctx, a) },
		func() { c.collectLogs(ctx, a, w, o, kube) },
	} {
		step()
		if out.err != nil {
			return fmt.Errorf("write the support bundle: %w", out.err)
		}
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("support bundle interrupted: %w", err)
		}
	}
	if err := a.Close(m); err != nil {
		return fmt.Errorf("write the support bundle: %w", err)
	}
	if enc != nil {
		if err := enc.Close(); err != nil {
			return fmt.Errorf("write the support bundle: %w", err)
		}
	}
	if out.err != nil {
		return fmt.Errorf("write the support bundle: %w", out.err)
	}
	return nil
}

// collectAppliance records the versions, those known included when a lookup fails, and the Appliance without the
// backups' recipient.
func (c *Collector) collectAppliance(ctx context.Context, a *Archive, m *Manifest) {
	c.setStep(StepAppliance)
	versions, err := c.d.Versions(ctx)
	if err != nil {
		a.Error("versions", err)
	}
	m.Versions = versions
	app, err := c.d.Appliance(ctx)
	if err != nil {
		a.Error("appliance", err)
		return
	}
	for _, d := range app.Spec.ActiveDebug(m.Created) {
		m.DebugComponents = append(m.DebugComponents, d.Component)
	}
	status := app.Status
	if kit := status.RecoveryKit; kit != nil {
		kit = kit.DeepCopy()
		kit.Recipient = ""
		status.RecoveryKit = kit
	}
	addJSON(a, "appliance/appliance.json", struct {
		Spec   v1alpha1.ApplianceSpec   `json:"spec"`
		Status v1alpha1.ApplianceStatus `json:"status"`
	}{app.Spec, status})
}

func (c *Collector) collectAudit(a *Archive, w Window) {
	c.setStep(StepAudit)
	var from time.Time
	if w.Since != nil {
		from = *w.Since
	}
	err := a.AddLines("audit/appliance-audit.jsonl", func(add func([]byte) error) error {
		return c.d.Audit.Range(from, c.d.Now(), func(e audit.Entry) error {
			line, err := json.Marshal(e)
			if err != nil {
				return err
			}
			return add(line)
		})
	})
	if err != nil {
		a.Error("audit", err)
	}
}

// collectKubernetes adds the cluster's objects and returns the source the logs are read from; nil when it cannot be
// reached.
func (c *Collector) collectKubernetes(ctx context.Context, a *Archive, w Window) *KubeSource {
	c.setStep(StepKubernetes)
	k, err := c.d.Kube(ctx)
	if err != nil {
		a.Error("kubernetes", err)
		return nil
	}
	k.CollectObjects(ctx, a, w)
	return &k
}

func (c *Collector) collectTalos(ctx context.Context, a *Archive) {
	c.setStep(StepTalos)
	c.d.Talos.Collect(ctx, a)
}

func (c *Collector) collectLogs(ctx context.Context, a *Archive, w Window, o Options, k *KubeSource) {
	c.setStep(StepLogs)
	if k != nil {
		k.CollectLogs(ctx, a, w, o.IncludeILMLogs)
	}
}

// stickyWriter keeps the first write error and fails every later write with it, so that a full disk ends the
// bundle even where a collector records errors and goes on.
type stickyWriter struct {
	w   io.Writer
	err error
}

func (s *stickyWriter) Write(p []byte) (int, error) {
	if s.err != nil {
		return 0, s.err
	}
	n, err := s.w.Write(p)
	s.err = err
	return n, err
}
