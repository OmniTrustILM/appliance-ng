package api

import (
	"context"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/OmniTrustILM/appliance-ng/internal/support"
)

const (
	pathSupportBundle = "/appliance/api/v1/support/bundle"
	pathSupportFile   = pathSupportBundle + "/file"
)

// fakeSupport is a SupportBundles whose answers the test sets.
type fakeSupport struct {
	startErr, deleteErr error
	started             []support.Options
	status              support.Status
	file                string
	deleted             int
}

func (f *fakeSupport) Start(_ context.Context, o support.Options) error {
	f.started = append(f.started, o)
	return f.startErr
}

func (f *fakeSupport) Status() support.Status { return f.status }

func (f *fakeSupport) Open() (*os.File, int64, string, error) {
	if f.file == "" {
		return nil, 0, "", support.ErrNoBundle
	}
	file, err := os.Open(f.file)
	if err != nil {
		return nil, 0, "", err
	}
	info, err := file.Stat()
	if err != nil {
		return nil, 0, "", err
	}
	return file, info.Size(), filepath.Base(f.file), nil
}

func (f *fakeSupport) Delete() error {
	f.deleted++
	return f.deleteErr
}

func withSupport(h *harness) *fakeSupport {
	f := &fakeSupport{}
	h.srv.deps.Support = f
	return f
}

func TestPostSupportBundle(t *testing.T) {
	h := newHarness(t)
	f := withSupport(h)
	s := h.signIn()
	rec := h.request(http.MethodPost, pathSupportBundle, SupportBundleRequest{
		Window: ptr(SupportBundleRequestWindowN6h), IncludeIlmLogs: ptr(true), Encrypt: ptr(true),
	}, s)
	wantStatus(t, rec, http.StatusAccepted)
	if want := (support.Options{Window: "6h", IncludeILMLogs: true, Encrypt: true}); len(f.started) != 1 || f.started[0] != want {
		t.Errorf("started %+v, want %+v", f.started, want)
	}
	e := h.entry(string(AuditEntryActionSupportBundleCreate))
	want := map[string]string{"window": "6h", "includeIlmLogs": "true", "encrypt": "true"}
	if e.Result != string(Success) || e.User != testUser || !maps.Equal(e.Details, want) {
		t.Errorf("audit entry %+v, want success with %v", e, want)
	}
}

func TestPostSupportBundleDefaults(t *testing.T) {
	h := newHarness(t)
	f := withSupport(h)
	s := h.signIn()
	wantStatus(t, h.request(http.MethodPost, pathSupportBundle, nil, s), http.StatusAccepted)
	if len(f.started) != 1 || f.started[0] != (support.Options{}) {
		t.Errorf("started %+v, want the zero options, which the collector defaults", f.started)
	}
	want := map[string]string{"window": "24h", "includeIlmLogs": "false", "encrypt": "false"}
	if got := h.entry(string(AuditEntryActionSupportBundleCreate)).Details; !maps.Equal(got, want) {
		t.Errorf("audit details %v, want %v", got, want)
	}
}

func TestPostSupportBundleRecordsAnInvalidWindowAsInvalid(t *testing.T) {
	h := newHarness(t)
	withSupport(h).startErr = support.ErrBadWindow
	s := h.signIn()
	rec := h.request(http.MethodPost, pathSupportBundle, map[string]any{"window": strings.Repeat("x", 4096)}, s)
	wantStatus(t, rec, http.StatusBadRequest)
	if got := h.entry(string(AuditEntryActionSupportBundleCreate)).Details["window"]; got != "invalid" {
		t.Errorf("audit window %q, want invalid", got)
	}
}

func TestPostSupportBundleRefused(t *testing.T) {
	tests := map[string]struct {
		err    error
		status int
		code   string
		field  string
	}{
		"busy":          {support.ErrBusy, http.StatusConflict, "support_bundle_running", ""},
		"bad window":    {support.ErrBadWindow, http.StatusBadRequest, "invalid", "window"},
		"no encryption": {support.ErrNoRecipient, http.StatusBadRequest, "invalid", "encrypt"},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			withSupport(h).startErr = tc.err
			s := h.signIn()
			rec := h.request(http.MethodPost, pathSupportBundle, SupportBundleRequest{Window: ptr(SupportBundleRequestWindowN6h)}, s)
			wantStatus(t, rec, tc.status)
			var body Error
			decode(t, rec, &body)
			if body.Code != tc.code || (tc.field != "" && (body.Field == nil || *body.Field != tc.field)) {
				t.Errorf("answer %+v, want code %s and field %q", body, tc.code, tc.field)
			}
			if e := h.entry(string(AuditEntryActionSupportBundleCreate)); e.Result != string(Failure) {
				t.Errorf("audit result %q, want failure", e.Result)
			}
		})
	}
}

func TestGetSupportBundleStatus(t *testing.T) {
	created := time.Date(2026, 12, 14, 9, 0, 0, 0, time.UTC)
	tests := map[string]struct {
		status support.Status
		check  func(*testing.T, SupportBundleStatus)
	}{
		"none": {
			support.Status{State: support.StateNone, EncryptAvailable: true},
			func(t *testing.T, got SupportBundleStatus) {
				if got.State != SupportStateNone || !got.EncryptAvailable || got.Step != nil || got.FileName != nil || got.Created != nil {
					t.Errorf("status %+v, want none and encryption available", got)
				}
			},
		},
		"running": {
			support.Status{
				State: support.StateRunning, Step: support.StepLogs, Progress: 50, Created: created,
				Options: support.Options{Window: "6h", IncludeILMLogs: true},
			},
			func(t *testing.T, got SupportBundleStatus) {
				if got.State != SupportStateRunning || got.Step == nil || *got.Step != SupportStepLogs || got.Progress != 50 {
					t.Errorf("status %+v, want running at the logs step, 50%%", got)
				}
				if got.FileName != nil || got.SizeBytes != nil || got.Window == nil || *got.Window != SupportBundleStatusWindowN6h || got.IncludeIlmLogs == nil || !*got.IncludeIlmLogs {
					t.Errorf("status %+v, want the options and no file", got)
				}
			},
		},
		"ready": {
			support.Status{
				State: support.StateReady, Progress: 100, Created: created, SizeBytes: 2048, FileName: "appliance-support-ilm.tar.gz.age",
				Options: support.Options{Window: "all", Encrypt: true},
			},
			func(t *testing.T, got SupportBundleStatus) {
				if got.FileName == nil || *got.FileName != "appliance-support-ilm.tar.gz.age" || got.SizeBytes == nil || *got.SizeBytes != 2048 ||
					got.Step != nil || got.Encrypted == nil || !*got.Encrypted || got.Created == nil || !got.Created.Equal(created) {
					t.Errorf("status %+v, want the finished encrypted file", got)
				}
			},
		},
		"failed": {
			support.Status{State: support.StateFailed, Progress: 50, Created: created, Error: "disk full", Options: support.Options{Window: "24h"}},
			func(t *testing.T, got SupportBundleStatus) {
				if got.Error == nil || *got.Error != "disk full" || got.FileName != nil {
					t.Errorf("status %+v, want the error and no file", got)
				}
			},
		},
		"adopted": {
			support.Status{State: support.StateReady, Progress: 100, Created: created, FileName: "appliance-support-ilm.tar.gz"},
			func(t *testing.T, got SupportBundleStatus) {
				if got.Window != nil || got.IncludeIlmLogs != nil || got.FileName == nil {
					t.Errorf("status %+v, want neither window nor ILM logs for an adopted bundle", got)
				}
			},
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			withSupport(h).status = tc.status
			rec := h.request(http.MethodGet, pathSupportBundle, nil, h.signIn())
			wantStatus(t, rec, http.StatusOK)
			var got SupportBundleStatus
			decode(t, rec, &got)
			tc.check(t, got)
		})
	}
}

func supportFile(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "appliance-support-ilm-20261214T090000Z.tar.gz")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestGetSupportBundleFile(t *testing.T) {
	h := newHarness(t)
	f := withSupport(h)
	f.file = supportFile(t, "bundle bytes")
	rec := h.request(http.MethodGet, pathSupportFile, nil, h.signIn())
	wantStatus(t, rec, http.StatusOK)
	if got := rec.Body.String(); got != "bundle bytes" {
		t.Errorf("body %q", got)
	}
	if got, want := rec.Header().Get("Content-Disposition"), "attachment; filename=appliance-support-ilm-20261214T090000Z.tar.gz"; got != want {
		t.Errorf("Content-Disposition %q, want %q", got, want)
	}
	if rec.Header().Get("Content-Type") != "application/octet-stream" || rec.Header().Get("Content-Length") != "12" {
		t.Errorf("headers %v", rec.Header())
	}
	e := h.entry(string(AuditEntryActionSupportBundleDownload))
	if e.Result != string(Success) || e.User != testUser || e.Details["fileName"] != "appliance-support-ilm-20261214T090000Z.tar.gz" {
		t.Errorf("audit entry %+v", e)
	}
}

func TestGetSupportBundleFileWithoutBundle(t *testing.T) {
	h := newHarness(t)
	withSupport(h)
	wantStatus(t, h.request(http.MethodGet, pathSupportFile, nil, h.signIn()), http.StatusNotFound)
	for _, e := range h.entries() {
		if e.Action == string(AuditEntryActionSupportBundleDownload) {
			t.Errorf("an audit entry %+v for a download that did not happen", e)
		}
	}
}

func TestGetSupportBundleFileNeedsTheAuditEntry(t *testing.T) {
	h := newHarness(t)
	f := withSupport(h)
	f.file = supportFile(t, "bundle bytes")
	s := h.signIn()
	h.srv.deps.Audit = failingAudit{}
	h.handler = h.srv.Handler()
	rec := h.request(http.MethodGet, pathSupportFile, nil, s)
	wantStatus(t, rec, http.StatusInternalServerError)
	if strings.Contains(rec.Body.String(), "bundle bytes") {
		t.Errorf("the bundle was sent without its audit entry")
	}
}

// closedBundle is a SupportBundles whose file cannot be read, so that the download fails once its headers are sent.
type closedBundle struct{ *fakeSupport }

func (c closedBundle) Open() (*os.File, int64, string, error) {
	f, size, name, err := c.fakeSupport.Open()
	if err == nil {
		_ = f.Close()
	}
	return f, size, name, err
}

func TestGetSupportBundleFileAbortsOnAMidStreamFailure(t *testing.T) {
	h := newHarness(t)
	f := withSupport(h)
	f.file = supportFile(t, "bundle bytes")
	h.srv.deps.Support = closedBundle{f}
	h.handler = h.srv.Handler()
	s := h.signIn()
	var rec *httptest.ResponseRecorder
	var aborted any
	func() {
		defer func() { aborted = recover() }()
		rec = h.request(http.MethodGet, pathSupportFile, nil, s)
	}()
	if aborted != http.ErrAbortHandler {
		t.Errorf("handler ended with %v, want the connection aborted", aborted)
	}
	if got := strings.Count(h.logs.String(), "support bundle download failed"); got != 1 {
		t.Errorf("the failure is logged %d times, want once: %s", got, h.logs)
	}
	if rec != nil && strings.Contains(rec.Body.String(), `"code"`) {
		t.Errorf("an error was written into the file: %s", rec.Body)
	}
}

func TestDeleteSupportBundle(t *testing.T) {
	h := newHarness(t)
	f := withSupport(h)
	s := h.signIn()
	wantStatus(t, h.request(http.MethodDelete, pathSupportBundle, nil, s), http.StatusNoContent)
	if f.deleted != 1 {
		t.Errorf("deleted %d times, want once", f.deleted)
	}
	if e := h.entry(string(AuditEntryActionSupportBundleDelete)); e.Result != string(Success) || e.User != testUser {
		t.Errorf("audit entry %+v", e)
	}
}

func TestDeleteSupportBundleRefused(t *testing.T) {
	tests := map[string]struct {
		err    error
		status int
	}{
		"running": {support.ErrBusy, http.StatusConflict},
		"none":    {support.ErrNoBundle, http.StatusNotFound},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			withSupport(h).deleteErr = tc.err
			wantStatus(t, h.request(http.MethodDelete, pathSupportBundle, nil, h.signIn()), tc.status)
			if e := h.entry(string(AuditEntryActionSupportBundleDelete)); e.Result != string(Failure) {
				t.Errorf("audit result %q, want failure", e.Result)
			}
		})
	}
}

func TestSupportUnavailable(t *testing.T) {
	h := newHarness(t)
	s := h.signIn()
	for _, tc := range []struct{ method, path string }{
		{http.MethodGet, pathSupportBundle}, {http.MethodPost, pathSupportBundle},
		{http.MethodDelete, pathSupportBundle}, {http.MethodGet, pathSupportFile},
	} {
		rec := h.request(tc.method, tc.path, nil, s)
		wantStatus(t, rec, http.StatusServiceUnavailable)
		var body Error
		decode(t, rec, &body)
		if body.Code != "support_unavailable" {
			t.Errorf("%s %s answered %+v", tc.method, tc.path, body)
		}
	}
	for _, e := range h.entries() {
		if strings.HasPrefix(e.Action, "support-bundle") {
			t.Errorf("an audit entry %+v for an unavailable operation", e)
		}
	}
}
