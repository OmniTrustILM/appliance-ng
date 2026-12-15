package api

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/OmniTrustILM/appliance-ng/api/v1alpha1"
	"github.com/OmniTrustILM/appliance-ng/internal/logship"
)

func destinationPath(name string) string { return pathLogging + "/destinations/" + name }

// fakeShipping is a LogShipping with a fixed status that records the tests sent and their Secret versions.
type fakeShipping struct {
	status   logship.Status
	tested   []v1alpha1.LogDestination
	versions []string
	err      error
}

func (f *fakeShipping) Status(string) logship.Status { return f.status }

func (f *fakeShipping) SendTest(_ context.Context, d v1alpha1.LogDestination, secretVersion string) error {
	f.tested = append(f.tested, d)
	f.versions = append(f.versions, secretVersion)
	return f.err
}

func syslogDestination() LogDestinationRequest {
	return LogDestinationRequest{
		Protocol: LogDestinationRequestProtocolSyslog, Endpoint: "siem.example.com:6514",
		Content: LogDestinationRequestContentEverything, Ca: LogDestinationRequestCaAppliance, Auth: LogDestinationRequestAuthNone,
	}
}

func otlpDestination(auth LogDestinationRequestAuth) LogDestinationRequest {
	return LogDestinationRequest{
		Protocol: LogDestinationRequestProtocolOtlpHttp, Endpoint: "https://otel.example.com:4318",
		Content: LogDestinationRequestContentAudit, Ca: LogDestinationRequestCaAppliance, Auth: auth,
	}
}

func getDestinations(t *testing.T, h *harness, s *session) []LogDestination {
	t.Helper()
	rec := h.request(http.MethodGet, pathLogging, nil, s)
	wantStatus(t, rec, http.StatusOK)
	var got LoggingSettings
	decode(t, rec, &got)
	return got.Destinations
}

func TestLogDestinationLifecycle(t *testing.T) {
	h := newHarness(t)
	s := h.signIn()
	installedAppliance(t)
	shipping := &fakeShipping{status: logship.Status{
		State: logship.StateDelivering, LastDelivered: h.now, Dropped: 3, Nodes: 2, NodesReporting: 2,
		Error: "connection refused", TestSent: h.now, TestDelivered: true,
	}}
	h.srv.deps.LogShipping = shipping

	if got := getDestinations(t, h, s); len(got) != 0 {
		t.Fatalf("destinations %+v, want none", got)
	}
	wantStatus(t, h.request(http.MethodPut, destinationPath("siem"), syslogDestination(), s), http.StatusAccepted)
	body := otlpDestination(LogDestinationRequestAuthBearer)
	body.Token = ptr("s3cret-token")
	wantStatus(t, h.request(http.MethodPut, destinationPath("otel"), body, s), http.StatusAccepted)

	spec := getAppliance(t).Spec
	if !spec.ShipsLogs() || len(spec.Logging.Destinations) != 2 {
		t.Fatalf("spec.logging = %+v, want two destinations", spec.Logging)
	}
	stored := systemSecret(t, v1alpha1.DestinationSecretName("otel")).Data
	if string(stored[v1alpha1.LogSecretToken]) != "s3cret-token" {
		t.Error("the token is not stored")
	}
	if got := string(stored[v1alpha1.LogSecretServer]); got != "otlp-http https://otel.example.com:4318" {
		t.Errorf("the Secret is for server %q, want the destination's", got)
	}
	if !secretGone(t, v1alpha1.DestinationSecretName("siem")) {
		t.Error("a destination without secrets has a Secret")
	}
	e := h.entry(string(AuditEntryActionLoggingDestinationSet))
	if e.Details["name"] != "otel" || e.Details["protocol"] != "otlp-http" || e.Details["content"] != "audit" || len(e.Paths) != 1 {
		t.Errorf("audit entry %+v", e)
	}

	rec := h.request(http.MethodGet, pathLogging, nil, s)
	if strings.Contains(rec.Body.String(), "s3cret-token") || strings.Contains(h.logs.String(), "s3cret-token") {
		t.Fatal("the token leaks into the answer or the log")
	}
	got := getDestinations(t, h, s)
	if len(got) != 2 || got[1].Name != "otel" || !got[1].CredentialsSet || got[0].CredentialsSet || got[1].Auth != LogDestinationAuthBearer {
		t.Fatalf("destinations %+v", got)
	}
	st := got[0].Status
	if st.State != Delivering || st.Dropped != 3 || st.LastDelivered == nil || st.Error == nil || st.TestDelivered == nil || !*st.TestDelivered {
		t.Errorf("status %+v", st)
	}

	// A third destination is refused; changing one keeps its token while its endpoint stays.
	rec = h.request(http.MethodPut, destinationPath("third"), syslogDestination(), s)
	wantStatus(t, rec, http.StatusConflict)
	wantBodyHas(t, rec.Body.String(), "too_many_destinations")
	body.Token = nil
	body.Content = LogDestinationRequestContentEverything
	wantStatus(t, h.request(http.MethodPut, destinationPath("otel"), body, s), http.StatusAccepted)
	if d, _ := getAppliance(t).Spec.LogDestination("otel"); d.Content != v1alpha1.LogContentEverything {
		t.Errorf("destination %+v, want content changed", d)
	}
	body.Endpoint = "https://elsewhere.example.com"
	rec = h.request(http.MethodPut, destinationPath("otel"), body, s)
	wantStatus(t, rec, http.StatusBadRequest)
	wantField(t, rec.Body.Bytes(), "token", "token")

	wantStatus(t, h.request(http.MethodPost, destinationPath("otel")+"/test", nil, s), http.StatusAccepted)
	if len(shipping.tested) != 1 || shipping.tested[0].Name != "otel" || shipping.tested[0].Endpoint != "https://otel.example.com:4318" ||
		shipping.tested[0].Content != v1alpha1.LogContentEverything {
		t.Errorf("tests sent %v", shipping.tested)
	}
	if v := systemSecret(t, v1alpha1.DestinationSecretName("otel")).ResourceVersion; v == "" || shipping.versions[0] != v {
		t.Errorf("test sent with Secret version %q, want the stored Secret's %q", shipping.versions[0], v)
	}
	wantStatus(t, h.request(http.MethodPost, destinationPath("siem")+"/test", nil, s), http.StatusAccepted)
	if len(shipping.versions) != 2 || shipping.versions[1] != "" {
		t.Errorf("test of a destination without a Secret sent with versions %q, want an empty one", shipping.versions)
	}
	shipping.err = logship.ErrCollectorNotReady
	rec = h.request(http.MethodPost, destinationPath("otel")+"/test", nil, s)
	wantStatus(t, rec, http.StatusConflict)
	wantBodyHas(t, rec.Body.String(), "collector_not_ready")
	shipping.err = errors.New("boom")
	wantStatus(t, h.request(http.MethodPost, destinationPath("otel")+"/test", nil, s), http.StatusInternalServerError)
	wantStatus(t, h.request(http.MethodPost, destinationPath("nope")+"/test", nil, s), http.StatusNotFound)

	wantStatus(t, h.request(http.MethodDelete, destinationPath("otel"), nil, s), http.StatusAccepted)
	if !secretGone(t, v1alpha1.DestinationSecretName("otel")) {
		t.Error("the Secret outlives its destination")
	}
	wantStatus(t, h.request(http.MethodDelete, destinationPath("otel"), nil, s), http.StatusNotFound)
	wantStatus(t, h.request(http.MethodDelete, destinationPath("siem"), nil, s), http.StatusAccepted)
	if getAppliance(t).Spec.Logging != nil {
		t.Error("spec.logging kept after the last destination")
	}
	if e := h.entry(string(AuditEntryActionLoggingDestinationDelete)); e.Details["name"] != "siem" || len(e.Paths) != 1 {
		t.Errorf("audit entry %+v", e)
	}
}

func TestLogDestinationWithoutShipping(t *testing.T) {
	h := newHarness(t)
	s := h.signIn()
	installedAppliance(t)
	wantStatus(t, h.request(http.MethodPut, destinationPath("siem"), syslogDestination(), s), http.StatusAccepted)
	if got := getDestinations(t, h, s); len(got) != 1 || got[0].Status.State != Pending {
		t.Fatalf("destinations %+v, want pending", got)
	}
	wantStatus(t, h.request(http.MethodPost, destinationPath("siem")+"/test", nil, s), http.StatusConflict)
}

func TestDeleteUnknownLogDestinationRemovesItsSecret(t *testing.T) {
	h := newHarness(t)
	s := h.signIn()
	installedAppliance(t)
	leftover := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: SystemNamespace, Name: v1alpha1.DestinationSecretName("gone")},
		Data:       map[string][]byte{v1alpha1.LogSecretToken: []byte("t")},
	}
	if err := testClient.Create(context.Background(), leftover); err != nil {
		t.Fatal(err)
	}
	wantStatus(t, h.request(http.MethodDelete, destinationPath("gone"), nil, s), http.StatusNotFound)
	if !secretGone(t, v1alpha1.DestinationSecretName("gone")) {
		t.Error("the Secret of a destination that is gone is kept")
	}
}

func TestLogDestinationTakesALargeCA(t *testing.T) {
	h := newHarness(t)
	s := h.signIn()
	installedAppliance(t)
	body := syslogDestination()
	body.Ca = LogDestinationRequestCaCustom
	body.CaCertificate = ptr("# exported CA bundle\n" + strings.Repeat("\n", 2*maxBody) + string(newTestCA(t).pem))
	wantStatus(t, h.request(http.MethodPut, destinationPath("siem"), body, s), http.StatusAccepted)
	if len(systemSecret(t, v1alpha1.DestinationSecretName("siem")).Data[v1alpha1.LogSecretCA]) == 0 {
		t.Error("the CA is not stored")
	}
	if got := bodyLimit(destinationPath("siem")); got != maxUploadBody {
		t.Errorf("body limit %d, want %d", got, maxUploadBody)
	}
}

func TestLogDestinationNotSetUp(t *testing.T) {
	h := newHarness(t)
	s := h.signIn()
	deleteAppliance(t)
	wantStatus(t, h.request(http.MethodPut, destinationPath("siem"), syslogDestination(), s), http.StatusConflict)
	wantStatus(t, h.request(http.MethodDelete, destinationPath("siem"), nil, s), http.StatusConflict)
	wantStatus(t, h.request(http.MethodPost, destinationPath("siem")+"/test", nil, s), http.StatusConflict)
}

func TestLogDestinationCertificates(t *testing.T) {
	h := newHarness(t)
	s := h.signIn()
	installedAppliance(t)
	ca := newTestCA(t)
	certPEM, keyPEM := ca.leaf(t)

	body := syslogDestination()
	body.Ca = LogDestinationRequestCaCustom
	rec := h.request(http.MethodPut, destinationPath("siem"), body, s)
	wantStatus(t, rec, http.StatusBadRequest)
	wantField(t, rec.Body.Bytes(), "caCertificate", "CA")

	body.CaCertificate = ptr(string(ca.pem))
	body.ClientCertificateChain = ptr(string(certPEM))
	body.ClientKey = ptr(string(keyPEM))
	wantStatus(t, h.request(http.MethodPut, destinationPath("siem"), body, s), http.StatusAccepted)
	data := systemSecret(t, v1alpha1.DestinationSecretName("siem")).Data
	if len(data[v1alpha1.LogSecretCA]) == 0 || string(data[v1alpha1.LogSecretKey]) != string(keyPEM) {
		t.Fatalf("secret keys %v", data)
	}
	if d, _ := getAppliance(t).Spec.LogDestination("siem"); !d.ClientCertificate || d.CA != v1alpha1.LogCACustom {
		t.Fatalf("destination %+v, want custom CA and a client certificate", d)
	}
	if strings.Contains(h.request(http.MethodGet, pathLogging, nil, s).Body.String(), "PRIVATE KEY") {
		t.Fatal("the key leaks into the answer")
	}

	// Nothing given keeps all; a new endpoint needs the key again; an empty certificate removes mutual TLS.
	body.CaCertificate, body.ClientCertificateChain, body.ClientKey = nil, nil, nil
	wantStatus(t, h.request(http.MethodPut, destinationPath("siem"), body, s), http.StatusAccepted)
	if d, _ := getAppliance(t).Spec.LogDestination("siem"); !d.ClientCertificate {
		t.Fatal("the client certificate was dropped")
	}
	body.Endpoint = "other.example.com:6514"
	rec = h.request(http.MethodPut, destinationPath("siem"), body, s)
	wantStatus(t, rec, http.StatusBadRequest)
	wantField(t, rec.Body.Bytes(), "clientKey", "key")
	body.ClientCertificateChain = ptr("")
	wantStatus(t, h.request(http.MethodPut, destinationPath("siem"), body, s), http.StatusAccepted)
	data = systemSecret(t, v1alpha1.DestinationSecretName("siem")).Data
	if len(data[v1alpha1.LogSecretKey]) != 0 || len(data[v1alpha1.LogSecretCA]) == 0 {
		t.Fatalf("secret keys %v, want the CA only", data)
	}
	body.Ca = LogDestinationRequestCaAppliance
	wantStatus(t, h.request(http.MethodPut, destinationPath("siem"), body, s), http.StatusAccepted)
	if !secretGone(t, v1alpha1.DestinationSecretName("siem")) {
		t.Error("an empty Secret is kept")
	}
}

func TestLogDestinationBasicAuth(t *testing.T) {
	h := newHarness(t)
	s := h.signIn()
	installedAppliance(t)
	body := otlpDestination(LogDestinationRequestAuthBasic)
	body.Protocol, body.Endpoint = LogDestinationRequestProtocolOtlpGrpc, "otel.example.com:4317"
	body.Username = ptr("shipper")
	rec := h.request(http.MethodPut, destinationPath("otel"), body, s)
	wantStatus(t, rec, http.StatusBadRequest)
	wantField(t, rec.Body.Bytes(), "password", "password")
	body.Password = ptr("pa55")
	wantStatus(t, h.request(http.MethodPut, destinationPath("otel"), body, s), http.StatusAccepted)
	body.Username, body.Password = nil, nil
	wantStatus(t, h.request(http.MethodPut, destinationPath("otel"), body, s), http.StatusAccepted)
	data := systemSecret(t, v1alpha1.DestinationSecretName("otel")).Data
	if string(data[v1alpha1.LogSecretUsername]) != "shipper" || string(data[v1alpha1.LogSecretPassword]) != "pa55" {
		t.Fatalf("secret %v, want the stored credentials kept", data)
	}
	body.Username = ptr("other")
	rec = h.request(http.MethodPut, destinationPath("otel"), body, s)
	wantStatus(t, rec, http.StatusBadRequest)
	wantField(t, rec.Body.Bytes(), "password", "password")
}

func TestLogDestinationDropsTheCredentialsOfAnotherServer(t *testing.T) {
	h := newHarness(t)
	s := h.signIn()
	installedAppliance(t)
	body := otlpDestination(LogDestinationRequestAuthBearer)
	body.Token = ptr("s3cret-token")
	wantStatus(t, h.request(http.MethodPut, destinationPath("otel"), body, s), http.StatusAccepted)

	// A save to another server that stopped after the Secret leaves the Secret for that server.
	stored := systemSecret(t, v1alpha1.DestinationSecretName("otel"))
	stored.Data[v1alpha1.LogSecretServer] = []byte("otlp-http https://elsewhere.example.com")
	if err := testClient.Update(context.Background(), stored); err != nil {
		t.Fatal(err)
	}
	body.Token = nil
	rec := h.request(http.MethodPut, destinationPath("otel"), body, s)
	wantStatus(t, rec, http.StatusBadRequest)
	wantField(t, rec.Body.Bytes(), "token", "token")
	body.Token = ptr("new-token")
	wantStatus(t, h.request(http.MethodPut, destinationPath("otel"), body, s), http.StatusAccepted)
	data := systemSecret(t, v1alpha1.DestinationSecretName("otel")).Data
	if string(data[v1alpha1.LogSecretToken]) != "new-token" || string(data[v1alpha1.LogSecretServer]) != "otlp-http https://otel.example.com:4318" {
		t.Fatalf("secret token %q for server %q, want the new token for the destination's server",
			data[v1alpha1.LogSecretToken], data[v1alpha1.LogSecretServer])
	}
}

func TestParseLogDestination(t *testing.T) {
	ok := syslogDestination()
	cases := []struct {
		name, dest, field string
		edit              func(b *LogDestinationRequest)
	}{
		{"bad name", "Siem", "name", nil},
		{"long name", strings.Repeat("a", 33), "name", nil},
		{"protocol", "siem", "protocol", func(b *LogDestinationRequest) { b.Protocol = "gelf" }},
		{"content", "siem", "content", func(b *LogDestinationRequest) { b.Content = "some" }},
		{"ca", "siem", "ca", func(b *LogDestinationRequest) { b.Ca = "system" }},
		{"auth", "siem", "auth", func(b *LogDestinationRequest) { b.Auth = "digest" }},
		{"syslog credentials", "siem", "auth", func(b *LogDestinationRequest) { b.Auth = LogDestinationRequestAuthBearer }},
		{"no port", "siem", "endpoint", func(b *LogDestinationRequest) { b.Endpoint = "siem.example.com" }},
		{"bad port", "siem", "endpoint", func(b *LogDestinationRequest) { b.Endpoint = "siem.example.com:70000" }},
		{"long", "siem", "endpoint", func(b *LogDestinationRequest) { b.Endpoint = strings.Repeat("a", 513) }},
		{"http scheme", "otel", "endpoint", func(b *LogDestinationRequest) {
			b.Protocol, b.Endpoint = LogDestinationRequestProtocolOtlpHttp, "http://otel.example.com"
		}},
		{"user info", "otel", "endpoint", func(b *LogDestinationRequest) {
			b.Protocol, b.Endpoint = LogDestinationRequestProtocolOtlpHttp, "https://u:p@otel.example.com"
		}},
		{"query", "otel", "endpoint", func(b *LogDestinationRequest) {
			b.Protocol, b.Endpoint = LogDestinationRequestProtocolOtlpHttp, "https://otel.example.com?token=x"
		}},
		{"empty query", "otel", "endpoint", func(b *LogDestinationRequest) {
			b.Protocol, b.Endpoint = LogDestinationRequestProtocolOtlpHttp, "https://otel.example.com/?"
		}},
		{"logs path", "otel", "endpoint", func(b *LogDestinationRequest) {
			b.Protocol, b.Endpoint = LogDestinationRequestProtocolOtlpHttp, "https://otel.example.com/v1/logs"
		}},
		{"logs path with a slash", "otel", "endpoint", func(b *LogDestinationRequest) {
			b.Protocol, b.Endpoint = LogDestinationRequestProtocolOtlpHttp, "https://otel.example.com/otlp/v1/logs/"
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b := ok
			if tc.edit != nil {
				tc.edit(&b)
			}
			if _, ferr := parseLogDestination(tc.dest, &b); ferr == nil || ferr.field != tc.field {
				t.Fatalf("error %+v, want field %s", ferr, tc.field)
			}
		})
	}
	if _, ferr := parseLogDestination("siem", nil); ferr == nil || ferr.field != "protocol" {
		t.Fatal("a missing body is refused")
	}
	if d, ferr := parseLogDestination("siem", &ok); ferr != nil || d.Endpoint != "siem.example.com:6514" {
		t.Fatalf("%+v %v", d, ferr)
	}
	logsPath := ok
	logsPath.Protocol, logsPath.Endpoint = LogDestinationRequestProtocolOtlpHttp, "https://otel.example.com/v1/logs"
	if _, ferr := parseLogDestination("otel", &logsPath); ferr == nil || !strings.Contains(ferr.message, "Leave out /v1/logs") {
		t.Fatalf("a /v1/logs endpoint: %+v", ferr)
	}
	for _, endpoint := range []string{"https://otel.example.com:70000", "https://otel.example.com:0"} {
		port := ok
		port.Protocol, port.Endpoint = LogDestinationRequestProtocolOtlpHttp, endpoint
		if _, ferr := parseLogDestination("otel", &port); ferr == nil || ferr.field != "endpoint" || ferr.message != "The port must be from 1 to 65535." {
			t.Errorf("%s: %+v, want the port refused", endpoint, ferr)
		}
	}
	withPort := ok
	withPort.Protocol, withPort.Endpoint = LogDestinationRequestProtocolOtlpHttp, "https://otel.example.com:4318"
	if _, ferr := parseLogDestination("otel", &withPort); ferr != nil {
		t.Fatalf("an endpoint with port 4318: %+v", ferr)
	}
	prefixed := ok
	prefixed.Protocol, prefixed.Endpoint = LogDestinationRequestProtocolOtlpHttp, "https://otel.example.com/otlp"
	if _, ferr := parseLogDestination("otel", &prefixed); ferr != nil {
		t.Fatalf("an endpoint with a path prefix: %+v", ferr)
	}
}

func TestClientCertificateErrors(t *testing.T) {
	keyOnly := LogDestinationRequest{ClientKey: ptr("key")}
	if ferr := destinationClientCertificate(map[string][]byte{}, &keyOnly, nil, true); ferr == nil || ferr.field != "clientCertificateChain" {
		t.Errorf("a key without a certificate: %+v", ferr)
	}
	noKey := LogDestinationRequest{ClientCertificateChain: ptr("cert")}
	if ferr := destinationClientCertificate(map[string][]byte{}, &noKey, nil, true); ferr == nil || ferr.field != "clientKey" {
		t.Errorf("a certificate without a key: %+v", ferr)
	}
	garbage := LogDestinationRequest{ClientCertificateChain: ptr("cert"), ClientKey: ptr("key")}
	if ferr := destinationClientCertificate(map[string][]byte{}, &garbage, nil, true); ferr == nil || ferr.field != "clientCertificateChain" {
		t.Errorf("an unreadable pair: %+v", ferr)
	}
	bad := LogDestinationRequest{CaCertificate: ptr("not pem")}
	d := v1alpha1.LogDestination{CA: v1alpha1.LogCACustom}
	if ferr := destinationCA(map[string][]byte{}, &d, &bad, nil); ferr == nil || ferr.field != "caCertificate" {
		t.Errorf("an unreadable CA: %+v", ferr)
	}
	token := LogDestinationRequest{Token: ptr("a\r\nX-Injected: 1")}
	d = v1alpha1.LogDestination{Auth: v1alpha1.LogAuthBearer}
	if ferr := destinationCredentials(map[string][]byte{}, &d, &token, nil, true); ferr == nil || ferr.field != "token" {
		t.Errorf("a token with a line break: %+v", ferr)
	}
	user := LogDestinationRequest{Username: ptr("a:b"), Password: ptr("p")}
	d = v1alpha1.LogDestination{Auth: v1alpha1.LogAuthBasic}
	if ferr := destinationCredentials(map[string][]byte{}, &d, &user, nil, true); ferr == nil || ferr.field != "username" {
		t.Errorf("a user name with a colon: %+v", ferr)
	}
}

func wantBodyHas(t *testing.T, body, want string) {
	t.Helper()
	if !strings.Contains(body, want) {
		t.Errorf("answer %s, want %s", body, want)
	}
}
