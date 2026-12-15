// Package leak checks that the secrets an appliance holds never reach what an operator can read: the API's answers,
// the audit log and the logs.
package leak

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"filippo.io/age"
	"github.com/pquerna/otp"
	"github.com/pquerna/otp/totp"
	talosx509 "github.com/siderolabs/crypto/x509"
	clientconfig "github.com/siderolabs/talos/pkg/machinery/client/config"
	configdoc "github.com/siderolabs/talos/pkg/machinery/config/config"
	"github.com/siderolabs/talos/pkg/machinery/config/types/block"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes"
	kubefake "k8s.io/client-go/kubernetes/fake"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	metadatafake "k8s.io/client-go/metadata/fake"
	"k8s.io/client-go/rest"
	clienttesting "k8s.io/client-go/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	"github.com/OmniTrustILM/appliance-ng/api/v1alpha1"
	"github.com/OmniTrustILM/appliance-ng/internal/access"
	"github.com/OmniTrustILM/appliance-ng/internal/api"
	"github.com/OmniTrustILM/appliance-ng/internal/audit"
	"github.com/OmniTrustILM/appliance-ng/internal/auth"
	"github.com/OmniTrustILM/appliance-ng/internal/certs"
	"github.com/OmniTrustILM/appliance-ng/internal/diskkey"
	"github.com/OmniTrustILM/appliance-ng/internal/hsm"
	"github.com/OmniTrustILM/appliance-ng/internal/kube"
	"github.com/OmniTrustILM/appliance-ng/internal/platform"
	"github.com/OmniTrustILM/appliance-ng/internal/recovery"
	"github.com/OmniTrustILM/appliance-ng/internal/support"
	"github.com/OmniTrustILM/appliance-ng/internal/talos"
)

const (
	user         = "admin"
	password     = "correct horse battery staple"
	peerAddress  = "192.0.2.10:40000"
	nodeAddress  = "192.0.2.10"
	nodeHostName = "appliance.example.com"
	apiBase      = "/appliance/api/v1"
)

var (
	testClient client.Client
	testConfig *rest.Config
)

func TestMain(m *testing.M) {
	os.Exit(run(m))
}

func run(m *testing.M) int {
	_ = os.Setenv(kube.NodeNameEnv, "ilm")
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		println("KUBEBUILDER_ASSETS is not set; run the tests with make test")
		return 1
	}
	env := &envtest.Environment{
		CRDDirectoryPaths:     []string{filepath.Join("..", "..", "config", "crd")},
		ErrorIfCRDPathMissing: true,
	}
	cfg, err := env.Start()
	if err != nil {
		println("start envtest:", err.Error())
		return 1
	}
	defer func() { _ = env.Stop() }()
	testConfig = cfg
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{clientgoscheme.AddToScheme, v1alpha1.AddToScheme} {
		if err := add(scheme); err != nil {
			println("scheme:", err.Error())
			return 1
		}
	}
	if testClient, err = client.New(cfg, client.Options{Scheme: scheme}); err != nil {
		println("client:", err.Error())
		return 1
	}
	for _, ns := range []string{api.SystemNamespace, platform.Namespace, access.Namespace, certs.ClusterResourceNamespace, hsm.Namespace} {
		if err := testClient.Create(context.Background(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}); err != nil {
			println("namespace:", err.Error())
			return 1
		}
	}
	return m.Run()
}

// secrets are the values that must never be readable: each is random, so that no fixed text in an answer can match.
type secrets struct {
	// recovery is the passphrase of a node's volumes, held in its machine configuration.
	recovery diskkey.Passphrase
	// pin is the PIN of an HSM, held in a Secret of the appliance.
	pin string
	// kit is the passphrase that encrypts the recovery kit.
	kit string
	// vendorFile is the content of an HSM vendor file, held in a Secret of the appliance.
	vendorFile string
	// vendorConfig is the whole Utimaco configuration that holds vendorFile: a Secret that is dumped encodes it whole.
	vendorConfig string
}

func randomText(t *testing.T, n int) string {
	t.Helper()
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(b)
}

func newSecrets(t *testing.T) secrets {
	t.Helper()
	p, err := diskkey.New()
	if err != nil {
		t.Fatal(err)
	}
	s := secrets{recovery: p, pin: "pin-" + randomText(t, 8), kit: "kit-" + randomText(t, 12),
		vendorFile: "vendorfile-" + randomText(t, 12)}
	s.vendorConfig = "# " + s.vendorFile + "\n[HSMCluster]\nDevices = " + hsmDevice(t) + "\n"
	return s
}

func (s secrets) named() map[string]string {
	return map[string]string{"recovery passphrase": s.recovery.Reveal(), "HSM PIN": s.pin, "kit passphrase": s.kit,
		"HSM vendor file": s.vendorFile, "whole HSM vendor file": s.vendorConfig}
}

// forms returns the text as it is and as base64, hex, URL-escaped and JSON-escaped text, whichever way a dump could have encoded it,
// by encoding.
func forms(secret string) map[string]string {
	raw := []byte(secret)
	return map[string]string{
		"plain text":         secret,
		"base64":             base64.StdEncoding.EncodeToString(raw),
		"unpadded base64":    base64.RawStdEncoding.EncodeToString(raw),
		"base64url":          base64.URLEncoding.EncodeToString(raw),
		"unpadded base64url": base64.RawURLEncoding.EncodeToString(raw),
		"hex":                hex.EncodeToString(raw),
		"upper-case hex":     strings.ToUpper(hex.EncodeToString(raw)),
		"URL query escaped":  url.QueryEscape(secret),
		"URL path escaped":   url.PathEscape(secret),
		"JSON escaped":       jsonEscaped(secret),
	}
}

// leaks returns the descriptions of the secrets that data holds, in any of their forms.
func (s secrets) leaks(data []byte) []string {
	return leaksOf(data, s.named())
}

// leaksOf returns the descriptions of the named secrets that data holds, in any of their forms.
func leaksOf(data []byte, named map[string]string) []string {
	var found []string
	for name, secret := range named {
		for encoding, form := range forms(secret) {
			if bytes.Contains(data, []byte(form)) {
				found = append(found, name+" as "+encoding)
			}
		}
	}
	return found
}

func (s secrets) check(t *testing.T, where string, data []byte) {
	t.Helper()
	for _, found := range s.leaks(data) {
		t.Errorf("%s holds the %s", where, found)
	}
}

// checkKitContent opens the kit with its passphrase: the recovery passphrase of the node is in it, and nothing else
// that is secret is, in any of its files.
func (s secrets) checkKitContent(t *testing.T, body []byte) {
	t.Helper()
	opened, err := recovery.Open(body, s.kit)
	if err != nil {
		t.Fatalf("opening the recovery kit: %v", err)
	}
	if len(opened.Entries) != 1 || opened.Entries[0].Passphrase.Reveal() != s.recovery.Reveal() {
		t.Fatalf("the kit holds %d recovery passphrases; want the node's one", len(opened.Entries))
	}
	id, err := age.NewScryptIdentity(s.kit)
	if err != nil {
		t.Fatal(err)
	}
	plain, err := age.Decrypt(bytes.NewReader(body), id)
	if err != nil {
		t.Fatalf("decrypting the recovery kit: %v", err)
	}
	archive, err := io.ReadAll(plain)
	if err != nil {
		t.Fatalf("decrypting the recovery kit: %v", err)
	}
	for _, found := range s.kitLeaks(archive) {
		t.Errorf("the opened recovery kit holds the %s", found)
	}
}

// kitLeaks returns the descriptions of the secrets that archive, a decrypted kit, holds anywhere but in the one entry
// of the recovery passphrase that the kit is for.
func (s secrets) kitLeaks(archive []byte) []string {
	entry := []byte(`"passphrase": "` + s.recovery.Reveal() + `"`)
	if bytes.Count(archive, entry) != 1 {
		return []string{"recovery passphrase not exactly once as its entry"}
	}
	return s.leaks(bytes.Replace(archive, entry, nil, 1))
}

func TestLeakScannerFindsEveryEncoding(t *testing.T) {
	s := newSecrets(t)
	for name, secret := range s.named() {
		for _, form := range forms(secret) {
			if got := s.leaks([]byte(`{"x":"` + form + `"}`)); len(got) == 0 {
				t.Errorf("the scan missed the %s as %q", name, form)
			}
		}
	}
	if got := s.leaks([]byte(`{"encryption":"node-key"}`)); len(got) != 0 {
		t.Errorf("the scan found %v in an answer without secrets", got)
	}
}

func TestKitScanExemptsOnlyThePassphraseEntry(t *testing.T) {
	s := newSecrets(t)
	entry := `[{"node": "n1", "passphrase": "` + s.recovery.Reveal() + `", "check": "c"}]`
	if got := s.kitLeaks([]byte("README\x00" + entry)); len(got) != 0 {
		t.Errorf("the scan found %v in a kit that holds only its entry", got)
	}
	for i, archive := range []string{
		"README " + s.pin + "\x00" + entry,
		entry + `{"extra": "` + s.vendorFile + `"}`,
		entry + "\x00notes " + s.recovery.Reveal(),
		"README\x00" + strings.Replace(entry, "passphrase", "secret", 1),
	} {
		if got := s.kitLeaks([]byte(archive)); len(got) == 0 {
			t.Errorf("the scan missed the secret outside the passphrase entry in case %d", i)
		}
	}
}

// node is a Talos node that holds the recovery passphrase in its volume documents and generates talosconfigs.
type node struct {
	talos.Node
	recovery diskkey.Passphrase
}

func (n *node) Documents(context.Context, ...string) ([]configdoc.Document, error) {
	state, ephemeral, data := block.NewVolumeConfigV1Alpha1(), block.NewVolumeConfigV1Alpha1(), block.NewUserVolumeConfigV1Alpha1()
	state.MetaName, ephemeral.MetaName, data.MetaName = "STATE", "EPHEMERAL", "data"
	keys := []block.EncryptionKey{{KeySlot: 0, KeyNodeID: &block.EncryptionKeyNodeID{}}}
	state.EncryptionSpec.EncryptionKeys = keys
	withRecovery := append(keys[:1:1], block.EncryptionKey{KeySlot: diskkey.Slot, KeyStatic: &block.EncryptionKeyStatic{KeyData: n.recovery.Reveal()}})
	ephemeral.EncryptionSpec.EncryptionKeys, data.EncryptionSpec.EncryptionKeys = withRecovery, withRecovery
	return []configdoc.Document{state, ephemeral, data}, nil
}

func (n *node) ClientConfig(_ context.Context, _ []string, ttl time.Duration) ([]byte, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(ttl)}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, key.Public(), key)
	if err != nil {
		return nil, err
	}
	crt := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	cfg := clientconfig.NewConfig("appliance", []string{nodeAddress}, []byte("ca"),
		&talosx509.PEMEncodedCertificateAndKey{Crt: crt, Key: []byte("talos-client-key")})
	return cfg.Bytes()
}

// cluster is the Talos API of the nodes: all of them are n.
type cluster struct {
	talos.Cluster
	n *node
}

func (c cluster) Node(string) talos.Node { return c.n }

// appliance is a running API server with its audit log and captured log.
type appliance struct {
	handler  http.Handler
	auditDir string
	logs     *bytes.Buffer
	now      time.Time
	seed     string
}

// start sets up an appliance whose node holds s and returns its API.
func start(t *testing.T, s secrets) *appliance {
	t.Helper()
	ctx := context.Background()
	for _, ns := range []string{api.SystemNamespace, platform.Namespace, hsm.Namespace} {
		if err := testClient.DeleteAllOf(ctx, &corev1.Secret{}, client.InNamespace(ns)); err != nil {
			t.Fatal(err)
		}
	}
	if err := testClient.DeleteAllOf(ctx, &corev1.Secret{}, client.InNamespace(access.Namespace)); err != nil {
		t.Fatal(err)
	}
	if err := testClient.Delete(ctx, &v1alpha1.Appliance{ObjectMeta: metav1.ObjectMeta{Name: v1alpha1.ApplianceName}}); client.IgnoreNotFound(err) != nil {
		t.Fatal(err)
	}
	seedAppliance(t)
	fillAccessTokens(t)

	dir := t.TempDir()
	log, err := audit.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = log.Close() })
	users := auth.NewSecretUserStore(testClient, api.SystemNamespace)
	seed, _, err := auth.NewTOTP(user, "test")
	if err != nil {
		t.Fatal(err)
	}
	hash, err := auth.HashPassword(password)
	if err != nil {
		t.Fatal(err)
	}
	if err := users.Create(ctx, auth.User{Name: user, PasswordHash: hash, TOTPSeed: seed}); err != nil {
		t.Fatal(err)
	}
	kubeClient, err := kubernetes.NewForConfig(testConfig)
	if err != nil {
		t.Fatal(err)
	}
	a := &appliance{auditDir: dir, logs: &bytes.Buffer{}, now: time.Date(2026, 11, 18, 10, 0, 0, 0, time.UTC), seed: seed}
	n := &node{recovery: s.recovery}
	a.handler = api.NewServer(api.Deps{
		Client:    testClient,
		Reader:    testClient,
		Kube:      kubeClient,
		ClusterCA: testConfig.CAData,
		Users:     users,
		Audit:     log,
		Log:       slog.New(slog.NewJSONHandler(a.logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
		Now:       func() time.Time { return a.now },
		Talos:     func(context.Context) (talos.Node, error) { return n, nil },
		Nodes:     func(context.Context) (talos.Cluster, error) { return cluster{n: n}, nil },
	}).Handler()
	return a
}

// seedAppliance creates a set-up Appliance with one node whose volumes are sealed with a node key.
func seedAppliance(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	a := &v1alpha1.Appliance{
		ObjectMeta: metav1.ObjectMeta{Name: v1alpha1.ApplianceName},
		Spec:       v1alpha1.ApplianceSpec{Cluster: v1alpha1.ClusterSpec{Nodes: []v1alpha1.ClusterNode{{HostName: nodeHostName}}}},
	}
	if err := testClient.Create(ctx, a); err != nil {
		t.Fatal(err)
	}
	a.Status.Setup, a.Status.NodeAddress = v1alpha1.SetupComplete, nodeAddress
	a.Status.Cluster = &v1alpha1.ClusterStatus{Nodes: []v1alpha1.NodeStatus{{HostName: nodeHostName, Ready: true, Encryption: "node-key"}}}
	if err := testClient.Status().Update(ctx, a); err != nil {
		t.Fatal(err)
	}
}

// fillAccessTokens plays the token controller, which envtest does not run, until the test ends.
func fillAccessTokens(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	t.Cleanup(func() { cancel(); <-done })
	go func() {
		defer close(done)
		for ctx.Err() == nil {
			list := &corev1.SecretList{}
			_ = testClient.List(ctx, list, client.InNamespace(access.Namespace))
			for i := range list.Items {
				if item := &list.Items[i]; len(item.Data[corev1.ServiceAccountTokenKey]) == 0 {
					item.Data = map[string][]byte{corev1.ServiceAccountTokenKey: []byte("token-" + time.Now().Format(time.RFC3339Nano))}
					_ = testClient.Update(ctx, item)
				}
			}
			time.Sleep(10 * time.Millisecond)
		}
	}()
}

type session struct{ cookie, csrf string }

func (a *appliance) do(t *testing.T, s *session, method, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var r io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		r = bytes.NewReader(data)
	}
	req := httptest.NewRequest(method, apiBase+path, r)
	req.RemoteAddr = peerAddress
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if s != nil {
		req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: s.cookie})
		req.Header.Set(auth.CSRFHeader, s.csrf)
	}
	rec := httptest.NewRecorder()
	a.handler.ServeHTTP(rec, req)
	return rec
}

func (a *appliance) signIn(t *testing.T) *session {
	t.Helper()
	code, err := totp.GenerateCodeCustom(a.seed, a.now, totp.ValidateOpts{Period: 30, Digits: otp.DigitsSix, Algorithm: otp.AlgorithmSHA1})
	if err != nil {
		t.Fatal(err)
	}
	rec := a.do(t, nil, http.MethodPost, "/session", map[string]string{"user": user, "password": password, "totp": code})
	if rec.Code != http.StatusOK {
		t.Fatalf("sign-in status %d: %s", rec.Code, rec.Body)
	}
	var body api.CsrfToken
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	for _, c := range rec.Result().Cookies() {
		if c.Name == auth.SessionCookieName {
			return &session{cookie: c.Value, csrf: body.CsrfToken}
		}
	}
	t.Fatal("sign-in set no session cookie")
	return nil
}

// dump is an answer as an operator sees it: its headers and its body.
func dump(rec *httptest.ResponseRecorder) []byte {
	var b bytes.Buffer
	_ = rec.Header().Write(&b)
	b.Write(rec.Body.Bytes())
	return b.Bytes()
}

func TestNoSecretInSupportBundleAuditOrAPI(t *testing.T) {
	s := newSecrets(t)
	a := start(t, s)
	session := a.signIn(t)

	// The HSM PIN and the vendor files go to the profiles' Secrets through the API, and are never returned.
	var current api.HsmList
	if err := json.Unmarshal(a.do(t, session, http.MethodGet, "/hsm", nil).Body.Bytes(), &current); err != nil {
		t.Fatalf("reading the HSM profiles: %v", err)
	}
	utimaco := api.HsmProfileUpdate{Name: "cs", Kind: api.Network, Vendor: api.Utimaco, Pin: &s.pin,
		Image: new("registry.example.com/pkcs11-sidecar-utimaco@sha256:" + strings.Repeat("0", 64)),
		Files: &map[string][]byte{"cs_pkcs11_R3.cfg": []byte(s.vendorConfig)}}
	profiles := api.HsmUpdate{
		Items:   []api.HsmProfileUpdate{{Name: "yubi-1", Kind: api.Usb, Vendor: api.Yubihsm, Node: new(nodeHostName), Pin: &s.pin}, utimaco},
		Version: current.Version,
	}
	for _, req := range []struct {
		method, path string
		body         any
	}{
		{http.MethodPost, "/hsm/preflight", utimaco},
		{http.MethodPut, "/hsm", profiles},
		{http.MethodPost, "/hsm/yubi-1/test", api.HsmTestRequest{SelfTest: new(true)}},
	} {
		rec := a.do(t, session, req.method, req.path, req.body)
		if rec.Code >= http.StatusInternalServerError && rec.Code != http.StatusServiceUnavailable {
			t.Errorf("%s %s: status %d", req.method, req.path, rec.Code)
		}
		s.check(t, req.method+" "+req.path, dump(rec))
	}
	// The kit is issued after the HSM is configured, so that it could have taken the PIN or a vendor file.
	kit := a.do(t, session, http.MethodPost, "/recovery-kit", api.RecoveryKitRequest{Passphrase: &s.kit})
	if kit.Code != http.StatusOK {
		t.Fatalf("issuing the kit: status %d", kit.Code)
	}
	// The kit is encrypted with its passphrase: no secret is in it as it is sent.
	s.check(t, "the recovery kit answer", dump(kit))

	s.checkKitContent(t, kit.Body.Bytes())

	stored := &corev1.Secret{}
	if err := testClient.Get(context.Background(), client.ObjectKey{Namespace: hsm.Namespace, Name: "hsm-yubi-1-pin"}, stored); err != nil || string(stored.Data[hsm.PINKey]) != s.pin {
		t.Errorf("the PIN Secret of the profile: %v; want the PIN stored", err)
	}
	appliance := &v1alpha1.Appliance{}
	if err := testClient.Get(context.Background(), client.ObjectKey{Name: v1alpha1.ApplianceName}, appliance); err != nil || len(appliance.Spec.Hsm) != 2 {
		t.Fatalf("the HSM profiles: %v", err)
	}
	if err := testClient.Get(context.Background(), client.ObjectKey{Namespace: hsm.Namespace, Name: appliance.Spec.Hsm[1].FilesRef}, stored); err != nil ||
		string(stored.Data["cs_pkcs11_R3.cfg"]) != s.vendorConfig {
		t.Errorf("the files Secret of the profile: %v; want the vendor file stored", err)
	}

	for _, path := range []string{"/cluster", "/recovery-kit", "/appliance", "/status", "/node", "/access", "/hsm", "/audit?limit=100"} {
		rec := a.do(t, session, http.MethodGet, path, nil)
		if rec.Code >= http.StatusInternalServerError {
			t.Errorf("GET %s: status %d", path, rec.Code)
		}
		s.check(t, "GET "+path, dump(rec))
	}
	cluster := a.do(t, session, http.MethodGet, "/cluster", nil)
	if cluster.Code != http.StatusOK || !strings.Contains(cluster.Body.String(), `"encryption":"node-key"`) {
		t.Errorf("GET /cluster: status %d, body %s; want the node's encryption", cluster.Code, cluster.Body)
	}

	files, err := os.ReadDir(a.auditDir)
	if err != nil || len(files) == 0 {
		t.Fatalf("audit files %v, %v", files, err)
	}
	for _, f := range files {
		data, err := os.ReadFile(filepath.Join(a.auditDir, f.Name()))
		if err != nil {
			t.Fatal(err)
		}
		s.check(t, "the audit file "+f.Name(), data)
	}
	s.check(t, "the log", a.logs.Bytes())
}

// hsmDevice listens on the loopback address for the HSM pre-flight's TCP check and returns it as a Utimaco device.
func hsmDevice(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			_ = conn.Close()
		}
	}()
	return strconv.Itoa(l.Addr().(*net.TCPAddr).Port) + "@127.0.0.1"
}

// collectedSecrets are values of the Secrets a support bundle's collector reads, as the manager lists them in
// supportSecrets: the copies of the Secrets of the Appliance and the Secrets the platform's
// operators write. Each holds characters that change when it is URL-escaped.
func collectedSecrets(t *testing.T) map[string]string {
	t.Helper()
	value := func(what string) string { return what + " p@ss/w+rd&x=1 " + randomText(t, 8) }
	return map[string]string{
		"database password":         value("db"),
		"messaging password":        value("mq"),
		"mail password":             value("smtp"),
		"registry credentials":      value("registry"),
		"ILM database password":     value("ilmdb"),
		"ILM administrator":         value("admin"),
		"ILM OIDC client secret":    value("oidc"),
		"Keycloak administrator":    value("keycloak"),
		"private key of the edge":   value("edgekey"),
		"administrator certificate": value("admincert"),
		"CBOM store secret key":     value("cbomstore"),
		"external CBOM secret key":  value("cbomext"),
		"HSM PIN":                   value("hsmpin"),
		"HSM vendor file":           value("hsmfile"),
	}
}

// seededText holds every secret in every form, one to a line, between words that no scrubber heuristic reads as a
// secret's key, so that only knowing the value removes it.
func seededText(named map[string]string) string {
	var lines []string
	for name, secret := range named {
		for encoding, form := range forms(secret) {
			lines = append(lines, fmt.Sprintf("connected with %s (%s %s) ok", form, name, encoding))
		}
	}
	sort.Strings(lines)
	return strings.Join(lines, "\n") + "\n"
}

// leakyNode answers every read of a Talos node with text.
type leakyNode struct{ text string }

func (n leakyNode) ServiceLogs(context.Context, string, int) ([]byte, error) {
	return []byte(n.text), nil
}
func (n leakyNode) KernelLog(context.Context, int) ([]byte, error) { return []byte(n.text), nil }
func (n leakyNode) ResourcesYAML(context.Context, string, string) ([]byte, error) {
	return []byte(n.text), nil
}
func (n leakyNode) RedactedConfig(context.Context) ([]byte, error) { return []byte(n.text), nil }

// leakyAudit holds entries whose details hold text.
type leakyAudit struct{ entries []audit.Entry }

func (a leakyAudit) Range(from, to time.Time, fn func(audit.Entry) error) error {
	for _, e := range a.entries {
		if !e.Time.Before(from) && e.Time.Before(to) {
			if err := fn(e); err != nil {
				return err
			}
		}
	}
	return nil
}

// leakyKube is a cluster whose pods, events, custom resources and logs all hold text.
func leakyKube(text string, now time.Time) support.KubeSource {
	pod := func(namespace, name string) *corev1.Pod {
		return &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name, CreationTimestamp: metav1.NewTime(now),
				Annotations: map[string]string{"example.com/note": text}},
			Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "app"}}},
			Status: corev1.PodStatus{Phase: corev1.PodRunning, ContainerStatuses: []corev1.ContainerStatus{
				{Name: "app", Ready: true, State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}},
			}},
		}
	}
	event := &corev1.Event{
		ObjectMeta: metav1.ObjectMeta{Namespace: platform.Namespace, Name: "e1"}, Message: text,
		LastTimestamp: metav1.NewTime(now),
	}
	cs := kubefake.NewSimpleClientset(pod("cert-manager", "cm-1"), pod(platform.Namespace, "core-1"), event)
	cs.PrependReactor("get", "pods", func(a clienttesting.Action) (bool, runtime.Object, error) {
		if a.GetSubresource() != "log" {
			return false, nil, nil
		}
		return true, &runtime.Unknown{Raw: []byte(text)}, nil
	})
	listKinds := map[schema.GroupVersionResource]string{}
	for _, r := range []struct{ group, version, resource, kind string }{
		{"otilm.com", "v1alpha1", "platforms", "Platform"}, {"otilm.com", "v1alpha1", "connectors", "Connector"},
		{"postgresql.cnpg.io", "v1", "clusters", "Cluster"}, {"postgresql.cnpg.io", "v1", "poolers", "Pooler"},
		{"cert-manager.io", "v1", "certificates", "Certificate"}, {"traefik.io", "v1alpha1", "ingressroutes", "IngressRoute"},
		{"traefik.io", "v1alpha1", "tlsoptions", "TLSOption"},
	} {
		listKinds[schema.GroupVersionResource{Group: r.group, Version: r.version, Resource: r.resource}] = r.kind + "List"
	}
	platformObject := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "otilm.com/v1alpha1", "kind": "Platform",
		"metadata": map[string]any{"name": "ilm", "namespace": platform.Namespace},
		"spec":     map[string]any{"note": text},
	}}
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), listKinds, platformObject)
	scheme := runtime.NewScheme()
	_ = metav1.AddMetaToScheme(scheme)
	return support.KubeSource{Kube: cs, Dynamic: dyn, Metadata: metadatafake.NewSimpleMetadataClient(scheme)}
}

// collectBundle collects a bundle over fakes that hold every one of named in every form everywhere a bundle reads,
// with the ILM logs, and returns the content of its files by name. The collector knows the values of known only.
func collectBundle(t *testing.T, named, known map[string]string) map[string][]byte {
	t.Helper()
	text := seededText(named)
	now := time.Now()
	var values [][]byte
	for _, v := range known {
		values = append(values, []byte(v))
	}
	node := leakyNode{text: text}
	c := support.NewCollector(support.CollectorDeps{
		Dir:  t.TempDir(),
		Now:  func() time.Time { return now },
		Log:  slog.New(slog.NewTextHandler(io.Discard, nil)),
		Name: func(context.Context) (string, error) { return "ilm", nil },
		Appliance: func(context.Context) (*v1alpha1.Appliance, error) {
			return &v1alpha1.Appliance{Spec: v1alpha1.ApplianceSpec{Cluster: v1alpha1.ClusterSpec{
				Nodes: []v1alpha1.ClusterNode{{HostName: nodeHostName}},
			}}}, nil
		},
		// A failed read of a version quotes what the node answered, which the manifest records as an error.
		Versions: func(context.Context) (map[string]string, error) {
			return map[string]string{"appliance": "0.1.0"}, fmt.Errorf("reach the Talos API: %s", text)
		},
		Known: func(context.Context) ([][]byte, error) { return values, nil },
		Kube:  func(context.Context) (support.KubeSource, error) { return leakyKube(text, now), nil },
		Talos: func(context.Context) ([]string, func(string) talos.Diagnostics, error) {
			return []string{nodeHostName}, func(string) talos.Diagnostics { return node }, nil
		},
		Audit: leakyAudit{entries: []audit.Entry{
			{Time: now.Add(-time.Hour), User: user, Action: "sign-in", Result: "success", Paths: []string{text}, Details: map[string]string{"note": text}},
		}},
	})
	if err := c.Start(context.Background(), support.Options{Window: "24h", IncludeILMLogs: true}); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(30 * time.Second)
	for c.Status().State == support.StateRunning {
		if time.Now().After(deadline) {
			t.Fatal("the bundle was not collected in time")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if st := c.Status(); st.State != support.StateReady {
		t.Fatalf("the bundle is %s: %s", st.State, st.Error)
	}
	f, _, _, err := c.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	gz, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	files := map[string][]byte{}
	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return files
		}
		if err != nil {
			t.Fatal(err)
		}
		if files[hdr.Name], err = io.ReadAll(tr); err != nil {
			t.Fatal(err)
		}
	}
}

func TestSupportBundleLeaksNothing(t *testing.T) {
	named := collectedSecrets(t)
	files := collectBundle(t, named, named)
	for _, part := range []string{"/kubernetes/ilm/pods.json", "/kubernetes/ilm/platforms.json", "/kubernetes/ilm/events.json",
		"/logs/ilm/core-1/app.log", "/talos/" + nodeHostName + "/machineconfig.yaml", "/talos/" + nodeHostName + "/etcd.log",
		"/audit/appliance-audit.jsonl", "/manifest.json"} {
		if !hasFile(files, part) {
			t.Errorf("the bundle holds no %s; it holds %v", part, fileNames(files))
		}
	}
	for name, body := range files {
		for _, found := range leaksOf(body, named) {
			t.Errorf("%s holds the %s", name, found)
		}
	}
}

// TestSupportBundleLeakScanSeesTheSeededValues collects a bundle whose collector knows none of the secrets: every one
// of them must then be in the bundle, which shows that the scan of the other test reads what it is meant to read.
func TestSupportBundleLeakScanSeesTheSeededValues(t *testing.T) {
	named := collectedSecrets(t)
	files := collectBundle(t, named, nil)
	var all []byte
	for _, body := range files {
		all = append(all, body...)
	}
	for name, secret := range named {
		for encoding, form := range forms(secret) {
			if !bytes.Contains(all, []byte(form)) {
				t.Errorf("a bundle that does not know the %s does not hold it as %s", name, encoding)
			}
		}
	}
}

func hasFile(files map[string][]byte, suffix string) bool {
	for name := range files {
		if strings.HasSuffix(name, suffix) {
			return true
		}
	}
	return false
}

func fileNames(files map[string][]byte) []string {
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// jsonEscaped returns s as the content of a JSON string, as an encoder that escapes <, > and & writes it.
func jsonEscaped(s string) string {
	b, _ := json.Marshal(s) // a string always encodes
	return string(b[1 : len(b)-1])
}
