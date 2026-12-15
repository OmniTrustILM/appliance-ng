package api

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"

	"github.com/OmniTrustILM/appliance-ng/api/v1alpha1"
	"github.com/OmniTrustILM/appliance-ng/internal/auth"
	"github.com/OmniTrustILM/appliance-ng/internal/certs"
	"github.com/OmniTrustILM/appliance-ng/internal/logship"
)

// logDestinationsPath is the path of the log destinations; their certificates take more than maxBody.
const logDestinationsPath = auth.APIBase + "/logging/destinations"

// logDestinationPath is the path of a log destination.
const logDestinationPath = logDestinationsPath + namePath

// pathLogDestinations is the JSON path of the log destinations.
const pathLogDestinations = "spec.logging.destinations"

// maxLogDestinations is how many destinations the appliance forwards its logs to at most.
const maxLogDestinations = 2

// maxPEMLength bounds a certificate or key pasted for a destination.
const maxPEMLength = 64 << 10

// putBackTimeout bounds putting back a destination's Secret, which holds the lock of the destinations.
const putBackTimeout = 10 * time.Second

// LogShipping reports how forwarding to the log destinations goes and sends test records.
type LogShipping interface {
	Status(name string) logship.Status
	SendTest(ctx context.Context, d v1alpha1.LogDestination, secretVersion string) error
}

// logDestinationName is the form of a destination's name, which ends up in the collector's component names.
var logDestinationName = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,30}[a-z0-9])?$`)

var (
	errTooManyDestinations = errors.New("too many log destinations")
	errNoDestination       = errors.New("no such log destination")
)

var (
	destinationNotFound = NotFoundJSONResponse{Code: codeNotFound, Message: "There is no log destination of that name."}
	tooManyDestinations = ConflictJSONResponse{
		Code: "too_many_destinations", Message: fmt.Sprintf("The appliance forwards its logs to at most %d destinations.", maxLogDestinations),
	}
	collectorNotReady = ConflictJSONResponse{
		Code: "collector_not_ready", Message: "The log collector on this node does not accept records yet; try again in a minute.",
	}
)

// logDestinations lists the destinations of spec with their status, without their secrets.
func (s *Server) logDestinations(ctx context.Context, spec *v1alpha1.ApplianceSpec) ([]LogDestination, error) {
	out := []LogDestination{}
	if spec.Logging == nil {
		return out, nil
	}
	for _, d := range spec.Logging.Destinations {
		stored, err := s.systemSecret(ctx, v1alpha1.DestinationSecretName(d.Name))
		if err != nil {
			return nil, err
		}
		out = append(out, LogDestination{
			Name: d.Name, Protocol: LogDestinationProtocol(d.Protocol), Endpoint: d.Endpoint,
			Content: LogDestinationContent(d.Content), Ca: LogDestinationCa(d.CA), Auth: LogDestinationAuth(authOf(d)),
			ClientCertificate: d.ClientCertificate,
			CredentialsSet:    len(secretValue(stored, v1alpha1.LogSecretToken)) > 0 || len(secretValue(stored, v1alpha1.LogSecretPassword)) > 0,
			Status:            s.destinationStatus(d.Name),
		})
	}
	return out, nil
}

// authOf is the authentication of d, none when unset.
func authOf(d v1alpha1.LogDestination) string {
	if d.Auth == "" {
		return v1alpha1.LogAuthNone
	}
	return d.Auth
}

// destinationStatus is the status of destination name as the collectors report it.
func (s *Server) destinationStatus(name string) LogDestinationStatus {
	if s.deps.LogShipping == nil {
		return LogDestinationStatus{State: Pending}
	}
	st := s.deps.LogShipping.Status(name)
	out := LogDestinationStatus{
		State: LogDestinationStatusState(st.State), Dropped: st.Dropped, QueuedBytes: st.QueuedBytes,
		Nodes: st.Nodes, NodesReporting: st.NodesReporting,
	}
	if !st.LastDelivered.IsZero() {
		t := st.LastDelivered.UTC()
		out.LastDelivered = &t
	}
	if st.Error != "" {
		out.Error = &st.Error
	}
	if !st.TestSent.IsZero() {
		t := st.TestSent.UTC()
		out.TestSent = &t
		out.TestDelivered = &st.TestDelivered
	}
	return out
}

// PutLogDestination adds a log destination or changes one, with its certificates and credentials.
func (s *Server) PutLogDestination(ctx context.Context, req PutLogDestinationRequestObject) (PutLogDestinationResponseObject, error) {
	spec, ferr := parseLogDestination(req.Name, req.Body)
	if ferr != nil {
		return PutLogDestination400JSONResponse{BadRequestJSONResponse: badRequestField(ferr.field, ferr.message)}, nil
	}
	recordDetails(ctx, map[string]string{"name": spec.Name, "protocol": spec.Protocol, "content": spec.Content})
	s.logMu.Lock()
	defer s.logMu.Unlock()
	a, err := s.liveAppliance(ctx)
	if apierrors.IsNotFound(err) {
		return PutLogDestination409JSONResponse{ConflictJSONResponse: notSetUp()}, nil
	}
	if err != nil {
		return nil, err
	}
	previous, exists := a.Spec.LogDestination(spec.Name)
	if !exists && destinationCount(&a.Spec) >= maxLogDestinations {
		return PutLogDestination409JSONResponse{ConflictJSONResponse: tooManyDestinations}, nil
	}
	stored, err := s.systemSecret(ctx, v1alpha1.DestinationSecretName(spec.Name))
	if err != nil {
		return nil, err
	}
	// A save that stopped between the Secret and the destination leaves a Secret for another server: its
	// credentials are kept only when both still name this one.
	sameServer := exists && previous.Server() == spec.Server() &&
		string(secretValue(stored, v1alpha1.LogSecretServer)) == spec.Server()
	data, ferr := destinationSecretData(&spec, req.Body, stored, sameServer)
	if ferr != nil {
		return PutLogDestination400JSONResponse{BadRequestJSONResponse: badRequestField(ferr.field, ferr.message)}, nil
	}
	written, err := s.saveLogDestination(ctx, spec, stored, data)
	if errors.Is(err, errTooManyDestinations) {
		return PutLogDestination409JSONResponse{ConflictJSONResponse: tooManyDestinations}, nil
	}
	if err != nil {
		return nil, err
	}
	if written || !exists || previous != spec {
		recordPaths(ctx, []string{pathLogDestinations})
	}
	s.deps.Log.Info("log destination saved", "destination", spec.Name, "protocol", spec.Protocol, "content", spec.Content)
	return PutLogDestination202Response{}, nil
}

// saveLogDestination writes spec's Secret with data, stored being the one there, and then spec; it puts the Secret
// back when spec cannot be saved, and reports whether the Secret changed.
func (s *Server) saveLogDestination(ctx context.Context, spec v1alpha1.LogDestination, stored *corev1.Secret, data map[string][]byte) (bool, error) {
	secretName := v1alpha1.DestinationSecretName(spec.Name)
	written, err := s.writeDestinationSecret(ctx, secretName, stored, data)
	if err != nil {
		return false, err
	}
	err = s.updateLogging(ctx, func(as *v1alpha1.ApplianceSpec) (bool, error) {
		current, ok := as.LogDestination(spec.Name)
		if !ok && destinationCount(as) >= maxLogDestinations {
			return false, errTooManyDestinations
		}
		as.SetLogDestination(spec)
		return !ok || current != spec, nil
	})
	if err != nil && written {
		s.putBackDestinationSecret(ctx, secretName, stored)
	}
	return written, err
}

// DeleteLogDestination removes a log destination and its Secret.
func (s *Server) DeleteLogDestination(ctx context.Context, req DeleteLogDestinationRequestObject) (DeleteLogDestinationResponseObject, error) {
	recordDetails(ctx, map[string]string{"name": req.Name})
	s.logMu.Lock()
	defer s.logMu.Unlock()
	err := s.updateLogging(ctx, func(as *v1alpha1.ApplianceSpec) (bool, error) {
		if !as.RemoveLogDestination(req.Name) {
			return false, errNoDestination
		}
		return true, nil
	})
	switch {
	case apierrors.IsNotFound(err):
		return DeleteLogDestination409JSONResponse{ConflictJSONResponse: notSetUp()}, nil
	case errors.Is(err, errNoDestination):
		// A delete that stopped after the destination went leaves its Secret: this one removes it.
		if err := s.deleteSystemSecret(ctx, v1alpha1.DestinationSecretName(req.Name)); err != nil {
			return nil, err
		}
		return DeleteLogDestination404JSONResponse{NotFoundJSONResponse: destinationNotFound}, nil
	case err != nil:
		return nil, err
	}
	if err := s.deleteSystemSecret(ctx, v1alpha1.DestinationSecretName(req.Name)); err != nil {
		return nil, err
	}
	recordPaths(ctx, []string{pathLogDestinations})
	s.deps.Log.Info("log destination removed", "destination", req.Name)
	return DeleteLogDestination202Response{}, nil
}

// TestLogDestination sends a test record through the collector on this node to a destination.
func (s *Server) TestLogDestination(ctx context.Context, req TestLogDestinationRequestObject) (TestLogDestinationResponseObject, error) {
	recordDetails(ctx, map[string]string{"name": req.Name})
	a, err := s.liveAppliance(ctx)
	if apierrors.IsNotFound(err) {
		return TestLogDestination409JSONResponse{ConflictJSONResponse: notSetUp()}, nil
	}
	if err != nil {
		return nil, err
	}
	dest, ok := a.Spec.LogDestination(req.Name)
	if !ok {
		return TestLogDestination404JSONResponse{NotFoundJSONResponse: destinationNotFound}, nil
	}
	if s.deps.LogShipping == nil {
		return TestLogDestination409JSONResponse{ConflictJSONResponse: collectorNotReady}, nil
	}
	stored, err := s.systemSecret(ctx, v1alpha1.DestinationSecretName(dest.Name))
	if err != nil {
		return nil, err
	}
	var secretVersion string
	if stored != nil {
		secretVersion = stored.ResourceVersion
	}
	if err := s.deps.LogShipping.SendTest(ctx, dest, secretVersion); err != nil {
		if errors.Is(err, logship.ErrCollectorNotReady) {
			return TestLogDestination409JSONResponse{ConflictJSONResponse: collectorNotReady}, nil
		}
		return nil, err
	}
	s.deps.Log.Info("log destination test record sent", "destination", req.Name)
	return TestLogDestination202Response{}, nil
}

// destinationCount is how many log destinations spec has.
func destinationCount(spec *v1alpha1.ApplianceSpec) int {
	if spec.Logging == nil {
		return 0
	}
	return len(spec.Logging.Destinations)
}

// parseLogDestination validates the settings of a destination update and returns the destination; whether it
// presents a client certificate is set with its secrets.
func parseLogDestination(name string, body *LogDestinationRequest) (v1alpha1.LogDestination, *fieldError) {
	if !logDestinationName.MatchString(name) {
		return v1alpha1.LogDestination{}, &fieldError{"name", "Enter a name of lowercase letters, digits and hyphens, at most 32 characters."}
	}
	switch {
	case body == nil || !body.Protocol.Valid():
		return v1alpha1.LogDestination{}, &fieldError{"protocol", "Choose syslog, OTLP/gRPC or OTLP/HTTP."}
	case !body.Content.Valid():
		return v1alpha1.LogDestination{}, &fieldError{"content", "Choose everything or audit only."}
	case !body.Ca.Valid():
		return v1alpha1.LogDestination{}, &fieldError{"ca", "Choose the appliance's trusted CAs or a CA of this destination."}
	case !body.Auth.Valid():
		return v1alpha1.LogDestination{}, &fieldError{"auth", "Choose no credentials, a bearer token or a user name and password."}
	}
	d := v1alpha1.LogDestination{
		Name: name, Protocol: string(body.Protocol), Endpoint: strings.TrimSpace(body.Endpoint),
		Content: string(body.Content), CA: string(body.Ca), Auth: string(body.Auth),
	}
	if ferr := checkLogEndpoint(d.Protocol, d.Endpoint); ferr != nil {
		return d, ferr
	}
	if d.Protocol == v1alpha1.LogProtocolSyslog && d.Auth != v1alpha1.LogAuthNone {
		return d, &fieldError{"auth", "A syslog destination takes no credentials; use a client certificate instead."}
	}
	return d, nil
}

// checkLogEndpoint refuses an endpoint the protocol's exporter cannot use: host:port for syslog and OTLP/gRPC, an
// https:// URL without credentials for OTLP/HTTP.
func checkLogEndpoint(protocol, endpoint string) *fieldError {
	if len(endpoint) > 512 {
		return &fieldError{"endpoint", "The endpoint is too long."}
	}
	if protocol == v1alpha1.LogProtocolOTLPHTTP {
		u, err := url.Parse(endpoint)
		// The exporter appends /v1/logs to the URL as written, and the endpoint is not secret: no query either.
		if err != nil || u.Scheme != "https" || u.Host == "" || !validHost(u.Hostname()) || u.User != nil || u.Fragment != "" ||
			u.RawQuery != "" || u.ForceQuery {
			return &fieldError{"endpoint", "Enter an https:// URL, such as https://otel.example.com:4318."}
		}
		if port := u.Port(); port != "" {
			if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
				return &fieldError{"endpoint", "The port must be from 1 to 65535."}
			}
		}
		if strings.HasSuffix(strings.TrimSuffix(u.Path, "/"), "/v1/logs") {
			return &fieldError{"endpoint", "Leave out /v1/logs: the appliance adds it."}
		}
		return nil
	}
	host, port, err := net.SplitHostPort(endpoint)
	n, perr := strconv.Atoi(port)
	if err != nil || !validHost(host) || perr != nil || n < 1 || n > 65535 {
		return &fieldError{"endpoint", "Enter host:port, such as siem.example.com:6514."}
	}
	return nil
}

// destinationSecretData returns the data of d's Secret from the request body and the Secret stored, which may be
// nil, and records in d whether it presents a client certificate. A private key, token or password left out is kept
// only while sameServer says the destination still points where it was given for; a CA certificate is kept always.
func destinationSecretData(d *v1alpha1.LogDestination, body *LogDestinationRequest, stored *corev1.Secret, sameServer bool) (map[string][]byte, *fieldError) {
	data := map[string][]byte{}
	if ferr := destinationCA(data, d, body, stored); ferr != nil {
		return nil, ferr
	}
	if ferr := destinationClientCertificate(data, body, stored, sameServer); ferr != nil {
		return nil, ferr
	}
	if ferr := destinationCredentials(data, d, body, stored, sameServer); ferr != nil {
		return nil, ferr
	}
	d.ClientCertificate = len(data[v1alpha1.LogSecretCert]) > 0
	if len(data) > 0 {
		data[v1alpha1.LogSecretServer] = []byte(d.Server())
	}
	return data, nil
}

// destinationCA puts the destination's own CA certificates in data when d uses them.
func destinationCA(data map[string][]byte, d *v1alpha1.LogDestination, body *LogDestinationRequest, stored *corev1.Secret) *fieldError {
	if d.CA != v1alpha1.LogCACustom {
		return nil
	}
	given := deref(body.CaCertificate)
	if given == "" {
		if v := secretValue(stored, v1alpha1.LogSecretCA); len(v) > 0 {
			data[v1alpha1.LogSecretCA] = v
			return nil
		}
		return &fieldError{"caCertificate", "Paste the CA certificate that issued the destination's server certificate."}
	}
	if len(given) > maxPEMLength {
		return &fieldError{"caCertificate", "The certificate is too long."}
	}
	bundle, _, err := certs.MergeBundle(nil, []byte(given))
	if err != nil {
		return &fieldError{"caCertificate", "Paste one or more CA certificates in PEM format."}
	}
	data[v1alpha1.LogSecretCA] = bundle
	return nil
}

// destinationClientCertificate puts the client certificate and its key in data: the ones given, or the stored ones while
// nothing is given. An empty certificate removes them.
func destinationClientCertificate(data map[string][]byte, body *LogDestinationRequest, stored *corev1.Secret, sameServer bool) *fieldError {
	chain, key := body.ClientCertificateChain, deref(body.ClientKey)
	switch {
	case chain == nil && key != "":
		return &fieldError{"clientCertificateChain", "Paste the client certificate of the key."}
	case chain == nil:
		storedKey := secretValue(stored, v1alpha1.LogSecretKey)
		if len(storedKey) == 0 {
			return nil
		}
		if !sameServer {
			return &fieldError{"clientKey", "Paste the client certificate's key again: the destination changed."}
		}
		data[v1alpha1.LogSecretCert], data[v1alpha1.LogSecretKey] = secretValue(stored, v1alpha1.LogSecretCert), storedKey
		return nil
	case *chain == "":
		return nil
	}
	if key == "" && sameServer {
		key = string(secretValue(stored, v1alpha1.LogSecretKey))
	}
	if key == "" {
		return &fieldError{"clientKey", "Paste the private key of the client certificate."}
	}
	if len(*chain) > maxPEMLength || len(key) > maxPEMLength {
		return &fieldError{"clientCertificateChain", "The certificate or key is too long."}
	}
	if _, err := tls.X509KeyPair([]byte(*chain), []byte(key)); err != nil {
		return &fieldError{"clientCertificateChain", "The client certificate and key cannot be read, or do not belong together."}
	}
	data[v1alpha1.LogSecretCert], data[v1alpha1.LogSecretKey] = []byte(*chain), []byte(key)
	return nil
}

// destinationCredentials puts the token, or the user name and password, of d's authentication in data.
func destinationCredentials(data map[string][]byte, d *v1alpha1.LogDestination, body *LogDestinationRequest, stored *corev1.Secret, sameServer bool) *fieldError {
	switch d.Auth {
	case v1alpha1.LogAuthBearer:
		return bearerCredentials(data, body, stored, sameServer)
	case v1alpha1.LogAuthBasic:
		return basicCredentials(data, body, stored, sameServer)
	}
	return nil
}

// bearerCredentials puts the token in data.
func bearerCredentials(data map[string][]byte, body *LogDestinationRequest, stored *corev1.Secret, sameServer bool) *fieldError {
	token := deref(body.Token)
	if token == "" && sameServer {
		token = string(secretValue(stored, v1alpha1.LogSecretToken))
	}
	if token == "" || !printable(token) {
		return &fieldError{"token", "Enter the token."}
	}
	data[v1alpha1.LogSecretToken] = []byte(token)
	return nil
}

// basicCredentials puts the user name and password in data; a stored password is kept only with its user name.
func basicCredentials(data map[string][]byte, body *LogDestinationRequest, stored *corev1.Secret, sameServer bool) *fieldError {
	username := deref(body.Username)
	storedUser := string(secretValue(stored, v1alpha1.LogSecretUsername))
	if username == "" {
		username = storedUser
	}
	if username == "" || !printable(username) || strings.Contains(username, ":") {
		return &fieldError{"username", "Enter the user name, without a colon."}
	}
	password := deref(body.Password)
	if password == "" && sameServer && username == storedUser {
		password = string(secretValue(stored, v1alpha1.LogSecretPassword))
	}
	if password == "" || !printable(password) {
		return &fieldError{"password", "Enter the password."}
	}
	data[v1alpha1.LogSecretUsername], data[v1alpha1.LogSecretPassword] = []byte(username), []byte(password)
	return nil
}

// secretValue is the value of key in secret, nil when secret is nil.
func secretValue(secret *corev1.Secret, key string) []byte {
	if secret == nil {
		return nil
	}
	return secret.Data[key]
}

// writeDestinationSecret makes the Secret name hold data, deleting it when data is empty, and reports whether it
// changed.
func (s *Server) writeDestinationSecret(ctx context.Context, name string, stored *corev1.Secret, data map[string][]byte) (bool, error) {
	if len(data) == 0 {
		if stored == nil {
			return false, nil
		}
		return true, s.deleteSystemSecret(ctx, name)
	}
	if stored != nil && maps.EqualFunc(stored.Data, data, func(a, b []byte) bool { return string(a) == string(b) }) {
		return false, nil
	}
	// putSystemSecret changes the Secret it is given; stored stays as read, for putBackDestinationSecret.
	return true, s.putSystemSecret(ctx, stored.DeepCopy(), name, corev1.SecretTypeOpaque, data)
}

// putBackDestinationSecret returns the Secret name to stored, the state before a save that failed.
func (s *Server) putBackDestinationSecret(ctx context.Context, name string, stored *corev1.Secret) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), putBackTimeout)
	defer cancel()
	var err error
	if stored == nil {
		err = s.deleteSystemSecret(ctx, name)
	} else {
		err = s.writeSystemSecret(ctx, name, corev1.SecretTypeOpaque, stored.Data)
	}
	if err != nil {
		s.deps.Log.Error("could not put back the secrets of a log destination that was not saved", "secret", name, "failure", apierrors.ReasonForError(err))
	}
}
