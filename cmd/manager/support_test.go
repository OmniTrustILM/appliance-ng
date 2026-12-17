package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	authenticationv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
	clienttesting "k8s.io/client-go/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"
	clientfake "sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/OmniTrustILM/appliance-ng/api/v1alpha1"
	"github.com/OmniTrustILM/appliance-ng/internal/cbom"
	"github.com/OmniTrustILM/appliance-ng/internal/hsm"
	"github.com/OmniTrustILM/appliance-ng/internal/manager"
	"github.com/OmniTrustILM/appliance-ng/internal/platform"
	"github.com/OmniTrustILM/appliance-ng/internal/release"
	"github.com/OmniTrustILM/appliance-ng/internal/talos"
)

func secret(namespace, name string, data map[string][]byte) *corev1.Secret {
	return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name}, Data: data}
}

func TestKnownSecretsReadsOnlyTheListedSecrets(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := v1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	c := clientfake.NewClientBuilder().WithScheme(scheme).WithObjects(
		secret(platform.Namespace, "appliance-mail", map[string][]byte{"password": []byte("mail-secret")}),
		secret(platform.Namespace, platform.AdminPasswordSecret, map[string][]byte{"password": []byte("admin-secret")}),
		secret(platform.Namespace, "unlisted", map[string][]byte{"password": []byte("unlisted-secret")}),
		secret("appliance-system", "appliance-users", map[string][]byte{"hash": []byte("users-secret")}),
	).Build()
	got, err := knownSecrets(context.Background(), c, discardLog)
	if err != nil {
		t.Fatal(err)
	}
	var values []string
	for _, v := range got {
		values = append(values, string(v))
	}
	slices.Sort(values)
	if want := []string{"admin-secret", "mail-secret"}; !slices.Equal(values, want) {
		t.Errorf("known values %v, want %v", values, want)
	}
}

type failingReader struct{ client.Reader }

func (failingReader) Get(context.Context, client.ObjectKey, client.Object, ...client.GetOption) error {
	return errors.New("api down")
}

func TestKnownSecretsFailsWhenASecretCannotBeRead(t *testing.T) {
	if _, err := knownSecrets(context.Background(), failingReader{}, discardLog); err == nil {
		t.Error("a Secret that cannot be read was skipped, which would leave its value in the bundle")
	}
}

func TestSupportKubeRequestsATokenPerBundle(t *testing.T) {
	cs := fake.NewSimpleClientset()
	var requests []authenticationv1.TokenRequest
	cs.PrependReactor("create", "serviceaccounts", func(a clienttesting.Action) (bool, runtime.Object, error) {
		create, ok := a.(clienttesting.CreateAction)
		if !ok || a.GetSubresource() != "token" || a.GetNamespace() != "appliance-access" {
			return false, nil, nil
		}
		tr := create.GetObject().(*authenticationv1.TokenRequest)
		requests = append(requests, *tr)
		return true, &authenticationv1.TokenRequest{Status: authenticationv1.TokenRequestStatus{Token: "view-token"}}, nil
	})
	kube := supportKube(&rest.Config{Host: "https://127.0.0.1:6443"}, cs)
	for range 2 {
		src, err := kube(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if src.Kube == nil || src.Dynamic == nil || src.Metadata == nil {
			t.Errorf("source %+v, want the typed, dynamic and metadata clients", src)
		}
	}
	if len(requests) != 2 {
		t.Fatalf("%d token requests, want one per bundle", len(requests))
	}
	if got := requests[0].Spec.ExpirationSeconds; got == nil || *got != 3600 {
		t.Errorf("token lifetime %v, want 3600 seconds", got)
	}
	if got := cs.Actions()[0].(clienttesting.CreateAction).GetSubresource(); got != "token" {
		t.Errorf("subresource %q", got)
	}
}

func TestSupportKubeFailsWithoutAToken(t *testing.T) {
	cs := fake.NewSimpleClientset()
	cs.PrependReactor("create", "serviceaccounts", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("forbidden")
	})
	if _, err := supportKube(&rest.Config{Host: "https://127.0.0.1:6443"}, cs)(context.Background()); err == nil {
		t.Error("a bundle got a Kubernetes source without a token")
	}
}

func TestSupportTalosNeedsNodes(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := v1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	empty := clientfake.NewClientBuilder().WithScheme(scheme).WithObjects(&v1alpha1.Appliance{ObjectMeta: metav1.ObjectMeta{Name: v1alpha1.ApplianceName}}).Build()
	nodes := func(context.Context) (talos.Cluster, error) { return struct{ talos.Cluster }{}, nil }
	if _, _, err := supportTalos(nodes, empty, discardLog)(context.Background()); err == nil {
		t.Error("no error for an Appliance without nodes")
	}
	down := func(context.Context) (talos.Cluster, error) { return nil, errors.New("unreachable") }
	if _, _, err := supportTalos(down, empty, discardLog)(context.Background()); err == nil {
		t.Error("no error while the Talos API cannot be reached")
	}
	withNode := clientfake.NewClientBuilder().WithScheme(scheme).WithObjects(&v1alpha1.Appliance{
		ObjectMeta: metav1.ObjectMeta{Name: v1alpha1.ApplianceName},
		Spec:       v1alpha1.ApplianceSpec{Cluster: v1alpha1.ClusterSpec{Nodes: []v1alpha1.ClusterNode{{HostName: "ilm-1"}, {HostName: "ilm-2"}}}},
	}).Build()
	got, diag, err := supportTalos(nodes, withNode, discardLog)(context.Background())
	if err != nil || !slices.Equal(got, []string{"ilm-1", "ilm-2"}) || diag == nil {
		t.Errorf("nodes %v, diagnostics set %t, error %v", got, diag != nil, err)
	}
}

func TestSupportVersionsKeepsWhatItKnowsWhenTalosFails(t *testing.T) {
	rel := &release.Manifest{Version: "1.2.3"}
	down := func(context.Context) (talos.Node, error) { return nil, errors.New("unreachable") }
	got, err := supportVersions(down, rel)(context.Background())
	if err == nil || got["release"] != "1.2.3" || got["appliance"] != version {
		t.Errorf("versions %v, error %v, want the release and manager versions and the error", got, err)
	}
}

func TestKnownSecretsKeepsHostAndUserNames(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := v1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	c := clientfake.NewClientBuilder().WithScheme(scheme).WithObjects(
		secret(platform.Namespace, platform.DatabaseSecret, map[string][]byte{
			"host":     []byte("ilm-db-rw"),
			"username": []byte("ilm-user"),
			"dbname":   []byte("ilm-database"),
			"password": []byte("db-password"),
			"uri":      []byte("postgresql://ilm-user:db-password@ilm-db-rw:5432/ilm-database"),
		}),
		secret(platform.Namespace, platform.EdgeCASecret, map[string][]byte{
			"tls.crt": []byte("public-certificate"),
			"ca.crt":  []byte("public-ca-certificate"),
			"tls.key": []byte("private-key-bytes"),
		}),
	).Build()
	got, err := knownSecrets(context.Background(), c, discardLog)
	if err != nil {
		t.Fatal(err)
	}
	var values []string
	for _, v := range got {
		values = append(values, string(v))
	}
	slices.Sort(values)
	want := []string{"db-password", "postgresql://ilm-user:db-password@ilm-db-rw:5432/ilm-database", "private-key-bytes"}
	if !slices.Equal(values, want) {
		t.Errorf("known values %v, want %v", values, want)
	}
}

func TestSupportTalosFailsWithoutTheAppliance(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := v1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	missing := clientfake.NewClientBuilder().WithScheme(scheme).Build()
	nodes := func(context.Context) (talos.Cluster, error) { return struct{ talos.Cluster }{}, nil }
	if _, _, err := supportTalos(nodes, missing, discardLog)(context.Background()); err == nil {
		t.Error("no error while the Appliance cannot be read")
	}
}

type versionsNode struct {
	talos.Node
	err error
}

func (n versionsNode) Versions(context.Context) (string, string, error) {
	return "v1.11.0", "1.34.0", n.err
}

func TestSupportVersionsRecordsTheNodeVersions(t *testing.T) {
	rel := &release.Manifest{Version: "1.2.3"}
	up := func(context.Context) (talos.Node, error) { return versionsNode{}, nil }
	got, err := supportVersions(up, rel)(context.Background())
	if err != nil || got["talos"] != "v1.11.0" || got["kubernetes"] != "1.34.0" {
		t.Errorf("versions %v, error %v, want the Talos and Kubernetes versions", got, err)
	}
	failing := func(context.Context) (talos.Node, error) { return versionsNode{err: errors.New("timeout")}, nil }
	got, err = supportVersions(failing, rel)(context.Background())
	if err == nil || got["release"] != "1.2.3" || got["talos"] != "" {
		t.Errorf("versions %v, error %v, want the release version and the error", got, err)
	}
}

func TestSupportKubeFailsWithAnUnusableConfig(t *testing.T) {
	cs := fake.NewSimpleClientset()
	cs.PrependReactor("create", "serviceaccounts", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, &authenticationv1.TokenRequest{Status: authenticationv1.TokenRequestStatus{Token: "view-token"}}, nil
	})
	cfg := &rest.Config{Host: "https://127.0.0.1:6443", TLSClientConfig: rest.TLSClientConfig{CAFile: t.TempDir() + "/missing-ca.crt"}}
	if _, err := supportKube(cfg, cs)(context.Background()); err == nil {
		t.Error("a bundle got a Kubernetes source from a config whose CA cannot be read")
	}
}

func TestKnownSecretsReadsTheOperatorsMessagingAndProvisioningSecrets(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := v1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	c := clientfake.NewClientBuilder().WithScheme(scheme).WithObjects(
		secret(platform.Namespace, "messaging-secret", map[string][]byte{"password": []byte("broker-password")}),
		secret(platform.Namespace, "provisioning-secret", map[string][]byte{"provisioningApiKey": []byte("provisioning-key")}),
	).Build()
	got, err := knownSecrets(context.Background(), c, discardLog)
	if err != nil {
		t.Fatal(err)
	}
	var values []string
	for _, v := range got {
		values = append(values, string(v))
	}
	slices.Sort(values)
	if want := []string{"broker-password", "provisioning-key"}; !slices.Equal(values, want) {
		t.Errorf("known values %v, want %v", values, want)
	}
}

func TestKnownSecretsReadsEveryRegistryCredential(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := v1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	auth := base64.StdEncoding.EncodeToString([]byte("robot:auth-password"))
	config := `{"auths":{"registry.example.com":{"username":"robot","password":"registry-password","auth":"` + auth + `"},` +
		`"other.example.com":{"auth":"not base64!"}}}`
	c := clientfake.NewClientBuilder().WithScheme(scheme).WithObjects(
		secret(platform.Namespace, manager.PullSecretName, map[string][]byte{corev1.DockerConfigJsonKey: []byte(config)}),
	).Build()
	got, err := knownSecrets(context.Background(), c, discardLog)
	if err != nil {
		t.Fatal(err)
	}
	var values []string
	for _, v := range got {
		values = append(values, string(v))
	}
	for _, want := range []string{config, "registry-password", auth, "auth-password", "not base64!"} {
		if !slices.Contains(values, want) {
			t.Errorf("known values %q, want %q among them", values, want)
		}
	}
	if slices.Contains(values, "robot") {
		t.Errorf("known values %q hold the registry user name", values)
	}
}

func TestRegistryCredentialsOfAnUnreadableConfig(t *testing.T) {
	if got := registryCredentials([]byte("not json")); got != nil {
		t.Errorf("registryCredentials of an unreadable config = %q, want none", got)
	}
}

type diagnosticsCluster struct {
	talos.Cluster
	asked []string
}

func (c *diagnosticsCluster) Diagnostics(name string) talos.Diagnostics {
	c.asked = append(c.asked, name)
	return nil
}

func TestSupportTalosReachesNodesByTheirKubernetesName(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := v1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	c := clientfake.NewClientBuilder().WithScheme(scheme).WithObjects(&v1alpha1.Appliance{
		ObjectMeta: metav1.ObjectMeta{Name: v1alpha1.ApplianceName},
		Spec: v1alpha1.ApplianceSpec{Cluster: v1alpha1.ClusterSpec{Nodes: []v1alpha1.ClusterNode{
			{HostName: "ilm.example.com"}, {HostName: "ilm2.example.com"},
		}}},
	}, &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "ilm"}}).Build()
	cluster := &diagnosticsCluster{}
	nodes := func(context.Context) (talos.Cluster, error) { return cluster, nil }
	got, diag, err := supportTalos(nodes, c, discardLog)(context.Background())
	if err != nil || !slices.Equal(got, []string{"ilm.example.com", "ilm2.example.com"}) {
		t.Fatalf("nodes %v, error %v, want the host names of the Appliance", got, err)
	}
	diag("ilm.example.com")
	diag("ilm2.example.com")
	if want := []string{"ilm", "ilm2.example.com"}; !slices.Equal(cluster.asked, want) {
		t.Errorf("diagnostics asked for %v, want %v", cluster.asked, want)
	}
}

type stalledVersionsNode struct{ talos.Node }

func (stalledVersionsNode) Versions(ctx context.Context) (string, string, error) {
	<-ctx.Done()
	return "", "", ctx.Err()
}

func TestSupportVersionsGivesUpOnANodeThatStalls(t *testing.T) {
	saved := supportVersionsTimeout
	supportVersionsTimeout = 10 * time.Millisecond
	t.Cleanup(func() { supportVersionsTimeout = saved })
	stalled := func(context.Context) (talos.Node, error) { return stalledVersionsNode{}, nil }
	got, err := supportVersions(stalled, &release.Manifest{Version: "1.2.3"})(context.Background())
	if err == nil || got["release"] != "1.2.3" {
		t.Errorf("versions %v, error %v, want the release version and the error", got, err)
	}
}

func TestSupportTalosReachesNodesByHostNameWhenTheKubernetesNodesCannotBeListed(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := v1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	c := clientfake.NewClientBuilder().WithScheme(scheme).WithObjects(&v1alpha1.Appliance{
		ObjectMeta: metav1.ObjectMeta{Name: v1alpha1.ApplianceName},
		Spec:       v1alpha1.ApplianceSpec{Cluster: v1alpha1.ClusterSpec{Nodes: []v1alpha1.ClusterNode{{HostName: "ilm.example.com"}}}},
	}).Build()
	cluster := &diagnosticsCluster{}
	nodes := func(context.Context) (talos.Cluster, error) { return cluster, nil }
	got, diag, err := supportTalos(nodes, c, discardLog)(context.Background())
	if err != nil || !slices.Equal(got, []string{"ilm.example.com"}) {
		t.Fatalf("nodes %v, error %v, want the host names of the Appliance", got, err)
	}
	diag("ilm.example.com")
	if !slices.Equal(cluster.asked, []string{"ilm.example.com"}) {
		t.Errorf("diagnostics asked for %v, want the host name", cluster.asked)
	}
}

var discardLog = slog.New(slog.DiscardHandler)

func TestKnownSecretsReadsTheCBOMStoreCredentials(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := v1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	c := clientfake.NewClientBuilder().WithScheme(scheme).WithObjects(
		secret(cbom.Namespace, cbom.StoreSecret, map[string][]byte{cbom.SecretKeyKey: []byte("store-secret-key")}),
		secret(cbom.Namespace, cbom.ExternalSecret, map[string][]byte{cbom.SecretKeyKey: []byte("external-secret-key")}),
	).Build()
	got, err := knownSecrets(context.Background(), c, discardLog)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"store-secret-key", "external-secret-key"} {
		if !slices.ContainsFunc(got, func(v []byte) bool { return string(v) == want }) {
			t.Errorf("known values %q lack %q", got, want)
		}
	}
}

func TestKnownSecretsReadsTheHSMSecretsOfTheAppliance(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := v1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	large := bytes.Repeat([]byte("L"), maxKnownSecretBytes+1)
	c := clientfake.NewClientBuilder().WithScheme(scheme).WithObjects(
		&v1alpha1.Appliance{ObjectMeta: metav1.ObjectMeta{Name: v1alpha1.ApplianceName}, Spec: v1alpha1.ApplianceSpec{
			Hsm: []v1alpha1.HsmProfile{{Name: "a", SecretRef: "hsm-a-pin", FilesRef: "hsm-a-files"}, {Name: "b", SecretRef: "missing"}},
		}},
		secret(hsm.Namespace, "hsm-a-pin", map[string][]byte{hsm.PINKey: []byte("hsm-pin-123")}),
		secret(hsm.Namespace, "hsm-a-files", map[string][]byte{"cs_pkcs11_R3.cfg": []byte("vendor-file"), "big.bin": large}),
	).Build()
	var logs bytes.Buffer
	got, err := knownSecrets(context.Background(), c, slog.New(slog.NewTextHandler(&logs, nil)))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"hsm-pin-123", "vendor-file"} {
		if !slices.ContainsFunc(got, func(v []byte) bool { return string(v) == want }) {
			t.Errorf("known values lack %q", want)
		}
	}
	if slices.ContainsFunc(got, func(v []byte) bool { return len(v) > maxKnownSecretBytes }) {
		t.Error("a value over the limit was registered")
	}
	if !strings.Contains(logs.String(), "big.bin") || strings.Contains(logs.String(), "LLLL") {
		t.Errorf("the skipped value is not logged by name only: %s", logs.String())
	}
}

func TestKnownSecretsReadsTheCredentialsTheExternalServicesName(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := v1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	c := clientfake.NewClientBuilder().WithScheme(scheme).WithObjects(
		&v1alpha1.Appliance{ObjectMeta: metav1.ObjectMeta{Name: v1alpha1.ApplianceName}, Spec: v1alpha1.ApplianceSpec{
			Platform: &v1alpha1.PlatformSpec{
				Database:  &v1alpha1.ExternalDatabase{CredentialsRef: "db-elsewhere"},
				Messaging: &v1alpha1.ExternalMessaging{CredentialsRef: "missing"},
				Identity:  &v1alpha1.ExternalIdentity{CredentialsRef: "idp-elsewhere"},
			},
		}},
		secret(manager.SystemNamespace, "db-elsewhere", map[string][]byte{
			v1alpha1.CredentialsUsernameKey: []byte("db-user"), v1alpha1.CredentialsPasswordKey: []byte("db-password-1"),
		}),
		secret(manager.SystemNamespace, "idp-elsewhere", map[string][]byte{
			v1alpha1.CredentialsClientIDKey: []byte("console"), v1alpha1.CredentialsClientSecretKey: []byte("idp-client-secret-1"),
		}),
	).Build()
	got, err := knownSecrets(context.Background(), c, discardLog)
	if err != nil {
		t.Fatal(err)
	}
	var values []string
	for _, v := range got {
		values = append(values, string(v))
	}
	slices.Sort(values)
	if want := []string{"db-password-1", "idp-client-secret-1"}; !slices.Equal(values, want) {
		t.Errorf("known values %v, want %v", values, want)
	}
}
