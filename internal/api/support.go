package api

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"os"
	"strconv"
	"time"

	"github.com/OmniTrustILM/appliance-ng/internal/audit"
	"github.com/OmniTrustILM/appliance-ng/internal/auth"
	"github.com/OmniTrustILM/appliance-ng/internal/support"
)

// SupportBundles collects the support bundle and serves the finished one.
type SupportBundles interface {
	Start(ctx context.Context, o support.Options) error
	Status() support.Status
	Open() (f *os.File, size int64, name string, err error)
	Delete() error
}

// supportBundlePath is the path of the support bundle.
const supportBundlePath = auth.APIBase + "/support/bundle"

var (
	supportUnavailable = SupportUnavailableJSONResponse{Code: "support_unavailable", Message: "Support bundles are not available in this manager."}
	supportBusy        = ConflictJSONResponse{Code: "support_bundle_running", Message: "A support bundle is being collected; try again once it is ready."}
	supportNotFound    = NotFoundJSONResponse{Code: codeNotFound, Message: "There is no support bundle."}
)

// GetSupportBundle returns the state of the support bundle.
func (s *Server) GetSupportBundle(_ context.Context, _ GetSupportBundleRequestObject) (GetSupportBundleResponseObject, error) {
	if s.deps.Support == nil {
		return GetSupportBundle503JSONResponse{supportUnavailable}, nil
	}
	st := s.deps.Support.Status()
	out := SupportBundleStatus{State: SupportBundleStatusState(st.State), Progress: st.Progress, EncryptAvailable: st.EncryptAvailable}
	if st.State == support.StateNone {
		return GetSupportBundle200JSONResponse(out), nil
	}
	out.Created = &st.Created
	out.Encrypted = &st.Options.Encrypt
	// A bundle adopted after a restart has no window, and whether it holds the ILM logs is not known either.
	if st.Options.Window != "" {
		window := SupportBundleStatusWindow(st.Options.Window)
		out.Window, out.IncludeIlmLogs = &window, &st.Options.IncludeILMLogs
	}
	switch st.State {
	case support.StateRunning:
		step := SupportBundleStatusStep(st.Step)
		out.Step = &step
	case support.StateReady:
		out.FileName, out.SizeBytes = optional(st.FileName), &st.SizeBytes
	case support.StateFailed:
		out.Error = optional(st.Error)
	}
	return GetSupportBundle200JSONResponse(out), nil
}

// PostSupportBundle starts collecting a support bundle.
func (s *Server) PostSupportBundle(ctx context.Context, req PostSupportBundleRequestObject) (PostSupportBundleResponseObject, error) {
	if s.deps.Support == nil {
		requestFrom(ctx).unaudited = true
		return PostSupportBundle503JSONResponse{supportUnavailable}, nil
	}
	var o support.Options
	if b := req.Body; b != nil {
		if b.Window != nil {
			o.Window = string(*b.Window)
		}
		o.IncludeILMLogs = b.IncludeIlmLogs != nil && *b.IncludeIlmLogs
		o.Encrypt = b.Encrypt != nil && *b.Encrypt
	}
	window := o.Window
	if window == "" {
		window = "24h"
	}
	if _, err := support.ParseWindow(window, time.Now()); err != nil {
		window = "invalid"
	}
	recordDetails(ctx, map[string]string{
		"window": window, "includeIlmLogs": strconv.FormatBool(o.IncludeILMLogs), "encrypt": strconv.FormatBool(o.Encrypt),
	})
	err := s.deps.Support.Start(ctx, o)
	switch {
	case errors.Is(err, support.ErrBadWindow):
		return PostSupportBundle400JSONResponse{badRequestField("window", "The window must be 1h, 6h, 24h or all.")}, nil
	case errors.Is(err, support.ErrNoRecipient):
		return PostSupportBundle400JSONResponse{badRequestField("encrypt", "Encryption for support is not available in this manager.")}, nil
	case errors.Is(err, support.ErrBusy):
		return PostSupportBundle409JSONResponse{ConflictJSONResponse: supportBusy}, nil
	case err != nil:
		return nil, fmt.Errorf("start the support bundle: %w", err)
	}
	return PostSupportBundle202Response{}, nil
}

// DeleteSupportBundle deletes the finished support bundle.
func (s *Server) DeleteSupportBundle(ctx context.Context, _ DeleteSupportBundleRequestObject) (DeleteSupportBundleResponseObject, error) {
	if s.deps.Support == nil {
		requestFrom(ctx).unaudited = true
		return DeleteSupportBundle503JSONResponse{supportUnavailable}, nil
	}
	err := s.deps.Support.Delete()
	switch {
	case errors.Is(err, support.ErrNoBundle):
		return DeleteSupportBundle404JSONResponse{NotFoundJSONResponse: supportNotFound}, nil
	case errors.Is(err, support.ErrBusy):
		return DeleteSupportBundle409JSONResponse{ConflictJSONResponse: supportBusy}, nil
	case err != nil:
		return nil, fmt.Errorf("delete the support bundle: %w", err)
	}
	return DeleteSupportBundle204Response{}, nil
}

// GetSupportBundleFile streams the finished support bundle. Nothing is handed out without its audit entry.
func (s *Server) GetSupportBundleFile(ctx context.Context, _ GetSupportBundleFileRequestObject) (GetSupportBundleFileResponseObject, error) {
	if s.deps.Support == nil {
		return GetSupportBundleFile503JSONResponse{supportUnavailable}, nil
	}
	f, size, name, err := s.deps.Support.Open()
	if errors.Is(err, support.ErrNoBundle) {
		return GetSupportBundleFile404JSONResponse{NotFoundJSONResponse: supportNotFound}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("open the support bundle: %w", err)
	}
	user, _ := auth.UserFromContext(ctx)
	entry := audit.Entry{
		Time: s.deps.Now().UTC(), User: user, Action: string(AuditEntryActionSupportBundleDownload), Result: string(Success),
		Details: map[string]string{"fileName": name},
	}
	if err := s.deps.Audit.Write(entry); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("record the support bundle download: %w", err)
	}
	s.deps.Log.Info("support bundle downloaded", "fileName", name, "user", user, "sizeBytes", size)
	return supportDownload{file: f, size: size, name: name, log: s.deps.Log}, nil
}

// supportDownload streams the support bundle.
type supportDownload struct {
	file *os.File
	size int64
	name string
	log  *slog.Logger
}

func (d supportDownload) VisitGetSupportBundleFileResponse(w http.ResponseWriter) error {
	defer func() { _ = d.file.Close() }()
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", strconv.FormatInt(d.size, 10))
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": d.name}))
	w.WriteHeader(http.StatusOK)
	if _, err := io.Copy(&deadlineWriter{w: w, rc: http.NewResponseController(w)}, d.file); err != nil {
		// The status is sent, so the failure cannot be told in an answer; aborting the connection is what shows the
		// client a broken file in place of one that looks complete.
		d.log.Error("support bundle download failed", "fileName", d.name, "error", err)
		panic(http.ErrAbortHandler)
	}
	return nil
}
