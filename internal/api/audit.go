package api

import (
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"mime"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/OmniTrustILM/appliance-ng/api/v1alpha1"
	"github.com/OmniTrustILM/appliance-ng/internal/audit"
	"github.com/OmniTrustILM/appliance-ng/internal/auth"
)

const (
	defaultAuditLimit = 100
	maxAuditLimit     = 1000
)

// audited writes one audit entry for a request to next. The answer is held back until the entry is written, so a
// client that sees the answer finds the entry. A failed audit write is logged and the request still answered:
// refusing a sign-out or showing a saved change as failed because the disk is full would not help. A handler that
// must not proceed without its entry writes it itself with writeAudit.
func (s *Server) audited(action AuditEntryAction, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		req := requestFrom(r.Context())
		req.entry = &audit.Entry{Action: string(action), User: req.user}
		held := &heldResponse{header: http.Header{}}
		next.ServeHTTP(held, r)

		res := result(held.status())
		if req.result != "" {
			res = req.result
		}
		if res != Success {
			recordFailure(req, held)
		}
		switch {
		case req.unaudited:
			s.deps.Log.Debug("request refused without an audit entry", "action", action)
		case req.written == res:
		default:
			// Also when the handler's own entry is contradicted by a later failure.
			if err := s.writeEntry(req.entry, res); err != nil {
				s.deps.Log.Error("audit write failed", "action", action, "result", res, "error", err)
			}
		}
		maps.Copy(w.Header(), held.header)
		w.WriteHeader(held.status())
		_, _ = w.Write(held.body.Bytes())
	})
}

// recordFailure adds why a request failed to its audit entry: the answer's status and, from an Error answer, its
// code, message and field; a 5xx whose request ID was logged also gets it. The handler's own details win. The
// request body is never recorded.
func recordFailure(req *request, held *heldResponse) {
	status := held.status()
	details := map[string]string{"status": strconv.Itoa(status)}
	var answer Error
	if status >= http.StatusBadRequest && json.Unmarshal(held.body.Bytes(), &answer) == nil {
		if answer.Code != "" {
			details["code"] = answer.Code
		}
		if answer.Message != "" {
			details["message"] = answer.Message
		}
		if answer.Field != nil {
			details["field"] = *answer.Field
		}
	}
	if status >= http.StatusInternalServerError && req.id != "" {
		details["requestId"] = req.id
	}
	maps.Copy(details, req.entry.Details)
	req.entry.Details = details
}

// writeAudit writes the request's audit entry with res now, for a handler that must not go on without it.
func (s *Server) writeAudit(ctx context.Context, res AuditEntryResult) error {
	req := requestFrom(ctx)
	if req.entry == nil {
		return nil
	}
	if err := s.writeEntry(req.entry, res); err != nil {
		return err
	}
	req.written = res
	return nil
}

func (s *Server) writeEntry(e *audit.Entry, res AuditEntryResult) error {
	e.Time, e.Result = s.deps.Now().UTC(), string(res)
	return s.deps.Audit.Write(*e)
}

// result is the audit result of an answer with status.
func result(status int) AuditEntryResult {
	switch {
	case status < http.StatusBadRequest:
		return Success
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return Denied
	default:
		return Failure
	}
}

// heldResponse keeps an answer in memory. The answers of the audited operations are small.
type heldResponse struct {
	header http.Header
	code   int
	body   bytes.Buffer
}

func (h *heldResponse) Header() http.Header { return h.header }

func (h *heldResponse) WriteHeader(code int) {
	if h.code == 0 {
		h.code = code
	}
}

func (h *heldResponse) Write(p []byte) (int, error) {
	h.WriteHeader(http.StatusOK)
	return h.body.Write(p)
}

func (h *heldResponse) status() int {
	if h.code == 0 {
		return http.StatusOK
	}
	return h.code
}

// GetAudit returns a page of the audit entries, newest first.
func (s *Server) GetAudit(_ context.Context, req GetAuditRequestObject) (GetAuditResponseObject, error) {
	limit := defaultAuditLimit
	if req.Params.Limit != nil {
		limit = *req.Params.Limit
	}
	if limit < 1 || limit > maxAuditLimit {
		return GetAudit400JSONResponse{BadRequestJSONResponse: badRequestField("limit",
			fmt.Sprintf("The limit must be between 1 and %d.", maxAuditLimit))}, nil
	}
	before := ""
	if req.Params.Before != nil {
		before = *req.Params.Before
	}
	entries, next, err := s.deps.Audit.Page(before, limit)
	if errors.Is(err, audit.ErrInvalidCursor) {
		return GetAudit400JSONResponse{BadRequestJSONResponse: badRequestField("before", "The cursor is not valid.")}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read the audit log: %w", err)
	}
	items := make([]AuditEntry, len(entries))
	for i, e := range entries {
		paths := e.Paths
		if paths == nil {
			paths = []string{}
		}
		items[i] = AuditEntry{Time: e.Time, User: e.User, Action: AuditEntryAction(e.Action), Result: AuditEntryResult(e.Result), Paths: paths}
		if len(e.Details) > 0 {
			items[i].Details = &e.Details
		}
	}
	page := AuditLog{Items: items}
	if next != "" {
		page.Next = &next
	}
	return GetAudit200JSONResponse(page), nil
}

// auditExport is the file a range of the audit log is exported to.
type auditExport struct {
	name     string
	from, to time.Time
	format   GetAuditExportParamsFormat
	audit    AuditStore
	log      *slog.Logger
}

// GetAuditExport streams the audit entries of a time range as JSON lines or CSV. The export is audited before the
// first line is sent.
func (s *Server) GetAuditExport(ctx context.Context, req GetAuditExportRequestObject) (GetAuditExportResponseObject, error) {
	format := Jsonl
	if req.Params.Format != nil {
		format = *req.Params.Format
	}
	from, to := req.Params.From, req.Params.To
	switch {
	case format != Jsonl && format != Csv:
		return GetAuditExport400JSONResponse{badRequestField("format", "The format must be jsonl or csv.")}, nil
	case !from.Before(to):
		return GetAuditExport400JSONResponse{badRequestField("to", "The end must be after the start.")}, nil
	}
	name, err := ApplianceFileName(ctx, s.deps.Client)
	if err != nil {
		return nil, err
	}
	user, _ := auth.UserFromContext(ctx)
	entry := audit.Entry{
		Time: s.deps.Now().UTC(), User: user, Action: string(AuditEntryActionAuditExport), Result: string(Success),
		Details: map[string]string{"from": from.UTC().Format(time.RFC3339Nano), "to": to.UTC().Format(time.RFC3339Nano), "format": string(format)},
	}
	if err := s.deps.Audit.Write(entry); err != nil {
		return nil, fmt.Errorf("record the audit export: %w", err)
	}
	s.deps.Log.Info("audit exported", "from", from, "to", to, "format", format, "user", user)
	// The days are those of the zones the client named, which its dates were chosen in; the last day of the range is
	// the day of its last nanosecond.
	const day = "2006-01-02"
	file := fmt.Sprintf("appliance-audit-%s-%s-%s.%s", name, from.Format(day), to.Add(-time.Nanosecond).Format(day), format)
	return auditExport{name: file, from: from, to: to, format: format, audit: s.deps.Audit, log: s.deps.Log}, nil
}

// ApplianceFileName is the host name of the appliance's first node, and the name of the Appliance before it has one.
// Only letters, digits, dots and hyphens are kept, so that the name is safe in a file name.
func ApplianceFileName(ctx context.Context, c client.Reader) (string, error) {
	a := &v1alpha1.Appliance{}
	err := c.Get(ctx, client.ObjectKey{Name: v1alpha1.ApplianceName}, a)
	name := v1alpha1.ApplianceName
	switch {
	case apierrors.IsNotFound(err):
	case err != nil:
		return "", fmt.Errorf("read the Appliance: %w", err)
	case a.Spec.HostName() != "":
		name = a.Spec.HostName()
	}
	return strings.Map(func(r rune) rune {
		if r < unicode.MaxASCII && (unicode.IsLetter(r) || unicode.IsDigit(r) || r == '.' || r == '-') {
			return r
		}
		return '-'
	}, name), nil
}

func (d auditExport) VisitGetAuditExportResponse(w http.ResponseWriter) error {
	contentType := "application/x-ndjson"
	if d.format == Csv {
		contentType = "text/csv"
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": d.name}))
	w.WriteHeader(http.StatusOK)
	out := &deadlineWriter{w: w, rc: http.NewResponseController(w)}
	var err error
	if d.format == Csv {
		err = d.writeCSV(out)
	} else {
		err = d.audit.Range(d.from, d.to, func(e audit.Entry) error { return writeJSONLine(out, e) })
	}
	if err != nil {
		// The status is sent, so the failure cannot be told in an answer; aborting the connection is what shows the
		// client a broken file in place of one that looks complete.
		d.log.Error("audit export failed", "error", err)
		panic(http.ErrAbortHandler)
	}
	return nil
}

func writeJSONLine(w io.Writer, e audit.Entry) error {
	line, err := json.Marshal(e)
	if err != nil {
		return fmt.Errorf("encode an audit entry: %w", err)
	}
	_, err = w.Write(append(line, '\n'))
	return err
}

// writeCSV writes the entries as CSV with a header. Paths are joined with ";" and details are key=value pairs in
// key order joined with ";". A cell a spreadsheet would read as a formula starts with a quote.
func (d auditExport) writeCSV(w io.Writer) error {
	out := csv.NewWriter(w)
	if err := out.Write([]string{"time", "user", "action", "result", "paths", "details"}); err != nil {
		return err
	}
	err := d.audit.Range(d.from, d.to, func(e audit.Entry) error {
		details := make([]string, 0, len(e.Details))
		for _, k := range slices.Sorted(maps.Keys(e.Details)) {
			details = append(details, k+"="+e.Details[k])
		}
		return out.Write([]string{
			e.Time.UTC().Format(time.RFC3339Nano), plainCell(e.User), plainCell(e.Action), plainCell(e.Result),
			plainCell(strings.Join(e.Paths, ";")), plainCell(strings.Join(details, ";")),
		})
	})
	out.Flush()
	return errors.Join(err, out.Error())
}

// plainCell keeps a spreadsheet from running a cell as a formula.
func plainCell(s string) string {
	if s != "" && strings.ContainsRune("=+-@\t\r", rune(s[0])) {
		return "'" + s
	}
	return s
}
