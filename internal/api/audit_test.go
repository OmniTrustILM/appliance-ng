package api

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/OmniTrustILM/appliance-ng/api/v1alpha1"
	"github.com/OmniTrustILM/appliance-ng/internal/audit"
	"github.com/OmniTrustILM/appliance-ng/internal/auth"
)

func TestAuditEntryPerMutation(t *testing.T) {
	h := newHarness(t)
	createAppliance(t, v1alpha1.SetupPart2)

	// An unknown user name is not recorded: it may be a password typed into the wrong field.
	wantStatus(t, h.request(http.MethodPost, "/appliance/api/v1/session", signInBody("someone", "wrong password value", "000000"), nil), http.StatusBadRequest)
	wantStatus(t, h.request(http.MethodPost, "/appliance/api/v1/session", signInBody(testUser, "wrong password value", "000000"), nil), http.StatusBadRequest)
	s := h.signIn()
	wantStatus(t, h.request(http.MethodGet, "/appliance/api/v1/status", nil, s), http.StatusOK)
	wantStatus(t, h.request(http.MethodPut, "/appliance/api/v1/wizard/platform", PlatformSettings{HostName: "ilm.example.com", Components: []string{"ejbca-ng-connector"}, Mail: validMail()}, s), http.StatusAccepted)
	wantStatus(t, h.request(http.MethodPut, "/appliance/api/v1/wizard/platform", PlatformSettings{HostName: "bad", Components: []string{}}, s), http.StatusBadRequest)
	wantStatus(t, h.request(http.MethodPut, "/appliance/api/v1/wizard/platform", PlatformSettings{HostName: "ilm.example.com", Components: []string{}}, &session{cookie: s.cookie, csrf: "x"}), http.StatusForbidden)
	wantStatus(t, h.request(http.MethodPost, "/appliance/api/v1/platform/admin-credential", map[string]string{"password": "a long enough password"}, s), http.StatusNotFound)
	wantStatus(t, h.request(http.MethodDelete, "/appliance/api/v1/session", nil, s), http.StatusNoContent)
	// Neither a change without a session nor a sign-in while locked is audited.
	wantStatus(t, h.request(http.MethodDelete, "/appliance/api/v1/session", nil, s), http.StatusUnauthorized)
	for range 5 {
		h.request(http.MethodPost, "/appliance/api/v1/session", signInBody(testUser, "wrong password value", "000000"), nil)
	}
	wantStatus(t, h.request(http.MethodPost, "/appliance/api/v1/session", signInBody(testUser, testPassword, h.code()), nil), http.StatusUnauthorized)

	got := h.entries()
	got = got[:len(got)-5] // the five failed sign-ins before the lock
	want := []struct {
		user   string
		action AuditEntryAction
		result AuditEntryResult
		paths  []string
	}{
		{"", AuditEntryActionSignIn, Failure, nil},
		{testUser, AuditEntryActionSignIn, Failure, nil},
		{testUser, AuditEntryActionSignIn, Success, nil},
		{testUser, AuditEntryActionWizardPlatform, Success, []string{
			"spec.mail", "spec.mail.credentialsRef", "spec.platform",
		}},
		{testUser, AuditEntryActionWizardPlatform, Failure, nil},
		{testUser, AuditEntryActionWizardPlatform, Denied, nil},
		{testUser, AuditEntryActionAdminCredential, Failure, nil},
		{testUser, AuditEntryActionSignOut, Success, nil},
	}
	if len(got) != len(want) {
		t.Fatalf("audit entries = %+v, want %d", got, len(want))
	}
	for i, w := range want {
		g := got[i]
		if g.User != w.user || g.Action != string(w.action) || g.Result != string(w.result) || !slices.Equal(g.Paths, w.paths) || g.Time.IsZero() {
			t.Errorf("entry %d = %+v, want %+v", i, g, w)
		}
	}
}

func TestAnonymousChangesAreNotAudited(t *testing.T) {
	h := newHarness(t)
	createAppliance(t, v1alpha1.SetupPart2)
	stale := &session{cookie: "not-a-session", csrf: "x"}
	for range 50 {
		wantStatus(t, h.request(http.MethodPut, "/appliance/api/v1/wizard/platform", PlatformSettings{HostName: "ilm.example.com", Components: []string{}}, stale), http.StatusUnauthorized)
		wantStatus(t, h.request(http.MethodPost, "/appliance/api/v1/platform/admin-credential", map[string]string{"password": credentialPassword}, nil), http.StatusUnauthorized)
		wantStatus(t, h.request(http.MethodDelete, "/appliance/api/v1/session", nil, nil), http.StatusUnauthorized)
	}
	if got := h.entries(); len(got) != 0 {
		t.Errorf("anonymous requests wrote %d audit entries, want none", len(got))
	}
}

func TestAuditPathsOfAChange(t *testing.T) {
	h := newHarness(t)
	createAppliance(t, v1alpha1.SetupPart2)
	s := h.signIn()
	body := PlatformSettings{HostName: "ilm.example.com", Components: []string{"ejbca-ng-connector"}, Mail: validMail()}
	wantStatus(t, h.request(http.MethodPut, "/appliance/api/v1/wizard/platform", body, s), http.StatusAccepted)
	body.Components = []string{"common-credential-provider"}
	body.Mail.From = "alerts@example.com"
	body.Mail.Password = nil
	wantStatus(t, h.request(http.MethodPut, "/appliance/api/v1/wizard/platform", body, s), http.StatusAccepted)
	wantStatus(t, h.request(http.MethodPut, "/appliance/api/v1/wizard/platform", body, s), http.StatusAccepted)
	body.Mail.Password = ptr("another-secret-value")
	wantStatus(t, h.request(http.MethodPut, "/appliance/api/v1/wizard/platform", body, s), http.StatusAccepted)

	got := h.entries()
	for i, want := range [][]string{
		{"spec.mail.from", "spec.platform.components"},
		nil,
		{"spec.mail.credentialsRef"},
	} {
		if e := got[len(got)-3+i]; !slices.Equal(e.Paths, want) {
			t.Errorf("paths of change %d = %v, want %v", i, e.Paths, want)
		}
	}
}

func TestGetAudit(t *testing.T) {
	h := newHarness(t)
	s := h.signIn()
	h.signIn()
	h.signIn()

	rec := h.request(http.MethodGet, "/appliance/api/v1/audit?limit=2", nil, s)
	wantStatus(t, rec, http.StatusOK)
	var got AuditLog
	decode(t, rec, &got)
	if len(got.Items) != 2 || !got.Items[0].Time.After(got.Items[1].Time) || got.Items[0].Action != AuditEntryActionSignIn || got.Items[0].Paths == nil {
		t.Errorf("audit = %+v, want the two newest sign-ins, newest first", got.Items)
	}
	decode(t, h.request(http.MethodGet, "/appliance/api/v1/audit", nil, s), &got)
	if len(got.Items) != 3 {
		t.Errorf("audit = %d entries, want 3", len(got.Items))
	}
	for _, q := range []string{"limit=0", "limit=1001", "limit=x", "before=x", "before=" + strings.Repeat("A", 64)} {
		wantStatus(t, h.request(http.MethodGet, "/appliance/api/v1/audit?"+q, nil, s), http.StatusBadRequest)
	}
}

func TestGetAuditPagesWithACursor(t *testing.T) {
	h := newHarness(t)
	s := h.signIn()
	h.signIn()
	h.signIn()

	var first, second AuditLog
	decode(t, h.request(http.MethodGet, "/appliance/api/v1/audit?limit=2", nil, s), &first)
	if len(first.Items) != 2 || first.Next == nil {
		t.Fatalf("first page = %+v, want two entries and a cursor", first)
	}
	h.signIn()
	decode(t, h.request(http.MethodGet, "/appliance/api/v1/audit?limit=2&before="+*first.Next, nil, s), &second)
	if len(second.Items) != 1 || second.Next != nil || !second.Items[0].Time.Before(first.Items[1].Time) {
		t.Errorf("second page = %+v, want the oldest entry and no cursor", second)
	}
}

// failingAudit is an audit log whose writes and reads fail.
type failingAudit struct{}

func (failingAudit) Write(audit.Entry) error { return errors.New("disk full") }
func (failingAudit) Page(string, int) ([]audit.Entry, string, error) {
	return nil, "", errors.New("disk gone")
}
func (failingAudit) Range(time.Time, time.Time, func(audit.Entry) error) error {
	return errors.New("disk gone")
}

func TestAuditFailureStillAnswers(t *testing.T) {
	h := newHarness(t)
	h.srv.deps.Audit = failingAudit{}
	s := h.signIn()
	if !strings.Contains(h.logs.String(), "audit") {
		t.Errorf("the failed audit write is not logged: %s", h.logs)
	}
	rec := h.request(http.MethodGet, "/appliance/api/v1/audit", nil, s)
	wantStatus(t, rec, http.StatusInternalServerError)
	if strings.Contains(rec.Body.String(), "disk gone") {
		t.Errorf("the error leaks to the client: %s", rec.Body)
	}
}

func TestAuditRecordsWhyAChangeFailed(t *testing.T) {
	h := newHarness(t)
	s := h.signIn()
	createAppliance(t, v1alpha1.SetupRestore)
	wantStatus(t, h.request(http.MethodPut, "/appliance/api/v1/wizard/platform", PlatformSettings{HostName: "ilm.example.com", Components: []string{}}, s), http.StatusConflict)
	conflict := lastEntry(h)
	deleteAppliance(t)
	createAppliance(t, v1alpha1.SetupPart2)
	wantStatus(t, h.request(http.MethodPut, "/appliance/api/v1/wizard/platform", PlatformSettings{HostName: "bad", Components: []string{}}, s), http.StatusBadRequest)
	invalid := lastEntry(h)
	wantStatus(t, h.request(http.MethodPut, "/appliance/api/v1/wizard/platform", PlatformSettings{HostName: "ilm.example.com", Components: []string{}}, &session{cookie: s.cookie, csrf: "x"}), http.StatusForbidden)
	denied := lastEntry(h)

	if conflict.Result != string(Failure) || conflict.Details["status"] != "409" || conflict.Details["code"] != codeRestorePending ||
		conflict.Details["message"] != messageRestorePending {
		t.Errorf("409 entry = %+v, want its status, code and message", conflict)
	}
	if _, ok := conflict.Details["requestId"]; ok {
		t.Errorf("409 entry has a request ID: %v", conflict.Details)
	}
	if invalid.Result != string(Failure) || invalid.Details["status"] != "400" || invalid.Details["field"] == "" {
		t.Errorf("400 entry = %+v, want its status and field", invalid)
	}
	if denied.Result != string(Denied) || denied.Details["status"] != "403" || denied.Details["code"] != "csrf" {
		t.Errorf("403 entry = %+v, want denied with its status and code", denied)
	}
	for _, e := range h.entries() {
		if e.Result == string(Success) && len(e.Details) != 0 {
			t.Errorf("success entry %s has details %v", e.Action, e.Details)
		}
	}
}

func TestAuditRecordsTheRequestIDOfAnInternalError(t *testing.T) {
	h := newHarness(t)
	s := h.signIn()
	createAdminSecret(t, adminCredential{cert: []byte("not a certificate"), key: []byte("not a key")})
	wantStatus(t, h.request(http.MethodPost, "/appliance/api/v1/platform/admin-credential", map[string]string{"password": credentialPassword}, s), http.StatusInternalServerError)

	e := lastEntry(h)
	id := e.Details["requestId"]
	if e.Result != string(Failure) || e.Details["status"] != "500" || e.Details["code"] != "internal" || len(id) != 16 {
		t.Fatalf("500 entry = %+v, want its status, code and a 16-character request ID", e)
	}
	if _, err := hex.DecodeString(id); err != nil {
		t.Errorf("request ID %q is not hex", id)
	}
	if !strings.Contains(h.logs.String(), `"msg":"API request failed"`) || !strings.Contains(h.logs.String(), `"requestId":"`+id+`"`) {
		t.Errorf("the error log line lacks request ID %s: %s", id, h.logs)
	}
}

func TestAuditLeavesOutTheRequestIDOfAnAnswerThatLogsNone(t *testing.T) {
	h := newHarness(t)
	handler := withRequest(h.srv.audited(AuditEntryActionBackupTargetSet, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		auth.WriteError(w, http.StatusServiceUnavailable, "unavailable", "Try again later.")
	})))
	handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPut, "/", nil))
	e := lastEntry(h)
	if e.Details["status"] != "503" {
		t.Fatalf("entry = %+v, want status 503", e)
	}
	if id, ok := e.Details["requestId"]; ok {
		t.Errorf("503 entry has request ID %q that no log line carries", id)
	}
}

func TestAuditKeepsTheHandlersDetails(t *testing.T) {
	h := newHarness(t)
	handler := withRequest(h.srv.audited(AuditEntryActionBackupTargetSet, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		recordDetails(r.Context(), map[string]string{"name": "a", "code": "from-handler"})
		auth.WriteError(w, http.StatusConflict, "busy", "Try again later.")
	})))
	handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPut, "/", strings.NewReader(`{"password":"secret value"}`)))

	e := lastEntry(h)
	want := map[string]string{"name": "a", "code": "from-handler", "status": "409", "message": "Try again later."}
	if !maps.Equal(e.Details, want) {
		t.Errorf("details = %v, want %v", e.Details, want)
	}
}

const auditExportPath = "/appliance/api/v1/audit/export"

// exportedAudit is an audit log that fails a read of a range for which the audit entry of the export is not yet
// written, as the newest entry.
type exportedAudit struct {
	*audit.Log
	t *testing.T
}

func (a exportedAudit) Range(from, to time.Time, fn func(audit.Entry) error) error {
	newest, err := a.Tail(1)
	if err != nil || len(newest) != 1 || newest[0].Action != string(AuditEntryActionAuditExport) {
		a.t.Errorf("the export started before its audit entry: %+v, %v", newest, err)
	}
	return a.Log.Range(from, to, fn)
}

// exportHarness has an Appliance and entries on three days of November 2026.
func exportHarness(t *testing.T) (*harness, *session) {
	t.Helper()
	h := newHarness(t)
	createAppliance(t, v1alpha1.SetupRestore)
	s := h.signIn()
	h.srv.deps.Audit = exportedAudit{Log: h.audit, t: t}
	for _, e := range []audit.Entry{
		{Time: time.Date(2026, 10, 31, 23, 59, 59, 0, time.UTC), User: "old", Action: "reboot", Result: "success"},
		{Time: time.Date(2026, 11, 1, 8, 0, 0, 0, time.UTC), User: "admin", Action: "node-settings", Result: "success",
			Paths: []string{"spec.dns", "spec.ntp"}, Details: map[string]string{"b": "2", "a": "1"}},
		{Time: time.Date(2026, 11, 3, 23, 0, 0, 0, time.UTC), User: "=admin", Action: "reboot", Result: "failure",
			Details: map[string]string{"message": "no, \"quote\""}},
		{Time: time.Date(2026, 11, 4, 0, 0, 0, 0, time.UTC), User: "new", Action: "reboot", Result: "success"},
	} {
		if err := h.audit.Write(e); err != nil {
			t.Fatal(err)
		}
	}
	return h, s
}

func TestGetAuditExportJSONL(t *testing.T) {
	h, s := exportHarness(t)
	rec := h.request(http.MethodGet, auditExportPath+"?from=2026-11-01T00:00:00Z&to=2026-11-04T00:00:00Z", nil, s)
	wantStatus(t, rec, http.StatusOK)
	if ct := rec.Header().Get("Content-Type"); ct != "application/x-ndjson" {
		t.Errorf("Content-Type = %q, want application/x-ndjson", ct)
	}
	if got, want := rec.Header().Get("Content-Disposition"), `attachment; filename=appliance-audit-appliance.example.com-2026-11-01-2026-11-03.jsonl`; got != want {
		t.Errorf("Content-Disposition = %q, want %q", got, want)
	}
	lines := strings.Split(strings.TrimSuffix(rec.Body.String(), "\n"), "\n")
	if len(lines) != 2 {
		t.Fatalf("export = %q, want the two entries of the range", rec.Body)
	}
	var first, second audit.Entry
	if err := json.Unmarshal([]byte(lines[0]), &first); err != nil || first.User != "admin" || len(first.Paths) != 2 {
		t.Errorf("first line = %q (%v), want the entry of 1 November", lines[0], err)
	}
	if err := json.Unmarshal([]byte(lines[1]), &second); err != nil || second.User != "=admin" {
		t.Errorf("second line = %q (%v), want the entry of 3 November", lines[1], err)
	}
	entry := h.entry(string(AuditEntryActionAuditExport))
	want := map[string]string{"from": "2026-11-01T00:00:00Z", "to": "2026-11-04T00:00:00Z", "format": "jsonl"}
	if entry.Result != string(Success) || !maps.Equal(entry.Details, want) {
		t.Errorf("audit entry = %+v, want success with %v", entry, want)
	}
}

func TestGetAuditExportCSV(t *testing.T) {
	h, s := exportHarness(t)
	rec := h.request(http.MethodGet, auditExportPath+"?from=2026-11-01T00:00:00Z&to=2026-11-04T00:00:00Z&format=csv", nil, s)
	wantStatus(t, rec, http.StatusOK)
	if ct := rec.Header().Get("Content-Type"); ct != "text/csv" {
		t.Errorf("Content-Type = %q, want text/csv", ct)
	}
	if got, want := rec.Header().Get("Content-Disposition"), `attachment; filename=appliance-audit-appliance.example.com-2026-11-01-2026-11-03.csv`; got != want {
		t.Errorf("Content-Disposition = %q, want %q", got, want)
	}
	want := "time,user,action,result,paths,details\n" +
		"2026-11-01T08:00:00Z,admin,node-settings,success,spec.dns;spec.ntp,a=1;b=2\n" +
		"2026-11-03T23:00:00Z,'=admin,reboot,failure,,\"message=no, \"\"quote\"\"\"\n"
	if got := rec.Body.String(); got != want {
		t.Errorf("export =\n%s\nwant\n%s", got, want)
	}
	if got := h.entry(string(AuditEntryActionAuditExport)).Details["format"]; got != "csv" {
		t.Errorf("audited format = %q, want csv", got)
	}
}

func TestGetAuditExportIncludesLastDay(t *testing.T) {
	h, s := exportHarness(t)
	// The console sends the start of the day after the chosen end date, 3 November.
	rec := h.request(http.MethodGet, auditExportPath+"?from=2026-11-03T00:00:00Z&to=2026-11-04T00:00:00Z", nil, s)
	wantStatus(t, rec, http.StatusOK)
	if body := rec.Body.String(); !strings.Contains(body, `"user":"=admin"`) || strings.Contains(body, `"user":"new"`) {
		t.Errorf("export = %q, want the entry at 23:00 and not the one at `to`", body)
	}
	if got, want := rec.Header().Get("Content-Disposition"), `attachment; filename=appliance-audit-appliance.example.com-2026-11-03-2026-11-03.jsonl`; got != want {
		t.Errorf("Content-Disposition = %q, want %q", got, want)
	}
}

func TestGetAuditExportBadRange(t *testing.T) {
	h, s := exportHarness(t)
	before := len(h.entries())
	for _, q := range []string{
		"from=2026-11-04T00:00:00Z&to=2026-11-04T00:00:00Z",
		"from=2026-11-05T00:00:00Z&to=2026-11-04T00:00:00Z",
		"from=2026-11-01T00:00:00Z&to=2026-11-04T00:00:00Z&format=xml",
		"from=2026-11-01T00:00:00Z",
		"to=2026-11-04T00:00:00Z",
		"from=yesterday&to=2026-11-04T00:00:00Z",
	} {
		wantStatus(t, h.request(http.MethodGet, auditExportPath+"?"+q, nil, s), http.StatusBadRequest)
	}
	if after := len(h.entries()); after != before {
		t.Errorf("refused exports wrote %d audit entries, want none", after-before)
	}
}

func TestGetAuditExportWithoutAppliance(t *testing.T) {
	h := newHarness(t)
	s := h.signIn()
	rec := h.request(http.MethodGet, auditExportPath+"?from=2026-11-01T00:00:00Z&to=2026-11-02T00:00:00Z", nil, s)
	wantStatus(t, rec, http.StatusOK)
	if got, want := rec.Header().Get("Content-Disposition"), `attachment; filename=appliance-audit-appliance-2026-11-01-2026-11-01.jsonl`; got != want {
		t.Errorf("Content-Disposition = %q, want %q", got, want)
	}
}

func TestGetAuditExportAuditFailure(t *testing.T) {
	h, s := exportHarness(t)
	h.srv.deps.Audit = failingAudit{}
	wantStatus(t, h.request(http.MethodGet, auditExportPath+"?from=2026-11-01T00:00:00Z&to=2026-11-02T00:00:00Z", nil, s), http.StatusInternalServerError)
}

func TestGetAuditExportNamesTheDaysOfTheRequestedZone(t *testing.T) {
	h, s := exportHarness(t)
	// 3 November in UTC+2, from midnight to the midnight after.
	rec := h.request(http.MethodGet, auditExportPath+"?from=2026-11-03T00:00:00%2B02:00&to=2026-11-04T00:00:00%2B02:00", nil, s)
	wantStatus(t, rec, http.StatusOK)
	if got, want := rec.Header().Get("Content-Disposition"), `attachment; filename=appliance-audit-appliance.example.com-2026-11-03-2026-11-03.jsonl`; got != want {
		t.Errorf("Content-Disposition = %q, want %q", got, want)
	}
	// The entry at 23:00 UTC on 3 November is 01:00 on the 4th there, so it is outside the range.
	if strings.Contains(rec.Body.String(), `"user":"=admin"`) {
		t.Errorf("export = %q, want only the entries of the local day", rec.Body)
	}
	if got := h.entry(string(AuditEntryActionAuditExport)).Details["from"]; got != "2026-11-02T22:00:00Z" {
		t.Errorf("audited from = %q, want it in UTC", got)
	}
}

// failingRange is an audit log that gives one entry and then fails.
type failingRange struct{ AuditStore }

func (failingRange) Range(_, _ time.Time, fn func(audit.Entry) error) error {
	if err := fn(audit.Entry{Time: time.Date(2026, 11, 1, 8, 0, 0, 0, time.UTC), User: "admin", Action: "reboot", Result: "success"}); err != nil {
		return err
	}
	return errors.New("disk gone")
}

func TestGetAuditExportAbortsOnAMidStreamFailure(t *testing.T) {
	for _, format := range []string{"jsonl", "csv"} {
		t.Run(format, func(t *testing.T) {
			h, s := exportHarness(t)
			h.srv.deps.Audit = failingRange{h.audit}
			h.handler = h.srv.Handler()
			var rec *httptest.ResponseRecorder
			var aborted any
			func() {
				defer func() { aborted = recover() }()
				rec = h.request(http.MethodGet, auditExportPath+"?from=2026-11-01T00:00:00Z&to=2026-11-04T00:00:00Z&format="+format, nil, s)
			}()
			if aborted != http.ErrAbortHandler {
				t.Errorf("handler ended with %v, want the connection aborted", aborted)
			}
			if got := strings.Count(h.logs.String(), "audit export failed"); got != 1 {
				t.Errorf("the failure is logged %d times, want once: %s", got, h.logs)
			}
			if rec != nil && strings.Contains(rec.Body.String(), `"code"`) {
				t.Errorf("an error was written into the file: %s", rec.Body)
			}
		})
	}
}

func TestGetAuditExportRecordsFractionalBounds(t *testing.T) {
	h, s := exportHarness(t)
	rec := h.request(http.MethodGet, auditExportPath+"?from=2026-11-01T00:00:00.25Z&to=2026-11-04T00:00:00.5Z", nil, s)
	wantStatus(t, rec, http.StatusOK)
	entry := h.entry(string(AuditEntryActionAuditExport))
	if entry.Details["from"] != "2026-11-01T00:00:00.25Z" || entry.Details["to"] != "2026-11-04T00:00:00.5Z" {
		t.Errorf("audit entry details = %v, want the bounds as asked", entry.Details)
	}
}
