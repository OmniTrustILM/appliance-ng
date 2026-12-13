package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"software.sslmate.com/src/go-pkcs12"

	"github.com/OmniTrustILM/appliance-ng/internal/platform"
	"github.com/OmniTrustILM/appliance-ng/internal/setup"
)

// adminCredentialChain returns an administrator CA and a client certificate it issued, with the client's key.
func adminCredentialChain(t *testing.T) (ca, leaf *x509.Certificate, key *ecdsa.PrivateKey) {
	t.Helper()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().Truncate(time.Second)
	caTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(10), Subject: pkix.Name{CommonName: "admin-ca", Organization: []string{"ILM"}},
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(time.Hour), IsCA: true, BasicConstraintsValid: true,
		KeyUsage: x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	if ca, err = x509.ParseCertificate(der); err != nil {
		t.Fatal(err)
	}
	if key, err = ecdsa.GenerateKey(elliptic.P256(), rand.Reader); err != nil {
		t.Fatal(err)
	}
	der, err = x509.CreateCertificate(rand.Reader, &x509.Certificate{
		SerialNumber: big.NewInt(4242), Subject: pkix.Name{CommonName: "admin"}, NotBefore: now.Add(-time.Minute),
		NotAfter: now.Add(time.Hour), KeyUsage: x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}, ca, &key.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	if leaf, err = x509.ParseCertificate(der); err != nil {
		t.Fatal(err)
	}
	return ca, leaf, key
}

// assertNoKey fails when out holds the private key or a PEM block.
func assertNoKey(t *testing.T, out string, key *ecdsa.PrivateKey) {
	t.Helper()
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	scalar, err := key.Bytes()
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{hex.EncodeToString(der), base64.StdEncoding.EncodeToString(der),
		hex.EncodeToString(scalar), strings.ToUpper(hex.EncodeToString(scalar)), "PRIVATE", "BEGIN "} {
		if strings.Contains(out, secret) {
			t.Errorf("drive printed key material:\n%s", out)
		}
	}
}

func TestUIClientLogsTheAcceptableCAsOncePerSet(t *testing.T) {
	const host = "ilm.appliance.internal"
	root, rootPEM, served := builtinCA(t, host)
	consoleSrv := console(t, served, rootPEM)
	roots := x509.NewCertPool()
	roots.AddCert(root)
	c := newClient(consoleSrv.URL, roots, host)

	adminCA, leaf, key := adminCredentialChain(t)
	clientCAs := x509.NewCertPool()
	clientCAs.AddCert(adminCA)
	clientCAs.AddCert(root)
	ui := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("ok"))
	}))
	ui.TLS = &tls.Config{Certificates: []tls.Certificate{served}, ClientAuth: tls.RequireAndVerifyClientCert,
		ClientCAs: clientCAs}
	ui.StartTLS()
	t.Cleanup(ui.Close)
	cert := tls.Certificate{Certificate: [][]byte{leaf.Raw, adminCA.Raw}, PrivateKey: key, Leaf: leaf}
	o := options{uiURL: "https://" + host, uiAddr: ui.Listener.Addr().String()}

	out := captureStdout(t, func() {
		client, err := uiClient(context.Background(), c, o, cert)
		if err != nil {
			t.Fatalf("uiClient = %v", err)
		}
		for range 2 {
			res, err := client.Get(o.uiURL + "/api/v1/connectors")
			if err != nil {
				t.Fatalf("GET through the ILM client = %v", err)
			}
			_, _ = io.Copy(io.Discard, res.Body)
			_ = res.Body.Close()
			client.CloseIdleConnections()
		}
	})
	if n := strings.Count(out, "drive: the server accepts client certificates of 2 CA(s)"); n != 1 {
		t.Errorf("the acceptable CAs were logged %d times, want once:\n%s", n, out)
	}
	for _, want := range []string{
		"accepted CA " + adminCA.Subject.String() + ", local-ca-ski=" + hex.EncodeToString(adminCA.SubjectKeyId) + " (matched by subject)",
		"accepted CA " + root.Subject.String() + ", local-ca-ski=" + hex.EncodeToString(root.SubjectKeyId) + " (matched by subject)",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("the output lacks %q:\n%s", want, out)
		}
	}
	assertNoKey(t, out, key)
}

func TestDescribeCAWithoutAKnownCertificate(t *testing.T) {
	_, _, served := builtinCA(t, "x")
	other := served.Leaf
	if got := describeCA(other.RawSubject, nil); got != other.Subject.String()+", no local CA with this subject" {
		t.Errorf("describeCA of an unknown subject = %q", got)
	}
	if got := describeCA([]byte{0x01}, nil); got != "an unparseable subject, no local CA with this subject" {
		t.Errorf("describeCA of a broken subject = %q", got)
	}
}

func TestCredentialCertificateLogsTheLeaf(t *testing.T) {
	const password = "p12-password-93ac"
	adminCA, leaf, key := adminCredentialChain(t)
	pfx, err := pkcs12.Modern.Encode(key, leaf, []*x509.Certificate{adminCA}, password)
	if err != nil {
		t.Fatal(err)
	}
	var cert tls.Certificate
	out := captureStdout(t, func() { cert, err = credentialCertificate(pfx, password) })
	if err != nil || cert.Leaf == nil {
		t.Fatalf("credentialCertificate = %v", err)
	}
	want := `drive: administrator certificate "admin" serial 4242 issued by "` + adminCA.Subject.String() +
		`" AKI ` + hex.EncodeToString(leaf.AuthorityKeyId) + " not before " + leaf.NotBefore.UTC().Format(time.RFC3339)
	if !strings.Contains(out, want) {
		t.Errorf("the output lacks %q:\n%s", want, out)
	}
	if strings.Count(out, "administrator certificate") != 1 {
		t.Errorf("the leaf was logged more than once:\n%s", out)
	}
	if strings.Contains(out, password) {
		t.Errorf("drive printed the credential's password:\n%s", out)
	}
	assertNoKey(t, out, key)
}

func TestErrorHistoryKeepsEachDistinctErrorWithItsFirstTime(t *testing.T) {
	saved := pollInterval
	pollInterval = time.Millisecond
	t.Cleanup(func() { pollInterval = saved })
	start := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	calls := 0
	h := newErrorHistory()
	h.now = func() time.Time { return start.Add(time.Duration(calls) * time.Second) }
	errA, errB := errors.New("tls: unknown certificate authority"), errors.New("HTTP 503")
	var err error
	out := captureStdout(t, func() {
		err = waitUntil(context.Background(), 30*time.Millisecond, h.record(func() error {
			calls++
			if calls <= 2 {
				return errA
			}
			return errB
		}))
		h.print()
	})
	if !errors.Is(err, errB) {
		t.Fatalf("waitUntil = %v, want the last error", err)
	}
	for _, want := range []string{
		"drive: error first seen 2026-12-11T10:00:01Z: tls: unknown certificate authority\n",
		"drive: error first seen 2026-12-11T10:00:03Z: HTTP 503\n",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("the output lacks %q:\n%s", want, out)
		}
	}
	if strings.Index(out, "unknown certificate authority") > strings.Index(out, "HTTP 503") {
		t.Errorf("the errors are not in the order first seen:\n%s", out)
	}
	if strings.Count(out, "first seen") != 2 {
		t.Errorf("want two distinct errors:\n%s", out)
	}
}

func TestViewKubeconfigIsWrittenForTheOwnerOnly(t *testing.T) {
	var role any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method+" "+r.URL.Path != "POST /appliance/api/v1/access/kubeconfig" {
			http.NotFound(w, r)
			return
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		role = body["role"]
		_, _ = w.Write([]byte("token: " + testKubeSecret))
	}))
	defer srv.Close()
	out := filepath.Join(t.TempDir(), "view.kubeconfig")
	var kubeconfig []byte
	var err error
	printed := captureStdout(t, func() { kubeconfig, err = newClient(srv.URL, nil, "").viewKubeconfig(context.Background(), out) })
	if err != nil {
		t.Fatalf("viewKubeconfig = %v", err)
	}
	if role != "view" {
		t.Errorf("the kubeconfig was requested with role %v, want view", role)
	}
	if string(kubeconfig) != "token: "+testKubeSecret {
		t.Errorf("viewKubeconfig = %q, want the answer", kubeconfig)
	}
	if info, err := os.Stat(out); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("kubeconfig file = %v, %v, want mode 0600", info, err)
	}
	if strings.Contains(printed, testKubeSecret) {
		t.Errorf("drive printed the kubeconfig:\n%s", printed)
	}
}

func TestCollectRegistrationReadsNoSecret(t *testing.T) {
	pod := func(ns, name string) *corev1.Pod {
		return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name},
			Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "main"}}}}
	}
	cs := fake.NewClientset(pod("traefik", "traefik-1"), pod("cert-manager", "cert-manager-1"),
		pod(platform.OperatorNamespace, "operator-1"), pod(platform.Namespace, "core-1"),
		pod(platform.Namespace, platform.Name+"-keycloak-0"),
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: platform.Namespace, Name: platform.AdminCASecret}})
	object := func(apiVersion, kind, name string) *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: map[string]any{"apiVersion": apiVersion, "kind": kind,
			"metadata": map[string]any{"name": name, "namespace": platform.Namespace}}}
	}
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{tlsOptions: "TLSOptionList", certificates: "CertificateList"},
		object("traefik.io/v1alpha1", "TLSOption", platform.TLSOptionName),
		object("cert-manager.io/v1", "Certificate", "admin-ca-certificate"),
		object("cert-manager.io/v1", "Certificate", "admin-certificate"))
	dir := filepath.Join(t.TempDir(), "registration")
	var err error
	captureStdout(t, func() { err = collectRegistration(context.Background(), cs, dyn, dir) })
	if err != nil {
		t.Fatalf("collectRegistration = %v", err)
	}
	for _, name := range []string{"tlsoption-ilm-mtls.json", "certificate-admin-ca-certificate.json",
		"certificate-admin-certificate.json", "traefik.traefik-1.main.log", "cert-manager.cert-manager-1.main.log",
		platform.OperatorNamespace + ".operator-1.main.log", "pods.json",
		platform.Namespace + "." + platform.Name + "-keycloak-0.main.log"} {
		if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
			t.Errorf("collectRegistration wrote no %s: %v", name, err)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, platform.Namespace+".core-1.main.log")); err == nil {
		t.Error("collectRegistration kept the log of an ILM pod other than Keycloak")
	}
	for _, a := range append(cs.Actions(), dyn.Actions()...) {
		if a.GetResource().Resource == "secrets" {
			t.Errorf("collectRegistration read a Secret: %v", a)
		}
	}
}

func TestPodSummaryNamesWhyAContainerWaits(t *testing.T) {
	waiting := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: platform.Namespace, Name: "core-1"},
		Status: corev1.PodStatus{Phase: corev1.PodPending, ContainerStatuses: []corev1.ContainerStatus{{
			Name: "core", RestartCount: 3,
			State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ImagePullBackOff", Message: "not found"}},
		}}}}
	failed := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: platform.Namespace, Name: "migrate-1"},
		Status: corev1.PodStatus{Phase: corev1.PodFailed, ContainerStatuses: []corev1.ContainerStatus{{
			Name:                 "migrate",
			State:                corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{Reason: "Error", ExitCode: 2}},
			LastTerminationState: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{Reason: "OOMKilled", ExitCode: 137}},
		}}}}
	dir := t.TempDir()
	if err := savePods(context.Background(), fake.NewClientset(waiting, failed), filepath.Join(dir, "pods.json")); err != nil {
		t.Fatalf("savePods = %v", err)
	}
	data, err := os.ReadFile(filepath.Join(dir, "pods.json"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"core-1", "Pending", "ImagePullBackOff", "not found", `"restarts": 3`,
		"migrate-1", "Error (exit 2)"} {
		if !strings.Contains(string(data), want) {
			t.Errorf("pods.json names no %q:\n%s", want, data)
		}
	}
	if strings.Contains(string(data), "OOMKilled") {
		t.Errorf("pods.json reports the previous exit over the current one:\n%s", data)
	}
}

func TestCollectRegistrationGoesOnAfterARefusal(t *testing.T) {
	cs := fake.NewClientset()
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{tlsOptions: "TLSOptionList", certificates: "CertificateList"})
	dyn.PrependReactor("get", "tlsoptions", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("tlsoptions is forbidden")
	})
	dir := filepath.Join(t.TempDir(), "registration")
	var err error
	captureStdout(t, func() { err = collectRegistration(context.Background(), cs, dyn, dir) })
	if err == nil || !strings.Contains(err.Error(), "forbidden") || !strings.Contains(err.Error(), "admin-certificate") {
		t.Errorf("collectRegistration = %v, want the refusal and the missing Certificates", err)
	}
}

func TestValidateRequiresTheDiagFlags(t *testing.T) {
	o := options{user: "u", password: "p", seedFile: "s", hostName: "h"}
	if err := o.validate(cmdDiag); err == nil {
		t.Error("validate passed without --out and --dir")
	}
	o.out, o.dir = "kubeconfig", "dir"
	if err := o.validate(cmdDiag); err != nil {
		t.Errorf("validate = %v", err)
	}
}

func TestDiagWritesTheViewKubeconfigAndRefusesABrokenOne(t *testing.T) {
	_, rootPEM, served := builtinCA(t, testHostName)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /appliance/api/v1/ca.pem", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(rootPEM) })
	mux.HandleFunc("GET /healthz", func(http.ResponseWriter, *http.Request) {})
	mux.HandleFunc("POST /appliance/api/v1/session", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"csrfToken":"t"}`))
	})
	mux.HandleFunc("POST /appliance/api/v1/access/kubeconfig", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("token: " + testKubeSecret))
	})
	srv := httptest.NewUnstartedServer(mux)
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{served}}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	dir := t.TempDir()
	o := options{url: srv.URL, user: "admin", password: "p", hostName: testHostName,
		seedFile: filepath.Join(dir, "seed"), out: filepath.Join(dir, "view.kubeconfig"), dir: filepath.Join(dir, "diag")}
	if err := writeSeed(o.seedFile, "JBSWY3DPEHPK3PXP", time.Unix(0, 0)); err != nil {
		t.Fatal(err)
	}
	var err error
	out := captureStdout(t, func() { err = diag(context.Background(), o) })
	if err == nil || strings.Contains(err.Error(), testKubeSecret) || strings.Contains(out, testKubeSecret) {
		t.Errorf("diag = %v, output %q, want a refused kubeconfig that is never printed", err, out)
	}
	if info, statErr := os.Stat(o.out); statErr != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("kubeconfig file = %v, %v, want mode 0600", info, statErr)
	}
}

// TestDiagReachesAConsoleThatServesTheSetupCertificate checks that diag works before setup is complete, when the
// console still serves the setup certificate of --ca-file.
func TestDiagReachesAConsoleThatServesTheSetupCertificate(t *testing.T) {
	const nodeIP = "10.0.2.15"
	_, rootPEM, _ := builtinCA(t, testHostName)
	self, _, err := setup.SelfSigned([]string{nodeIP})
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /appliance/api/v1/ca.pem", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(rootPEM) })
	mux.HandleFunc("GET /healthz", func(http.ResponseWriter, *http.Request) {})
	mux.HandleFunc("POST /appliance/api/v1/session", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"csrfToken":"t"}`))
	})
	issued := false
	mux.HandleFunc("POST /appliance/api/v1/access/kubeconfig", func(w http.ResponseWriter, _ *http.Request) {
		issued = true
		_, _ = w.Write([]byte("token: " + testKubeSecret))
	})
	srv := httptest.NewUnstartedServer(mux)
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{self}}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	dir := t.TempDir()
	caFile := filepath.Join(dir, "setup.pem")
	if err := os.WriteFile(caFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: self.Certificate[0]}), 0o600); err != nil {
		t.Fatal(err)
	}
	o := options{url: srv.URL, user: "admin", password: "p", hostName: testHostName, caFile: caFile, serverName: nodeIP,
		seedFile: filepath.Join(dir, "seed"), out: filepath.Join(dir, "view.kubeconfig"), dir: filepath.Join(dir, "diag")}
	if err := writeSeed(o.seedFile, "JBSWY3DPEHPK3PXP", time.Unix(0, 0)); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	captureStdout(t, func() { _ = diag(ctx, o) })
	if !issued {
		t.Error("diag issued no kubeconfig from a console that serves the setup certificate")
	}
}
