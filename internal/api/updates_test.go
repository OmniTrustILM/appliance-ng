package api

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/google/go-containerregistry/pkg/v1/remote"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/OmniTrustILM/appliance-ng/api/v1alpha1"
	"github.com/OmniTrustILM/appliance-ng/internal/audit"
	"github.com/OmniTrustILM/appliance-ng/internal/auth"
	"github.com/OmniTrustILM/appliance-ng/internal/backup"
	"github.com/OmniTrustILM/appliance-ng/internal/bundle"
	"github.com/OmniTrustILM/appliance-ng/internal/bundle/bundletest"
	"github.com/OmniTrustILM/appliance-ng/internal/cluster"
	"github.com/OmniTrustILM/appliance-ng/internal/release"
	"github.com/OmniTrustILM/appliance-ng/internal/storage"
	"github.com/OmniTrustILM/appliance-ng/internal/update"
)

const (
	pathUpdates      = "/appliance/api/v1/updates"
	pathUpdatesCheck = pathUpdates + "/check"
	pathUpdatesFetch = pathUpdates + "/fetch"
	// zotPassword is the push password of the appliance's registry; registryPullPassword the credentials of the
	// online repository.
	zotPassword          = "zot-push-Pa55word-that-stays-inside"
	registryPullPassword = "ghcr-pull-Pa55word-that-stays-inside"
)

// updatesFixture is the loader and the finder of the harness's server, on directories of the test.
type updatesFixture struct {
	loader  *update.Loader
	runner  *backup.Runner
	key     *ecdsa.PrivateKey
	dir     string
	uploads string
	// noSpace makes the free space check refuse.
	noSpace bool
}

// withUpdates gives the server a loader and a finder whose registry and repository fail with errors that repeat
// their passwords.
func (h *harness) withUpdates() *updatesFixture {
	t := h.t
	t.Helper()
	root := t.TempDir()
	f := &updatesFixture{
		runner: backup.NewRunner(backup.RunnerDeps{}), key: bundletest.NewKey(t),
		dir: filepath.Join(root, "bundles"), uploads: filepath.Join(root, "updates"),
	}
	online := update.Online{
		Repository: "example.com/appliance-ng",
		Options: func(context.Context) ([]remote.Option, error) {
			return nil, errors.New("401 Unauthorized for puller:" + registryPullPassword)
		},
	}
	f.loader = update.NewLoader(update.LoaderDeps{
		Client: testClient,
		Registry: func(context.Context) (update.Registry, error) {
			return nil, errors.New("401 Unauthorized for appliance-manager:" + zotPassword)
		},
		Admission: f.runner,
		Backups:   f.runner,
		Audit:     h.audit,
		Log:       h.srv.deps.Log,
		Release:   testRelease,
		Dir:       f.dir,
		Uploads:   f.uploads,
		Online:    online,
		Key:       &f.key.PublicKey,
		Arch:      "amd64",
		Space:     f.space,
	})
	h.srv.checkSpace = f.space
	h.srv.deps.Updates = f.loader
	h.srv.deps.Finder = update.NewFinder(update.FinderDeps{
		Client: testClient, Online: online, Release: testRelease, Dir: f.dir, Uploads: f.uploads,
		Log: h.srv.deps.Log, Key: &f.key.PublicKey, Arch: "amd64",
	})
	h.srv.deps.UpdatesDir = f.uploads
	return f
}

func (f *updatesFixture) space(string, uint64) error {
	if f.noSpace {
		return storage.ErrNoSpace
	}
	return nil
}

// signedBundle is a signed platform bundle file without images, which every appliance can install.
func (f *updatesFixture) signedBundle(t *testing.T) []byte {
	t.Helper()
	operator := []byte("kind: Deployment\n")
	sum := sha256.Sum256(operator)
	m := &release.Manifest{
		Version:  "9.0.0",
		Platform: release.PlatformDefaults{ILMVersion: "9.0.0"},
		Compatibility: release.Compatibility{
			Operator: ">=1.0.0", MinAppliance: "0.0.1",
		},
		Addons: []release.AddonFile{{Name: "ilm-operator", File: "ilm-operator.yaml", Version: "v1.1.0", SHA256: hex.EncodeToString(sum[:])}},
	}
	dir := filepath.Join(t.TempDir(), "layout")
	files := fstest.MapFS{"addons/ilm-operator.yaml": {Data: operator}}
	if _, err := bundle.Build(t.Context(), m, release.BundlePlatform, "amd64", bundle.Inputs{Files: files, Notes: []byte("notes")}, dir); err != nil {
		t.Fatal(err)
	}
	bundletest.Sign(t, dir, f.key)
	data, err := os.ReadFile(bundletest.Tar(t, dir))
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// uploadBundle uploads body as a bundle of kind, declaring size bytes; a negative size declares none.
func (h *harness) uploadBundle(kind string, body io.Reader, size int64, s *session) *httptest.ResponseRecorder {
	h.t.Helper()
	req := httptest.NewRequest(http.MethodPut, pathUpdates+"/upload?kind="+kind, body)
	req.ContentLength = size
	req.RemoteAddr = testPeer
	req.Header.Set("Content-Type", "application/octet-stream")
	req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: s.cookie})
	req.Header.Set(auth.CSRFHeader, s.csrf)
	rec := httptest.NewRecorder()
	h.handler.ServeHTTP(rec, req)
	return rec
}

// waitLoad waits for the load in the background to end and release its admission, and returns its state.
func (f *updatesFixture) waitLoad(t *testing.T) update.LoadState {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		if f.loader.Last().State != update.StateRunning {
			if release, err := f.runner.Hold(); err == nil {
				release()
				return f.loader.Last()
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("the load did not end")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// entry is the newest audit entry of action.
func (h *harness) entry(action string) audit.Entry {
	h.t.Helper()
	entries := h.entries()
	for i := len(entries) - 1; i >= 0; i-- {
		if entries[i].Action == action {
			return entries[i]
		}
	}
	h.t.Fatalf("no audit entry %s", action)
	return audit.Entry{}
}

func updatesOf(t *testing.T, h *harness, s *session) Updates {
	t.Helper()
	rec := h.request(http.MethodGet, pathUpdates, nil, s)
	wantStatus(t, rec, http.StatusOK)
	var u Updates
	if err := json.Unmarshal(rec.Body.Bytes(), &u); err != nil {
		t.Fatal(err)
	}
	return u
}

func TestUpdatesUnavailable(t *testing.T) {
	h := newHarness(t)
	createAppliance(t, v1alpha1.SetupComplete)
	s := h.signIn()
	wantCode(t, h.request(http.MethodGet, pathUpdates, nil, s), http.StatusServiceUnavailable, codeUpdatesUnavailable)
	wantCode(t, h.request(http.MethodPost, pathUpdatesCheck, nil, s), http.StatusServiceUnavailable, codeUpdatesUnavailable)
	wantCode(t, h.uploadBundle("platform", strings.NewReader("x"), 1, s), http.StatusServiceUnavailable, codeUpdatesUnavailable)
	wantCode(t, h.request(http.MethodPost, pathUpdatesFetch, UpdateFetch{Kind: BundleKindPlatform, Version: "1.0.0"}, s),
		http.StatusServiceUnavailable, codeUpdatesUnavailable)
	wantCode(t, h.request(http.MethodGet, pathUpdates+"/notes/platform/1.0.0", nil, s), http.StatusServiceUnavailable, codeUpdatesUnavailable)
}

// TestUploadRefusals refuses an upload without its size, of an unknown kind or without the space for it, and keeps
// nothing of it.
func TestUploadRefusals(t *testing.T) {
	h := newHarness(t)
	createAppliance(t, v1alpha1.SetupComplete)
	f := h.withUpdates()
	s := h.signIn()
	wantCode(t, h.uploadBundle("platform", strings.NewReader("data"), -1, s), http.StatusBadRequest, codeInvalid)
	wantCode(t, h.uploadBundle("other", strings.NewReader("data"), 4, s), http.StatusBadRequest, codeInvalid)
	wantCode(t, h.uploadBundle("platform", strings.NewReader("da"), 4, s), http.StatusBadRequest, "incomplete")
	f.noSpace = true
	wantCode(t, h.uploadBundle("platform", strings.NewReader("data"), 4, s), http.StatusConflict, "no_space")
	if entries, _ := os.ReadDir(f.uploads); len(entries) != 0 {
		t.Errorf("the uploads directory keeps %v", entries)
	}
	if st := f.loader.Last(); st.State != "" {
		t.Errorf("a refused upload left the load state %+v", st)
	}
	if e := h.entry(string(AuditEntryActionUpdateUpload)); e.Details["refused"] != "no_space" {
		t.Errorf("audit entry %+v", e)
	}
}

// TestUploadNeedsThreeTimesItsSize refuses an upload unless three times its size is free: the stored file, and the
// two copies its load needs then.
func TestUploadNeedsThreeTimesItsSize(t *testing.T) {
	h := newHarness(t)
	createAppliance(t, v1alpha1.SetupComplete)
	h.withUpdates()
	s := h.signIn()
	var expected uint64
	// storage.Check refuses unless twice the expected size is free.
	h.srv.checkSpace = func(_ string, e uint64) error { expected = e; return storage.ErrNoSpace }
	const size = 1001
	wantCode(t, h.uploadBundle("platform", strings.NewReader(strings.Repeat("x", size)), size, s), http.StatusConflict, "no_space")
	if 2*expected < 3*size || 2*expected > 3*size+2 {
		t.Errorf("the upload of %d bytes asked for twice %d bytes free, want three times its size", size, expected)
	}
}

// TestUploadRefusedDuringUpdate refuses an upload while another long operation, such as an update job, holds the
// shared admission, and reads nothing of it.
func TestUploadRefusedDuringUpdate(t *testing.T) {
	h := newHarness(t)
	createAppliance(t, v1alpha1.SetupComplete)
	f := h.withUpdates()
	s := h.signIn()
	held, free := make(chan struct{}), make(chan struct{})
	go func() {
		_ = f.runner.Exclusive(func() error { close(held); <-free; return nil })
	}()
	<-held
	body := &countingBody{r: bytes.NewReader(f.signedBundle(t))}
	wantCode(t, h.uploadBundle("platform", body, int64(body.r.Len()), s), http.StatusConflict, codeUpdateBusy)
	wantCode(t, h.request(http.MethodPost, pathUpdatesFetch, UpdateFetch{Kind: BundleKindPlatform, Version: "9.0.0"}, s), http.StatusConflict, codeUpdateBusy)
	close(free)
	if body.n != 0 {
		t.Errorf("%d bytes of a refused upload were read", body.n)
	}
	if entries, _ := os.ReadDir(f.uploads); len(entries) != 0 {
		t.Errorf("the uploads directory keeps %v", entries)
	}
}

// TestReservationRefusesOtherOperationsAtOnce refuses a restore's or another admission while a load is reserved,
// without waiting for the load.
func TestReservationRefusesOtherOperationsAtOnce(t *testing.T) {
	h := newHarness(t)
	createAppliance(t, v1alpha1.SetupComplete)
	f := h.withUpdates()
	r, err := f.loader.Reserve(t.Context(), "platform", testUser)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- f.runner.Exclusive(func() error { return nil }) }()
	select {
	case err := <-done:
		if !errors.Is(err, backup.ErrBusy) {
			t.Errorf("Exclusive while a load is reserved = %v, want ErrBusy", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Exclusive waited for the load")
	}
	r.Cancel()
	if err := f.runner.Exclusive(func() error { return nil }); err != nil {
		t.Errorf("Exclusive after the reservation = %v", err)
	}
}

type countingBody struct {
	r *bytes.Reader
	n int
}

func (c *countingBody) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += n
	return n, err
}

// TestUploadLoadsInTheBackground answers 202 and loads the upload in the background; a refusal shows in the
// updates with its fixed reason, and the upload is removed.
func TestUploadLoadsInTheBackground(t *testing.T) {
	h := newHarness(t)
	createAppliance(t, v1alpha1.SetupComplete)
	f := h.withUpdates()
	s := h.signIn()
	body := strings.Repeat("not a bundle", 100)
	wantStatus(t, h.uploadBundle("platform", strings.NewReader(body), int64(len(body)), s), http.StatusAccepted)
	if st := f.waitLoad(t); st.State != update.StateRefused || st.Reason != update.InvalidBundle {
		t.Fatalf("load %+v", st)
	}
	u := updatesOf(t, h, s)
	if u.Load == nil || u.Load.State != BundleLoadStateRefused || u.Load.Reason == nil || *u.Load.Reason != update.InvalidBundle || u.Load.Kind != BundleKindPlatform {
		t.Errorf("load %+v", u.Load)
	}
	if entries, _ := os.ReadDir(f.uploads); len(entries) != 0 {
		t.Errorf("the uploads directory keeps %v", entries)
	}
}

// TestUpdatesListsBundles lists the bundles in the status with the links of their notes, and serves the notes.
func TestUpdatesListsBundles(t *testing.T) {
	h := newHarness(t)
	a := createAppliance(t, v1alpha1.SetupComplete)
	f := h.withUpdates()
	s := h.signIn()
	a.Status.Updates = &v1alpha1.UpdatesStatus{
		LastCheckError: update.Unreachable,
		Available:      []v1alpha1.BundleInfo{{Kind: "system", Version: "1.2.0", Arch: "amd64", SizeBytes: 10, Blocked: update.NeedsAppliance, Needs: "1.1.0"}},
		Loaded:         []v1alpha1.BundleInfo{{Kind: "platform", Version: "1.1.0", Arch: "amd64", ILM: "2.20.0"}},
	}
	if err := testClient.Status().Update(context.Background(), a); err != nil {
		t.Fatal(err)
	}
	u := updatesOf(t, h, s)
	if len(u.Available) != 1 || u.Available[0].Notes != pathUpdates+"/notes/system/1.2.0" || *u.Available[0].Blocked != NeedsAppliance ||
		*u.Available[0].Needs != "1.1.0" || u.LastCheckError == nil || *u.LastCheckError != UpdatesLastCheckErrorUnreachable {
		t.Errorf("updates %+v", u)
	}
	if len(u.Loaded) != 1 || *u.Loaded[0].Ilm != "2.20.0" || u.Load != nil {
		t.Errorf("updates %+v", u)
	}
	notes := filepath.Join(f.dir, "platform", "1.1.0-amd64", "notes.md")
	if err := os.MkdirAll(filepath.Dir(notes), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(notes, []byte("# 1.1.0\n<script>"), 0o600); err != nil {
		t.Fatal(err)
	}
	rec := h.request(http.MethodGet, pathUpdates+"/notes/platform/1.1.0", nil, s)
	wantStatus(t, rec, http.StatusOK)
	if rec.Body.String() != "# 1.1.0\n<script>" || !strings.HasPrefix(rec.Header().Get("Content-Type"), "text/markdown") ||
		rec.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Errorf("notes %q, %s", rec.Body.String(), rec.Header().Get("Content-Type"))
	}
	wantCode(t, h.request(http.MethodGet, pathUpdates+"/notes/platform/1.2.0", nil, s), http.StatusNotFound, codeNotFound)
}

// TestFetchAnswers refuses a fetch of a version that is not X.Y.Z and loads one in the background otherwise.
func TestFetchAnswers(t *testing.T) {
	h := newHarness(t)
	createAppliance(t, v1alpha1.SetupComplete)
	f := h.withUpdates()
	s := h.signIn()
	wantCode(t, h.request(http.MethodPost, pathUpdatesFetch, UpdateFetch{Kind: BundleKindPlatform, Version: "../1"}, s), http.StatusBadRequest, codeInvalid)
	wantStatus(t, h.request(http.MethodPost, pathUpdatesFetch, UpdateFetch{Kind: BundleKindPlatform, Version: "9.0.0"}, s), http.StatusAccepted)
	if st := f.waitLoad(t); st.State != update.StateFailed || st.Version != "9.0.0" {
		t.Errorf("load %+v", st)
	}
	if e := h.entry(update.AuditAction); e.Details["refused"] != update.Failed || e.User != testUser {
		t.Errorf("audit entry %+v", e)
	}
}

// TestCheckAnswers checks the repository and answers the updates with the check's fixed reason.
func TestCheckAnswers(t *testing.T) {
	h := newHarness(t)
	createAppliance(t, v1alpha1.SetupComplete)
	h.withUpdates()
	s := h.signIn()
	rec := h.request(http.MethodPost, pathUpdatesCheck, nil, s)
	wantStatus(t, rec, http.StatusOK)
	var u Updates
	if err := json.Unmarshal(rec.Body.Bytes(), &u); err != nil {
		t.Fatal(err)
	}
	if u.LastCheck == nil || u.LastCheckError == nil || *u.LastCheckError != UpdatesLastCheckErrorFailed {
		t.Errorf("updates %+v", u)
	}
	if e := h.entry(string(AuditEntryActionUpdateCheck)); e.Result != string(Failure) || e.Details[detailRefused] != update.Failed {
		t.Errorf("audit entry %+v", e)
	}
}

// updateAnswers loads a signed bundle whose push fails, fetches and checks online with failures that repeat the
// zot and the registry passwords, and adds the answers to answers.
func updateAnswers(t *testing.T, h *harness, s *session, answers *bytes.Buffer) {
	t.Helper()
	f := h.withUpdates()
	data := f.signedBundle(t)
	rec := h.uploadBundle("platform", bytes.NewReader(data), int64(len(data)), s)
	wantStatus(t, rec, http.StatusAccepted)
	answers.Write(rec.Body.Bytes())
	if st := f.waitLoad(t); st.State != update.StateFailed {
		t.Fatalf("load %+v, want the push to fail", st)
	}
	rec = h.request(http.MethodPost, pathUpdatesFetch, UpdateFetch{Kind: BundleKindPlatform, Version: "9.0.0"}, s)
	wantStatus(t, rec, http.StatusAccepted)
	answers.Write(rec.Body.Bytes())
	f.waitLoad(t)
	rec = h.request(http.MethodPost, pathUpdatesCheck, nil, s)
	wantStatus(t, rec, http.StatusOK)
	answers.Write(rec.Body.Bytes())
}

const pathUpdatesPlatform = pathUpdates + "/platform"

// fakePlatform records the updates started and refuses them with err.
type fakePlatform struct {
	err     error
	started []string
	// systemStarted are the system updates started.
	systemStarted []string
	// rollbackErr refuses a rollback; rollbackRefused is why one cannot start now.
	rollbackErr     error
	rollbackRefused string
	rolledBack      []rolledBack
}

func (f *fakePlatform) StartPlatform(_ context.Context, to, user string) error {
	if f.err != nil {
		return f.err
	}
	f.started = append(f.started, to+" by "+user)
	return nil
}

func (f *fakePlatform) StartSystem(_ context.Context, to, user string) error {
	if f.err != nil {
		return f.err
	}
	f.systemStarted = append(f.systemStarted, to+" by "+user)
	return nil
}

func (h *harness) withPlatform() *fakePlatform {
	h.withUpdates()
	p := &fakePlatform{}
	h.srv.deps.Platform = p
	return p
}

// TestPlatformUpdateNeedsConfirm refuses an update that is not confirmed or names no version X.Y.Z, and starts none.
func TestPlatformUpdateNeedsConfirm(t *testing.T) {
	h := newHarness(t)
	createAppliance(t, v1alpha1.SetupComplete)
	p := h.withPlatform()
	s := h.signIn()
	wantCode(t, h.request(http.MethodPost, pathUpdatesPlatform, PlatformUpdateStart{Version: "9.0.0"}, s), http.StatusBadRequest, codeInvalid)
	wantCode(t, h.request(http.MethodPost, pathUpdatesPlatform, PlatformUpdateStart{Version: "../9", Confirm: true}, s), http.StatusBadRequest, codeInvalid)
	if len(p.started) != 0 {
		t.Errorf("started %v", p.started)
	}
	if e := h.entry(update.AuditUpdateStart); e.Details[detailRefused] != codeInvalid || e.Details[detailVersion] != "../9" {
		t.Errorf("audit entry %+v", e)
	}
}

// TestPlatformUpdateStarts starts the update by the signed-in user with 202 and leaves its audit entry to the job.
func TestPlatformUpdateStarts(t *testing.T) {
	h := newHarness(t)
	createAppliance(t, v1alpha1.SetupComplete)
	p := h.withPlatform()
	s := h.signIn()
	wantStatus(t, h.request(http.MethodPost, pathUpdatesPlatform, PlatformUpdateStart{Version: "9.0.0", Confirm: true}, s), http.StatusAccepted)
	if len(p.started) != 1 || p.started[0] != "9.0.0 by "+testUser {
		t.Errorf("started %v", p.started)
	}
	for _, e := range h.entries() {
		if e.Action == update.AuditUpdateStart {
			t.Errorf("the API wrote the start's audit entry %+v", e)
		}
	}
}

// TestPlatformUpdateRefusals answers each refusal of the job with its code, records it, and answers a failure
// without its text.
func TestPlatformUpdateRefusals(t *testing.T) {
	h := newHarness(t)
	createAppliance(t, v1alpha1.SetupComplete)
	p := h.withPlatform()
	s := h.signIn()
	for _, c := range []struct {
		reason string
		status int
		code   string
	}{
		{update.UpdateRunning, http.StatusConflict, "update_running"},
		{update.BackupRunning, http.StatusConflict, "backup_running"},
		{update.RestoreRunning, http.StatusConflict, "restore_running"},
		{cluster.ReasonAddressChanging, http.StatusConflict, "address_changing"},
		{cluster.ReasonJoining, http.StatusConflict, "joining"},
		{cluster.ReasonActing, http.StatusConflict, "node_action"},
		{update.BundleLoading, http.StatusConflict, codeBundleLoading},
		{update.Busy, http.StatusConflict, codeUpdateBusy},
		{update.PlatformUpgrading, http.StatusConflict, "upgrade_in_progress"},
		{update.NotInstalled, http.StatusConflict, "not_installed"},
		{update.LastUpdateFailed, http.StatusConflict, "last_update_failed"},
		{update.SystemUpdateFailed, http.StatusConflict, "system_update_failed"},
		{update.OperatorOlderThanRunning, http.StatusConflict, "operator_older_than_running"},
		{update.NotFound, http.StatusNotFound, codeNotFound},
		{update.NoSpace, http.StatusConflict, "no_space"},
		{update.SameVersion, http.StatusConflict, "blocked"},
		{update.NeedsAppliance, http.StatusConflict, "blocked"},
		{update.InvalidMetadata, http.StatusConflict, "blocked"},
	} {
		p.err = &update.Error{Reason: c.reason}
		rec := h.request(http.MethodPost, pathUpdatesPlatform, PlatformUpdateStart{Version: "9.0.0", Confirm: true}, s)
		wantCode(t, rec, c.status, c.code)
		if e := h.entry(update.AuditUpdateStart); e.Details[detailRefused] != c.code || e.Details[detailVersion] != "9.0.0" || e.User != testUser {
			t.Errorf("%s: audit entry %+v", c.reason, e)
		}
	}
	p.err = fmt.Errorf("record the update: %w", errors.New("etcd says "+zotPassword))
	rec := h.request(http.MethodPost, pathUpdatesPlatform, PlatformUpdateStart{Version: "9.0.0", Confirm: true}, s)
	wantCode(t, rec, http.StatusInternalServerError, "internal")
	if strings.Contains(rec.Body.String(), zotPassword) {
		t.Errorf("the answer repeats the error: %s", rec.Body)
	}
	if len(p.started) != 0 {
		t.Errorf("started %v", p.started)
	}
}

// TestPlatformUpdateUnavailable answers 503 without the update jobs.
func TestPlatformUpdateUnavailable(t *testing.T) {
	h := newHarness(t)
	createAppliance(t, v1alpha1.SetupComplete)
	h.withUpdates()
	s := h.signIn()
	wantCode(t, h.request(http.MethodPost, pathUpdatesPlatform, PlatformUpdateStart{Version: "9.0.0", Confirm: true}, s),
		http.StatusServiceUnavailable, codeUpdatesUnavailable)
}

const pathUpdatesSystem = pathUpdates + "/system"

// TestSystemUpdateConfirmRequired refuses a system update that is not confirmed or names no version X.Y.Z, and
// starts none.
func TestSystemUpdateConfirmRequired(t *testing.T) {
	h := newHarness(t)
	createAppliance(t, v1alpha1.SetupComplete)
	p := h.withPlatform()
	s := h.signIn()
	wantCode(t, h.request(http.MethodPost, pathUpdatesSystem, SystemUpdateStart{Version: "9.0.0"}, s), http.StatusBadRequest, codeInvalid)
	wantCode(t, h.request(http.MethodPost, pathUpdatesSystem, SystemUpdateStart{Version: "../9", Confirm: true}, s), http.StatusBadRequest, codeInvalid)
	if len(p.systemStarted) != 0 || len(p.started) != 0 {
		t.Errorf("started %v %v", p.systemStarted, p.started)
	}
	if e := h.entry(update.AuditSystemUpdateStart); e.Details[detailRefused] != codeInvalid || e.Details[detailVersion] != "../9" {
		t.Errorf("audit entry %+v", e)
	}
}

// TestSystemUpdateStarts starts the system update by the signed-in user with 202 and leaves its audit entry to the job.
func TestSystemUpdateStarts(t *testing.T) {
	h := newHarness(t)
	createAppliance(t, v1alpha1.SetupComplete)
	p := h.withPlatform()
	s := h.signIn()
	wantStatus(t, h.request(http.MethodPost, pathUpdatesSystem, SystemUpdateStart{Version: "9.0.0", Confirm: true}, s), http.StatusAccepted)
	if len(p.systemStarted) != 1 || p.systemStarted[0] != "9.0.0 by "+testUser || len(p.started) != 0 {
		t.Errorf("started %v %v", p.systemStarted, p.started)
	}
	for _, e := range h.entries() {
		if e.Action == update.AuditSystemUpdateStart {
			t.Errorf("the API wrote the start's audit entry %+v", e)
		}
	}
}

// TestSystemUpdateRefusals answers each refusal of the job with its code and records it; a failure is answered
// without its text.
func TestSystemUpdateRefusals(t *testing.T) {
	h := newHarness(t)
	createAppliance(t, v1alpha1.SetupComplete)
	p := h.withPlatform()
	s := h.signIn()
	for _, c := range []struct {
		reason string
		status int
		code   string
	}{
		{update.UpdateRunning, http.StatusConflict, "update_running"},
		{update.BackupRunning, http.StatusConflict, "backup_running"},
		{update.RestoreRunning, http.StatusConflict, "restore_running"},
		{cluster.ReasonAddressChanging, http.StatusConflict, "address_changing"},
		{cluster.ReasonJoining, http.StatusConflict, "joining"},
		{cluster.ReasonActing, http.StatusConflict, "node_action"},
		{update.BundleLoading, http.StatusConflict, codeBundleLoading},
		{update.Busy, http.StatusConflict, codeUpdateBusy},
		{update.PlatformUpgrading, http.StatusConflict, "upgrade_in_progress"},
		{update.LastUpdateFailed, http.StatusConflict, "last_update_failed"},
		{update.SystemUpdateFailed, http.StatusConflict, "system_update_failed"},
		{update.KubernetesOlderThanRunning, http.StatusConflict, "kubernetes_older_than_running"},
		{update.NotFound, http.StatusNotFound, codeNotFound},
		{update.NoSpace, http.StatusConflict, "no_space"},
		{update.NotInstalled, http.StatusConflict, "not_installed"},
		{update.BundleUnavailable, http.StatusConflict, "bundle_unavailable"},
		{update.InvalidBundle, http.StatusConflict, "invalid_bundle"},
		{update.KubernetesMinorSkip, http.StatusConflict, "kubernetes_minor_skip"},
		{update.ClusterNotReady, http.StatusConflict, "cluster_not_ready"},
		{update.UnmirroredRegistry, http.StatusConflict, "unmirrored_registry"},
		{update.SameVersion, http.StatusConflict, "blocked"},
		{update.NeedsAppliance, http.StatusConflict, "blocked"},
	} {
		p.err = &update.Error{Reason: c.reason}
		rec := h.request(http.MethodPost, pathUpdatesSystem, SystemUpdateStart{Version: "9.0.0", Confirm: true}, s)
		wantCode(t, rec, c.status, c.code)
		if e := h.entry(update.AuditSystemUpdateStart); e.Details[detailRefused] != c.code || e.Details[detailVersion] != "9.0.0" || e.User != testUser {
			t.Errorf("%s: audit entry %+v", c.reason, e)
		}
	}
	p.err = &update.Error{Reason: update.NotFound}
	if rec := h.request(http.MethodPost, pathUpdatesSystem, SystemUpdateStart{Version: "9.0.0", Confirm: true}, s); strings.Contains(rec.Body.String(), "online") {
		t.Errorf("a system bundle is never found online: %s", rec.Body)
	}
	p.err = fmt.Errorf("record the update: %w", errors.New("etcd says "+zotPassword))
	rec := h.request(http.MethodPost, pathUpdatesSystem, SystemUpdateStart{Version: "9.0.0", Confirm: true}, s)
	wantCode(t, rec, http.StatusInternalServerError, "internal")
	if strings.Contains(rec.Body.String(), zotPassword) {
		t.Errorf("the answer repeats the error: %s", rec.Body)
	}
}

// TestSystemUpdateUnavailable answers 503 without the update jobs.
func TestSystemUpdateUnavailable(t *testing.T) {
	h := newHarness(t)
	createAppliance(t, v1alpha1.SetupComplete)
	h.withUpdates()
	s := h.signIn()
	wantCode(t, h.request(http.MethodPost, pathUpdatesSystem, SystemUpdateStart{Version: "9.0.0", Confirm: true}, s),
		http.StatusServiceUnavailable, codeUpdatesUnavailable)
}

// TestUpdatesShowTheUpdate answers the updates with the progress of the latest update.
func TestUpdatesShowTheUpdate(t *testing.T) {
	h := newHarness(t)
	createAppliance(t, v1alpha1.SetupComplete)
	h.withPlatform()
	s := h.signIn()
	started := metav1.NewTime(time.Date(2026, 11, 24, 10, 0, 0, 0, time.UTC))
	setStatus(t, func(st *v1alpha1.ApplianceStatus) {
		st.Update = &v1alpha1.UpdateStatus{
			Kind: "platform", From: "2.19.0", To: "2.20.0", Step: update.StepOperator, Backup: "b-1", StartedAt: started,
			PointOfNoReturn: true,
		}
	})
	u := updatesOf(t, h, s)
	want := UpdateProgress{
		Kind: UpdateProgressKindPlatform, From: "2.19.0", To: "2.20.0", Step: optional(update.StepOperator), Backup: optional("b-1"),
		StartedAt: started.Time, PointOfNoReturn: true,
	}
	if u.Update != nil && u.Update.StartedAt.Equal(want.StartedAt) {
		want.StartedAt = u.Update.StartedAt
	}
	if u.Update == nil || !reflect.DeepEqual(*u.Update, want) {
		t.Errorf("update %+v, want %+v", u.Update, want)
	}
}

// TestUpdatesShowEachNode answers the progress of a system update on each node of a cluster, without its boot IDs,
// and the number of voting nodes.
func TestUpdatesShowEachNode(t *testing.T) {
	h := newHarness(t)
	a := createAppliance(t, v1alpha1.SetupComplete)
	h.withPlatform()
	s := h.signIn()
	if u := updatesOf(t, h, s); u.VotingNodes == nil || *u.VotingNodes != 1 {
		t.Errorf("voting nodes %v, want 1", u.VotingNodes)
	}
	a.Spec.Cluster.Nodes = append(a.Spec.Cluster.Nodes,
		v1alpha1.ClusterNode{HostName: "node-b.example.com", Role: v1alpha1.NodeRoleVoting},
		v1alpha1.ClusterNode{HostName: "node-w.example.com", Role: v1alpha1.NodeRoleWorker})
	if err := testClient.Update(context.Background(), a); err != nil {
		t.Fatal(err)
	}
	setStatus(t, func(st *v1alpha1.ApplianceStatus) {
		st.Update = &v1alpha1.UpdateStatus{
			Kind: "system", From: "1.0.0", To: "1.1.0", Step: update.StepTalos, StartedAt: metav1.Now(),
			Nodes: []v1alpha1.NodeUpdate{
				{Name: "node-w.example.com", Step: update.NodeStepUndrain, Boot: "boot-1", Done: true},
				{Name: "node-b.example.com", Step: update.NodeStepGate, Boot: "boot-2"},
				{Name: "appliance.example.com"},
			},
		}
	})
	u := updatesOf(t, h, s)
	want := []NodeUpdateProgress{
		{Name: "node-w.example.com", Step: optional(update.NodeStepUndrain), Done: true},
		{Name: "node-b.example.com", Step: optional(update.NodeStepGate)},
		{Name: "appliance.example.com"},
	}
	if u.Update == nil || u.Update.Nodes == nil || !reflect.DeepEqual(*u.Update.Nodes, want) {
		t.Errorf("update %+v, want the nodes %+v", u.Update, want)
	}
	if u.VotingNodes == nil || *u.VotingNodes != 2 {
		t.Errorf("voting nodes %v, want 2", u.VotingNodes)
	}
}

// TestUpdatesTellAnExternalDatabase answers whether the platform uses an external database, from which a platform
// update cannot be rolled back.
func TestUpdatesTellAnExternalDatabase(t *testing.T) {
	h := newHarness(t)
	a := createAppliance(t, v1alpha1.SetupComplete)
	h.withPlatform()
	s := h.signIn()
	if u := updatesOf(t, h, s); u.ExternalDatabase {
		t.Error("an external database reported without one")
	}
	a.Spec.Platform = &v1alpha1.PlatformSpec{Database: &v1alpha1.ExternalDatabase{Host: "db.example.com", Port: 5432, Name: "ilm", CredentialsRef: DatabaseSecretName}}
	if err := testClient.Update(context.Background(), a); err != nil {
		t.Fatal(err)
	}
	if u := updatesOf(t, h, s); !u.ExternalDatabase {
		t.Error("the external database is not reported")
	}
}

// TestClusterNotReadyText names what refuses a system update of a cluster: a node not ready, an unhealthy etcd
// member or a pinned platform pod not ready, never a voting node in maintenance, which counts as in service.
func TestClusterNotReadyText(t *testing.T) {
	e, ok := systemRefusals[update.ClusterNotReady].body.(Error)
	if !ok || !strings.Contains(e.Message, "database instance or messaging member is not ready") ||
		strings.Contains(e.Message, "maintenance") {
		t.Errorf("refusal %+v", systemRefusals[update.ClusterNotReady])
	}
}

// TestRollingRequiresConfirmationForUSBHSMNode refuses a system update while a usb HSM profile names a node it drains
// and reboots, until the request confirms it; the answer names each such profile and its node. Network profiles need
// no confirmation.
func TestRollingRequiresConfirmationForUSBHSMNode(t *testing.T) {
	h := newHarness(t)
	createAppliance(t, v1alpha1.SetupComplete)
	p := h.withPlatform()
	s := h.signIn()
	a := getAppliance(t)
	a.Spec.Cluster.Nodes = append(a.Spec.Cluster.Nodes, v1alpha1.ClusterNode{HostName: "node2.example.com"})
	a.Spec.Hsm = []v1alpha1.HsmProfile{
		{Name: "soft", Kind: v1alpha1.HsmKindNetwork, Vendor: v1alpha1.HsmVendorSoftHSM},
		{Name: "yubi-1", Kind: v1alpha1.HsmKindUSB, Vendor: v1alpha1.HsmVendorYubiHSM, Node: "node2.example.com"},
		{Name: "yubi-2", Kind: v1alpha1.HsmKindUSB, Vendor: v1alpha1.HsmVendorYubiHSM, Node: "appliance.example.com"},
	}
	if err := testClient.Update(context.Background(), a); err != nil {
		t.Fatal(err)
	}

	for _, confirmHsm := range []*bool{nil, ptr(false)} {
		rec := h.request(http.MethodPost, pathUpdatesSystem, SystemUpdateStart{Version: "9.0.0", Confirm: true, ConfirmHsm: confirmHsm}, s)
		wantCode(t, rec, http.StatusBadRequest, codeInvalid)
		var e Error
		decode(t, rec, &e)
		if e.Field == nil || *e.Field != "confirmHsm" {
			t.Errorf("answer %+v, want field confirmHsm", e)
		}
		for _, want := range []string{"yubi-1 on node2.example.com", "yubi-2 on appliance.example.com"} {
			if !strings.Contains(e.Message, want) {
				t.Errorf("message %q does not name %s", e.Message, want)
			}
		}
		if strings.Contains(e.Message, "soft") {
			t.Errorf("message %q names the network profile", e.Message)
		}
	}
	if len(p.systemStarted) != 0 {
		t.Fatalf("started %v without the HSM confirmation", p.systemStarted)
	}
	if e := h.entry(update.AuditSystemUpdateStart); e.Details[detailRefused] != codeInvalid {
		t.Errorf("audit entry %+v", e)
	}
	wantStatus(t, h.request(http.MethodPost, pathUpdatesSystem, SystemUpdateStart{Version: "9.0.0", Confirm: true, ConfirmHsm: ptr(true)}, s), http.StatusAccepted)
	if len(p.systemStarted) != 1 {
		t.Errorf("started %v, want the confirmed update", p.systemStarted)
	}

	// Without usb profiles no confirmation is needed.
	a = getAppliance(t)
	a.Spec.Hsm = a.Spec.Hsm[:1]
	if err := testClient.Update(context.Background(), a); err != nil {
		t.Fatal(err)
	}
	wantStatus(t, h.request(http.MethodPost, pathUpdatesSystem, SystemUpdateStart{Version: "9.0.0", Confirm: true}, s), http.StatusAccepted)
}

// TestHsmConfirmationReadsTheProfilesPastTheCache needs the confirmation for a usb profile the cache does not hold
// yet, as right after it was saved.
func TestHsmConfirmationReadsTheProfilesPastTheCache(t *testing.T) {
	stale := interceptor.NewClient(watchingClient(t), interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			err := c.Get(ctx, key, obj, opts...)
			if a, ok := obj.(*v1alpha1.Appliance); ok {
				a.Spec.Hsm = nil
			}
			return err
		},
	})
	h := newHarnessAs(t, stale)
	h.srv.deps.Reader = testClient
	createAppliance(t, v1alpha1.SetupComplete)
	p := h.withPlatform()
	s := h.signIn()
	a := getAppliance(t)
	a.Spec.Hsm = []v1alpha1.HsmProfile{{Name: "yubi-1", Kind: v1alpha1.HsmKindUSB, Vendor: v1alpha1.HsmVendorYubiHSM, Node: "appliance.example.com"}}
	if err := testClient.Update(context.Background(), a); err != nil {
		t.Fatal(err)
	}
	rec := h.request(http.MethodPost, pathUpdatesSystem, SystemUpdateStart{Version: "9.0.0", Confirm: true}, s)
	wantCode(t, rec, http.StatusBadRequest, codeInvalid)
	if len(p.systemStarted) != 0 {
		t.Errorf("started %v without the HSM confirmation", p.systemStarted)
	}
}

// TestUnconfirmedSystemUpdateWaitsForAnHsmSave checks the HSM profiles of an unconfirmed system update only once a
// save in progress is done, so that a USB profile it saves is seen.
func TestUnconfirmedSystemUpdateWaitsForAnHsmSave(t *testing.T) {
	h := newHarness(t)
	createAppliance(t, v1alpha1.SetupComplete)
	p := h.withPlatform()
	s := h.signIn()
	h.srv.hsmMu.Lock()
	answered := make(chan *httptest.ResponseRecorder)
	go func() {
		answered <- h.request(http.MethodPost, pathUpdatesSystem, SystemUpdateStart{Version: "9.0.0", Confirm: true}, s)
	}()
	select {
	case <-answered:
		t.Fatal("the update was answered during an HSM save")
	case <-time.After(200 * time.Millisecond):
	}
	a := getAppliance(t)
	a.Spec.Hsm = []v1alpha1.HsmProfile{{Name: "yubi-1", Kind: v1alpha1.HsmKindUSB, Vendor: v1alpha1.HsmVendorYubiHSM, Node: "appliance.example.com"}}
	if err := testClient.Update(context.Background(), a); err != nil {
		t.Fatal(err)
	}
	h.srv.hsmMu.Unlock()
	wantCode(t, <-answered, http.StatusBadRequest, codeInvalid)
	if len(p.systemStarted) != 0 {
		t.Errorf("started %v without the HSM confirmation", p.systemStarted)
	}
}

// TestSystemUpdateWithoutApplianceNeedsNoHsmConfirmation leaves the answer to the update's own refusal when there is
// no Appliance.
func TestSystemUpdateWithoutApplianceNeedsNoHsmConfirmation(t *testing.T) {
	h := newHarness(t)
	p := h.withPlatform()
	s := h.signIn()
	p.err = &update.Error{Reason: update.NotInstalled}
	wantCode(t, h.request(http.MethodPost, pathUpdatesSystem, SystemUpdateStart{Version: "9.0.0", Confirm: true}, s), http.StatusConflict, "not_installed")
}
