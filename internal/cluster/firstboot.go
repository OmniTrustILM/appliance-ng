package cluster

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"strings"
	"time"

	"github.com/OmniTrustILM/appliance-ng/internal/api/setupapi"
	"github.com/OmniTrustILM/appliance-ng/internal/auth"
	"github.com/OmniTrustILM/appliance-ng/internal/certs"
	"github.com/OmniTrustILM/appliance-ng/internal/setup"
)

const (
	// firstBootTimeout bounds each request to a first-boot service.
	firstBootTimeout = 30 * time.Second
	// handshakeTimeout bounds each TLS handshake with a first-boot service.
	handshakeTimeout = 10 * time.Second
)

// FirstBoot reaches the first-boot service of a fresh appliance.
type FirstBoot interface {
	// Fingerprint returns the fingerprint of the certificate the first-boot service at address, an IP address with an
	// optional port, presents, once it answers that it waits in wizard part 1. It sends no setup code.
	Fingerprint(ctx context.Context, address string) (string, error)
	// Open signs in at the first-boot service at address with code over connections that must present a certificate
	// of the fingerprint pin, which the administrator confirmed; it refuses an empty pin before sending the code.
	Open(ctx context.Context, address, code, pin string) (SetupSession, error)
}

// SetupSession is a sign-in at a first-boot service.
type SetupSession interface {
	// Info returns what the node reports of itself.
	Info(ctx context.Context) (setupapi.JoinInfo, error)
	// Join sends the node its machine configuration with the setup code.
	Join(ctx context.Context, code string, config []byte) error
}

// NewFirstBoot returns the client of the first-boot services over TLS, pinned to their certificates' fingerprints.
func NewFirstBoot() FirstBoot { return httpFirstBoot{} }

type httpFirstBoot struct{}

var errSessionEnded = errors.New("the setup session ended")

// sameFingerprint reports whether two fingerprints are the same, whatever their case.
func sameFingerprint(a, b string) bool {
	return a != "" && strings.EqualFold(a, b)
}

// peerCertificate returns the certificate the first-boot service at address presents, without trusting it: the
// handshake fails its verification, which reports the certificate.
func peerCertificate(ctx context.Context, address string) (*x509.Certificate, error) {
	ctx, cancel := context.WithTimeout(ctx, handshakeTimeout)
	defer cancel()
	dialer := &tls.Dialer{Config: &tls.Config{MinVersion: tls.VersionTLS12}}
	conn, err := dialer.DialContext(ctx, "tcp", withSetupPort(address))
	var unverified *tls.CertificateVerificationError
	switch {
	case errors.As(err, &unverified) && len(unverified.UnverifiedCertificates) > 0:
		return unverified.UnverifiedCertificates[0], nil
	case err != nil:
		return nil, &Error{Reason: ReasonNodeUnreachable, err: err}
	}
	defer func() { _ = conn.Close() }()
	return conn.(*tls.Conn).ConnectionState().PeerCertificates[0], nil
}

// newSetupSession returns a session with the first-boot service at address that trusts its certificate leaf alone,
// whose fingerprint the caller checked.
func newSetupSession(address string, leaf *x509.Certificate) (*setupSession, error) {
	tlsConfig, err := certs.PinnedTLSConfig(leaf.Raw)
	if err != nil {
		// The first-boot service's certificate names its addresses.
		return nil, &Error{Reason: ReasonNodeNotFresh, err: err}
	}
	jar, err := cookiejar.New(nil)
	if err != nil {
		return nil, err
	}
	transport := &http.Transport{TLSClientConfig: tlsConfig, TLSHandshakeTimeout: handshakeTimeout}
	return &setupSession{
		base:   "https://" + withSetupPort(address) + auth.APIBase + "/setup",
		client: &http.Client{Transport: transport, Jar: jar, Timeout: firstBootTimeout},
	}, nil
}

func (httpFirstBoot) Fingerprint(ctx context.Context, address string) (string, error) {
	leaf, err := peerCertificate(ctx, address)
	if err != nil {
		return "", err
	}
	s, err := newSetupSession(address, leaf)
	if err != nil {
		return "", err
	}
	var state setupapi.SetupState
	status, _, err := s.do(ctx, http.MethodGet, "/state", nil, &state)
	switch {
	case err != nil:
		return "", err
	case status != http.StatusOK || state.Step == setupapi.Applying:
		// A node that answers otherwise is not waiting in wizard part 1, such as a cluster's console.
		return "", &Error{Reason: ReasonNodeNotFresh, err: fmt.Errorf("the setup state answered %d %s", status, state.Step)}
	}
	return setup.Fingerprint(leaf.Raw), nil
}

func (httpFirstBoot) Open(ctx context.Context, address, code, pin string) (SetupSession, error) {
	if pin == "" {
		return nil, &Error{Reason: ReasonFingerprintUnconfirmed}
	}
	leaf, err := peerCertificate(ctx, address)
	if err != nil {
		return nil, err
	}
	if !sameFingerprint(setup.Fingerprint(leaf.Raw), pin) {
		return nil, &Error{Reason: ReasonFingerprintChanged}
	}
	s, err := newSetupSession(address, leaf)
	if err != nil {
		return nil, err
	}
	var token setupapi.CsrfToken
	status, body, err := s.do(ctx, http.MethodPost, "/code", setupapi.SetupCode{Code: code}, &token)
	switch {
	case err != nil:
		return nil, err
	case status == http.StatusOK:
		s.csrf = token.CsrfToken
		return s, nil
	case status == http.StatusUnauthorized && errorCode(body) == "invalid_code":
		return nil, &Error{Reason: ReasonInvalidCode}
	case status == http.StatusConflict:
		return nil, s.conflict(ctx)
	}
	// A node that answers otherwise is not waiting in wizard part 1, such as a cluster's console.
	return nil, &Error{Reason: ReasonNodeNotFresh, err: fmt.Errorf("the setup code answered %d", status)}
}

// withSetupPort adds the first-boot service's port to an address without one.
func withSetupPort(address string) string {
	if _, _, err := net.SplitHostPort(address); err == nil {
		return address
	}
	return net.JoinHostPort(address, setup.Port)
}

// setupSession is a sign-in at a first-boot service: its session cookie and CSRF token, over connections that
// trust the certificate its fingerprint was checked of alone.
type setupSession struct {
	base   string
	client *http.Client
	csrf   string
}

// conflict tells a node whose setup is open in another session from one that took a configuration already.
func (s *setupSession) conflict(ctx context.Context) error {
	var state setupapi.SetupState
	status, _, err := s.do(ctx, http.MethodGet, "/state", nil, &state)
	if err == nil && status == http.StatusOK && state.Step == setupapi.Applying {
		return &Error{Reason: ReasonNodeNotFresh}
	}
	return &Error{Reason: ReasonNodeBusy}
}

func (s *setupSession) Info(ctx context.Context) (setupapi.JoinInfo, error) {
	var info setupapi.JoinInfo
	status, _, err := s.do(ctx, http.MethodGet, "/join/info", nil, &info)
	switch {
	case err != nil:
		return info, err
	case status == http.StatusNotFound:
		return info, &Error{Reason: ReasonNodeTooOld}
	case status == http.StatusUnauthorized:
		return info, &Error{Reason: ReasonNodeBusy, err: errSessionEnded}
	case status != http.StatusOK:
		return info, &Error{Reason: ReasonNodeUnreachable, err: fmt.Errorf("the node answered %d", status)}
	}
	return info, nil
}

// joinRequest is the request that sends config with code.
func joinRequest(code string, config []byte) setupapi.SetupJoin {
	cfg := string(config)
	return setupapi.SetupJoin{Code: &code, Config: &cfg}
}

// checkJoinSize refuses config when its join request with code is larger than a first-boot service takes.
func checkJoinSize(code string, config []byte) error {
	body, err := json.Marshal(joinRequest(code, config))
	if err != nil {
		return err
	}
	if len(body) > setup.MaxJoinBody {
		return &Error{Reason: ReasonConfigTooLarge, err: fmt.Errorf("the join request has %d bytes, the node takes %d", len(body), setup.MaxJoinBody)}
	}
	return nil
}

func (s *setupSession) Join(ctx context.Context, code string, config []byte) error {
	status, body, err := s.do(ctx, http.MethodPost, "/join", joinRequest(code, config), nil)
	switch {
	case err != nil:
		return err
	case status == http.StatusAccepted:
		return nil
	case status == http.StatusNotFound:
		return &Error{Reason: ReasonNodeTooOld}
	case status == http.StatusUnauthorized && errorCode(body) == "invalid_code":
		return &Error{Reason: ReasonInvalidCode}
	case status == http.StatusConflict:
		return &Error{Reason: ReasonNodeNotFresh}
	case status/100 == 4:
		return &Error{Reason: ReasonFailed, err: fmt.Errorf("the node refused the configuration with %d %s", status, errorCode(body))}
	}
	// Any other answer leaves open whether the node took the configuration.
	return &Error{Reason: ReasonNodeUnreachable, err: fmt.Errorf("the node answered the configuration with %d", status)}
}

// do sends a request with body as JSON and decodes a successful answer into out. It returns the status and the
// body of any other answer; a failure to connect, another certificate included, is an *Error.
func (s *setupSession) do(ctx context.Context, method, path string, body, out any) (int, []byte, error) {
	var reader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return 0, nil, err
		}
		reader = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, s.base+path, reader)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if s.csrf != "" {
		req.Header.Set(auth.CSRFHeader, s.csrf)
	}
	resp, err := s.client.Do(req)
	var unverified *tls.CertificateVerificationError
	switch {
	case errors.As(err, &unverified):
		return 0, nil, &Error{Reason: ReasonFingerprintChanged}
	case err != nil:
		return 0, nil, &Error{Reason: ReasonNodeUnreachable, err: err}
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return 0, nil, &Error{Reason: ReasonNodeUnreachable, err: err}
	}
	if resp.StatusCode/100 == 2 && out != nil {
		if err := json.Unmarshal(data, out); err != nil {
			return 0, nil, &Error{Reason: ReasonNodeNotFresh, err: errors.New("the node's answer does not decode")}
		}
	}
	return resp.StatusCode, data, nil
}

// errorCode returns the code of an API error body, "" for another body.
func errorCode(body []byte) string {
	var e struct {
		Code string `json:"code"`
	}
	_ = json.Unmarshal(body, &e)
	return e.Code
}
