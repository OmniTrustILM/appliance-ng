package api

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	otilm "github.com/OmniTrustILM/operator/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes"
	kubefake "k8s.io/client-go/kubernetes/fake"
	metadatafake "k8s.io/client-go/metadata/fake"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	"github.com/OmniTrustILM/appliance-ng/api/v1alpha1"
	"github.com/OmniTrustILM/appliance-ng/internal/backup"
	"github.com/OmniTrustILM/appliance-ng/internal/diagnostics"
	"github.com/OmniTrustILM/appliance-ng/internal/ilmclient"
	"github.com/OmniTrustILM/appliance-ng/internal/platform"
	"github.com/OmniTrustILM/appliance-ng/internal/support"
)

const (
	pathDeployment = "/appliance/api/v1/deployment"
	pathComponents = pathDeployment + "/components/"
	testConnector  = "ejbca-ng-connector"
	testPod        = testConnector + "-7f9c"
)

var (
	clusterCRDOnce sync.Once
	errClusterCRD  error
)

// installClusterCRD installs a CRD of CNPG's Cluster, from which the map reads the managed database's instances.
func installClusterCRD(t *testing.T) {
	t.Helper()
	clusterCRDOnce.Do(func() {
		crd := &apiextensionsv1.CustomResourceDefinition{
			ObjectMeta: metav1.ObjectMeta{Name: "clusters.postgresql.cnpg.io"},
			Spec: apiextensionsv1.CustomResourceDefinitionSpec{
				Group: "postgresql.cnpg.io",
				Scope: apiextensionsv1.NamespaceScoped,
				Names: apiextensionsv1.CustomResourceDefinitionNames{Plural: "clusters", Singular: "cluster", Kind: "Cluster", ListKind: "ClusterList"},
				Versions: []apiextensionsv1.CustomResourceDefinitionVersion{{Name: "v1", Served: true, Storage: true,
					Schema: &apiextensionsv1.CustomResourceValidation{OpenAPIV3Schema: &apiextensionsv1.JSONSchemaProps{
						Type: "object", XPreserveUnknownFields: ptr(true)}}}},
			},
		}
		_, errClusterCRD = envtest.InstallCRDs(testConfig, envtest.CRDInstallOptions{CRDs: []*apiextensionsv1.CustomResourceDefinition{crd}})
	})
	if errClusterCRD != nil {
		t.Fatal(errClusterCRD)
	}
}

// supportSource is a view-only identity that reads the typed objects, the Connectors and the metadata of meta.
func supportSource(typed []runtime.Object, connectors []runtime.Object, meta ...runtime.Object) support.KubeSource {
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{connectorResource: "ConnectorList"}, connectors...)
	scheme := runtime.NewScheme()
	_ = metav1.AddMetaToScheme(scheme)
	return support.KubeSource{Kube: kubefake.NewClientset(typed...), Dynamic: dyn, Metadata: metadatafake.NewSimpleMetadataClient(scheme, meta...)}
}

// withDiagnostics makes the server read the details of components from src, scrub them of known and read logs with
// a fake that records each read.
func (h *harness) withDiagnostics(src support.KubeSource, known ...string) *[]diagnostics.LogRequest {
	known64 := make([][]byte, len(known))
	for i, k := range known {
		known64[i] = []byte(k)
	}
	knownFn := func(context.Context) ([][]byte, error) { return known64, nil }
	h.srv.deps.SupportKube = func(context.Context) (support.KubeSource, error) { return src, nil }
	h.srv.deps.Known = knownFn
	calls := &[]diagnostics.LogRequest{}
	h.srv.readLog = func(_ context.Context, _ kubernetes.Interface, req diagnostics.LogRequest, _ *support.Scrubber) (diagnostics.Log, error) {
		*calls = append(*calls, req)
		return diagnostics.Log{Pod: req.Pod, Container: req.Container, Previous: req.Previous, Lines: []string{"started"}}, nil
	}
	return calls
}

// connectorPod is a pod of the connector id whose container crash-loops after it was scheduled and its image pulled.
func connectorPod(id, name string, uid types.UID, now time.Time) *corev1.Pod {
	started := metav1.NewTime(now.Add(-20 * time.Minute))
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: platform.Namespace, UID: uid, Labels: diagnostics.WorkloadsOf(id)[0].Selector,
			OwnerReferences: []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "ReplicaSet", Name: id + "-rs", UID: uid + "-rs"}}},
		Spec: corev1.PodSpec{NodeName: "node-2", Containers: []corev1.Container{{Name: "connector", Env: []corev1.EnvVar{{Name: "PASSWORD", Value: "env-only-value"}}}}},
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
			Conditions: []corev1.PodCondition{
				{Type: corev1.PodScheduled, Status: corev1.ConditionTrue, LastTransitionTime: metav1.NewTime(now.Add(-30 * time.Minute))},
				{Type: corev1.PodReady, Status: corev1.ConditionFalse, LastTransitionTime: started},
			},
			ContainerStatuses: []corev1.ContainerStatus{{
				Name: "connector", ImageID: "registry.example.com/c@sha256:1", RestartCount: 4,
				State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}},
				LastTerminationState: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{
					Reason: "Error", ExitCode: 3, StartedAt: started, FinishedAt: metav1.NewTime(now.Add(-2 * time.Minute))}},
			}},
		},
	}
}

func event(name string, uid types.UID, reason, message string, count int32, at time.Time) *corev1.Event {
	return &corev1.Event{
		ObjectMeta:     metav1.ObjectMeta{Name: name, Namespace: platform.Namespace},
		InvolvedObject: corev1.ObjectReference{UID: uid},
		Type:           corev1.EventTypeWarning, Reason: reason, Message: message, Count: count, LastTimestamp: metav1.NewTime(at),
	}
}

// connectorResourceOf is the Connector resource of the connector id with the given status, as the dynamic client
// serves it.
func connectorResourceOf(t *testing.T, id, namespace string, status otilm.ConnectorStatus) *unstructured.Unstructured {
	t.Helper()
	c := &otilm.Connector{
		TypeMeta:   metav1.TypeMeta{APIVersion: otilm.GroupVersion.String(), Kind: "Connector"},
		ObjectMeta: metav1.ObjectMeta{Name: id, Namespace: namespace, UID: types.UID(id + "-connector")},
		Status:     status,
	}
	obj, err := runtime.DefaultUnstructuredConverter.ToUnstructured(c)
	if err != nil {
		t.Fatal(err)
	}
	return &unstructured.Unstructured{Object: obj}
}

func deploymentMeta(namespace, name string, uid types.UID) *metav1.PartialObjectMetadata {
	return &metav1.PartialObjectMetadata{
		TypeMeta:   metav1.TypeMeta{APIVersion: "apps/v1", Kind: "Deployment"},
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name, UID: uid},
	}
}

func getDeployment(t *testing.T, h *harness, s *session) Deployment {
	t.Helper()
	rec := h.request(http.MethodGet, pathDeployment, nil, s)
	wantStatus(t, rec, http.StatusOK)
	var out Deployment
	decode(t, rec, &out)
	return out
}

func getComponent(t *testing.T, h *harness, s *session, id string) ComponentDetails {
	t.Helper()
	rec := h.request(http.MethodGet, pathComponents+id, nil, s)
	wantStatus(t, rec, http.StatusOK)
	var out ComponentDetails
	decode(t, rec, &out)
	return out
}

func nodeOf(t *testing.T, d Deployment, id string) DeploymentNode {
	t.Helper()
	for _, n := range d.Nodes {
		if n.Id == id {
			return n
		}
	}
	t.Fatalf("no node %s in %+v", id, d.Nodes)
	return DeploymentNode{}
}

func setConnectorStates(t *testing.T, states ...v1alpha1.ConnectorState) {
	t.Helper()
	a := getAppliance(t)
	a.Status.Connectors = states
	if err := testClient.Status().Update(context.Background(), a); err != nil {
		t.Fatal(err)
	}
}

func TestDeploymentMapsAManagedPlatform(t *testing.T) {
	installClusterCRD(t)
	h := newHarness(t)
	s := h.signIn()
	installedAppliance(t, testConnector)
	setConnectorStates(t, v1alpha1.ConnectorState{Name: testConnector, State: "failed", Problem: "the connector keeps stopping"})

	rec := h.request(http.MethodGet, pathDeployment, nil, s)
	wantStatus(t, rec, http.StatusOK)
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("Cache-Control = %q", got)
	}
	var d Deployment
	decode(t, rec, &d)
	if n := nodeOf(t, d, diagnostics.NodePostgreSQL); n.External || n.State != ComponentStateWaiting || n.Kind != NodeService {
		t.Errorf("postgresql = %+v, want a waiting managed service", n)
	}
	if n := nodeOf(t, d, testConnector); n.State != ComponentStateFailed || n.Problem == nil || *n.Problem != "the connector keeps stopping" || n.DisplayName != "EJBCA NG Connector" {
		t.Errorf("connector = %+v", n)
	}
	if n := nodeOf(t, d, diagnostics.RowPgBouncer); n.Group == nil || *n.Group != GroupIlm {
		t.Errorf("pgbouncer = %+v, want a row of the ilm box", n)
	}
	rows := map[string]bool{}
	for _, n := range d.Nodes {
		if n.Group != nil {
			rows[n.Id] = true
		}
	}
	for _, e := range d.Edges {
		if rows[e.From] || rows[e.To] {
			t.Errorf("edge %+v names a row", e)
		}
	}
	if !containsEdge(d, diagnostics.NodeKeycloak, diagnostics.NodePostgreSQL) || !containsEdge(d, testConnector, diagnostics.NodeILM) {
		t.Errorf("edges = %+v", d.Edges)
	}
	for _, e := range h.entries() {
		if strings.HasPrefix(e.Action, "component") {
			t.Errorf("the map was audited: %+v", e)
		}
	}
}

func TestDeploymentNodeCountsTheReplicasOfAWorkloadThatExists(t *testing.T) {
	st := diagnostics.State{Node: diagnostics.Node{ID: diagnostics.NodeRabbitMQ}, State: diagnostics.StateDegraded, Ready: 2, Desired: 3}
	if n := deploymentNode(st); n.State != ComponentStateDegraded || n.Ready == nil || *n.Ready != 2 || n.Desired == nil || *n.Desired != 3 {
		t.Errorf("deploymentNode = %+v, want degraded with 2 of 3 ready", n)
	}
	st.Ready, st.Desired = 0, 0
	if n := deploymentNode(st); n.Ready != nil || n.Desired != nil {
		t.Errorf("deploymentNode = %+v, want no count without a workload", n)
	}
}

func containsEdge(d Deployment, from, to string) bool {
	for _, e := range d.Edges {
		if e.From == from && e.To == to {
			return true
		}
	}
	return false
}

// externalPlatform makes the platform of the Appliance use an external database, broker and identity provider, with
// stored credentials.
func externalPlatform(t *testing.T, issuer string) {
	t.Helper()
	installedAppliance(t)
	a := getAppliance(t)
	a.Spec.Platform.Database = &v1alpha1.ExternalDatabase{Host: "db.example.com", Port: 5432, Name: "ilm", CredentialsRef: DatabaseSecretName}
	a.Spec.Platform.Messaging = &v1alpha1.ExternalMessaging{Host: "mq.example.com", Port: 5671, VirtualHost: "/", CredentialsRef: MessagingSecretName}
	a.Spec.Platform.Identity = &v1alpha1.ExternalIdentity{Issuer: issuer, ClientID: "ilm", CredentialsRef: IdentitySecretName}
	if err := testClient.Update(context.Background(), a); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{DatabaseSecretName, MessagingSecretName} {
		secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: SystemNamespace},
			Data: map[string][]byte{v1alpha1.CredentialsUsernameKey: []byte("ilm"), v1alpha1.CredentialsPasswordKey: []byte(name + "-password")}}
		if err := testClient.Create(context.Background(), secret); err != nil {
			t.Fatal(err)
		}
	}
}

// probeCounts fakes the checks of the external services and counts them by service.
type probeCounts struct {
	mu                  sync.Mutex
	database, messaging int
	brokerAnswer        error
}

func (p *probeCounts) counts() (int, int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.database, p.messaging
}

func (h *harness) fakeProbes(t *testing.T) (*probeCounts, string) {
	t.Helper()
	p := &probeCounts{brokerAnswer: errBrokerAuth}
	h.srv.deps.CheckDatabase = func(_ context.Context, db backup.ExternalDatabase, user, password string, _ []byte) error {
		p.mu.Lock()
		defer p.mu.Unlock()
		p.database++
		if db.Host != "db.example.com" || user != "ilm" || password != DatabaseSecretName+"-password" {
			t.Errorf("database checked at %+v as %s", db, user)
		}
		return nil
	}
	h.srv.openBroker = func(_ context.Context, mq v1alpha1.ExternalMessaging, user, password string, _ []byte) error {
		p.mu.Lock()
		defer p.mu.Unlock()
		p.messaging++
		if mq.Host != "mq.example.com" || user != "ilm" || password != MessagingSecretName+"-password" {
			t.Errorf("broker checked at %+v as %s", mq, user)
		}
		return p.brokerAnswer
	}
	idp := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		issuer := "https://" + r.Host + "/realms/ilm"
		_ = json.NewEncoder(w).Encode(map[string]string{"issuer": issuer, "jwks_uri": issuer + "/certs"})
	}))
	t.Cleanup(idp.Close)
	// The checks the map started in the background finish before the identity provider goes away.
	t.Cleanup(h.srv.probes.checks.Wait)
	h.srv.identityClient = func(context.Context, *v1alpha1.Appliance) (*http.Client, error) { return idp.Client(), nil }
	return p, idp.URL + "/realms/ilm"
}

// getDeploymentChecked returns the map once the checks of the external services it started have finished.
func getDeploymentChecked(t *testing.T, h *harness, s *session) Deployment {
	t.Helper()
	getDeployment(t, h, s)
	h.srv.probes.checks.Wait()
	return getDeployment(t, h, s)
}

// The map checks an external service in the background at most once per diagnostics.ProbeCacheFor; opening its panel
// checks it again.
func TestDeploymentProbesExternalServicesOncePerMinute(t *testing.T) {
	h := newHarness(t)
	s := h.signIn()
	probes, issuer := h.fakeProbes(t)
	externalPlatform(t, issuer)

	d := getDeployment(t, h, s)
	for _, id := range []string{diagnostics.NodePostgreSQL, diagnostics.NodeRabbitMQ, diagnostics.NodeKeycloak} {
		if n := nodeOf(t, d, id); !n.External || n.State != ComponentStateWaiting || n.Problem != nil {
			t.Errorf("%s before its first check = %+v, want external and waiting", id, n)
		}
	}
	h.srv.probes.checks.Wait()
	d = getDeployment(t, h, s)
	if n := nodeOf(t, d, diagnostics.NodeKeycloak); n.State != ComponentStateReady {
		t.Errorf("keycloak = %+v, want ready", n)
	}
	if n := nodeOf(t, d, diagnostics.NodeRabbitMQ); n.State != ComponentStateFailed || n.Problem == nil || *n.Problem != "RabbitMQ refused the saved credentials" {
		t.Errorf("rabbitmq = %+v", n)
	}
	if containsEdge(d, diagnostics.NodeKeycloak, diagnostics.NodePostgreSQL) {
		t.Error("an external Keycloak needs the database")
	}
	for _, n := range d.Nodes {
		if n.Id == diagnostics.RowPgBouncer {
			t.Error("PgBouncer is on the map of an external database")
		}
	}

	h.now = h.now.Add(diagnostics.ProbeCacheFor - time.Second)
	getDeploymentChecked(t, h, s)
	if db, mq := probes.counts(); db != 1 || mq != 1 {
		t.Errorf("checked the database %d and the broker %d times within a minute, want once each", db, mq)
	}
	h.now = h.now.Add(time.Second)
	if n := nodeOf(t, getDeploymentChecked(t, h, s), diagnostics.NodeRabbitMQ); n.State != ComponentStateFailed {
		t.Errorf("rabbitmq while checked again = %+v, want the last check", n)
	}
	if db, mq := probes.counts(); db != 2 || mq != 2 {
		t.Errorf("checked the database %d and the broker %d times after a minute, want twice each", db, mq)
	}

	probes.mu.Lock()
	probes.brokerAnswer = nil
	probes.mu.Unlock()
	details := getComponent(t, h, s, diagnostics.NodeRabbitMQ)
	if _, mq := probes.counts(); mq != 3 {
		t.Errorf("opening the panel checked the broker %d times in all, want 3", mq)
	}
	want := ComponentProbe{Host: "mq.example.com:5671", Result: ComponentProbeResultReady, Time: h.now}
	if details.Probe == nil || *details.Probe != want || details.Node.State != ComponentStateReady {
		t.Errorf("probe = %+v, node %+v; want %+v", details.Probe, details.Node, want)
	}
	if len(details.Steps)+len(details.Pods)+len(details.Events) != 0 || details.Ilm != nil {
		t.Errorf("details of an external service = %+v", details)
	}
	if n := nodeOf(t, getDeploymentChecked(t, h, s), diagnostics.NodeRabbitMQ); n.State != ComponentStateReady {
		t.Errorf("the map kept the older check: %+v", n)
	}
	if _, mq := probes.counts(); mq != 3 {
		t.Errorf("the map checked the broker again after the panel did")
	}
	h.srv.deps.CheckDatabase = func(context.Context, backup.ExternalDatabase, string, string, []byte) error {
		return backup.ErrDatabaseUnreachable
	}
	db := getComponent(t, h, s, diagnostics.NodePostgreSQL)
	if db.Probe == nil || db.Probe.Host != "db.example.com:5432" || db.Probe.Reason == nil || *db.Probe.Reason != ComponentProbeReasonUnreachable ||
		db.Node.Problem == nil || *db.Node.Problem != "PostgreSQL cannot be reached" {
		t.Errorf("database details = %+v, %+v", db.Probe, db.Node)
	}
	if kc := getComponent(t, h, s, diagnostics.NodeKeycloak); kc.Probe == nil || kc.Probe.Host != issuer {
		t.Errorf("identity probe = %+v", kc.Probe)
	}
}

// A request that goes away while its service is checked stops waiting; the check finishes and is kept for the map.
func TestDeploymentProbesSurviveACancelledRequest(t *testing.T) {
	h := newHarness(t)
	probes, issuer := h.fakeProbes(t)
	probes.brokerAnswer = nil
	externalPlatform(t, issuer)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	release := make(chan struct{})
	h.srv.deps.CheckDatabase = func(context.Context, backup.ExternalDatabase, string, string, []byte) error {
		cancel()
		<-release
		return nil
	}
	if _, err := h.srv.probe(ctx, diagnostics.NodePostgreSQL); !errors.Is(err, context.Canceled) {
		t.Errorf("probe after the request went away = %v, want it cancelled", err)
	}
	close(release)
	h.srv.probes.checks.Wait()
	if state, reason := h.srv.cachedProbe()(context.Background(), diagnostics.NodePostgreSQL); state != diagnostics.StateReady {
		t.Errorf("the cache kept %s, %q", state, reason)
	}
}

// waitingContext tells, on waiting, that its holder looks at its end.
type waitingContext struct {
	context.Context
	waiting chan struct{}
	once    sync.Once
}

func (c *waitingContext) Done() <-chan struct{} {
	c.once.Do(func() { close(c.waiting) })
	return c.Context.Done()
}

// The map and the details of other components answer with the last checks while a check is slow. The panel of the
// service waits for the check that runs instead of starting another, and stops waiting when its request goes away.
func TestDeploymentDoesNotWaitForASlowCheck(t *testing.T) {
	h := newHarness(t)
	s := h.signIn()
	_, issuer := h.fakeProbes(t)
	externalPlatform(t, issuer)
	h.withDiagnostics(supportSource(nil, nil))
	release, started := make(chan struct{}), make(chan struct{}, 4)
	free := sync.OnceFunc(func() { close(release) })
	t.Cleanup(free)
	h.srv.deps.CheckDatabase = func(context.Context, backup.ExternalDatabase, string, string, []byte) error {
		started <- struct{}{}
		<-release
		return nil
	}
	getDeployment(t, h, s)
	<-started
	if n := nodeOf(t, getDeployment(t, h, s), diagnostics.NodePostgreSQL); n.State != ComponentStateWaiting {
		t.Errorf("postgresql while its first check runs = %+v, want waiting", n)
	}
	if d := getComponent(t, h, s, diagnostics.RowCore); d.Probe != nil {
		t.Errorf("details of a row = %+v", d)
	}
	gone, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := h.srv.probe(gone, diagnostics.NodePostgreSQL); !errors.Is(err, context.Canceled) {
		t.Errorf("a panel whose request went away = %v, want it cancelled", err)
	}
	panel := &waitingContext{Context: context.Background(), waiting: make(chan struct{})}
	result := make(chan probeResult, 1)
	go func() {
		r, _ := h.srv.probe(panel, diagnostics.NodePostgreSQL)
		result <- r
	}()
	<-panel.waiting
	free()
	if r := <-result; !r.ok {
		t.Errorf("the panel got %+v, want the check that ran", r)
	}
	h.srv.probes.checks.Wait()
	if n := nodeOf(t, getDeployment(t, h, s), diagnostics.NodePostgreSQL); n.State != ComponentStateReady {
		t.Errorf("postgresql after its check = %+v, want ready", n)
	}
	if len(started) != 0 {
		t.Errorf("the database was checked %d more times", len(started))
	}
}

// A service whose saved settings stopped being external after the map was built is not checked, and the check of a
// service that panics fails without stopping the manager.
func TestDeploymentProbeOfAServiceNoLongerExternal(t *testing.T) {
	h := newHarness(t)
	_, issuer := h.fakeProbes(t)
	externalPlatform(t, issuer)
	a := getAppliance(t)
	a.Spec.Platform.Identity = nil
	if err := testClient.Update(context.Background(), a); err != nil {
		t.Fatal(err)
	}
	if r, err := h.srv.probe(context.Background(), diagnostics.NodeKeycloak); err != nil || !r.time.IsZero() {
		t.Errorf("probe of a managed Keycloak = %+v, %v; want no check", r, err)
	}
	if state, _ := h.srv.cachedProbe()(context.Background(), diagnostics.NodeKeycloak); state != diagnostics.StateWaiting {
		t.Errorf("map state of a managed Keycloak = %s, want waiting", state)
	}
	h.srv.deps.CheckDatabase = func(context.Context, backup.ExternalDatabase, string, string, []byte) error {
		var db *backup.ExternalDatabase
		return errors.New(db.Name)
	}
	if r, err := h.srv.probe(context.Background(), diagnostics.NodePostgreSQL); err != nil || r.ok || r.time.IsZero() ||
		r.reason != string(DependencyFailed) {
		t.Errorf("probe that panicked = %+v, %v; want failed", r, err)
	}
}

// A check reads the settings and the credentials it uses past the cache, so that both are of the same save.
func TestDeploymentProbeReadsTheSavedSettings(t *testing.T) {
	h := newHarness(t)
	s := h.signIn()
	probes, issuer := h.fakeProbes(t)
	externalPlatform(t, issuer)
	h.srv.deps.Client = interceptor.NewClient(watchingClient(t), interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			err := c.Get(ctx, key, obj, opts...)
			if a, ok := obj.(*v1alpha1.Appliance); ok && err == nil {
				a.Spec.Platform.Database.Host = "old.example.com"
			}
			return err
		},
	})
	d := getComponent(t, h, s, diagnostics.NodePostgreSQL)
	if d.Probe == nil || d.Probe.Host != "db.example.com:5432" {
		t.Errorf("probe = %+v, want the saved host", d.Probe)
	}
	if db, _ := probes.counts(); db != 1 {
		t.Errorf("checked the database %d times", db)
	}
}

// A check uses the credentials Secret and the CA its saved settings name, not the console's own Secrets.
func TestDeploymentProbeReadsTheSecretsTheSettingsName(t *testing.T) {
	h := newHarness(t)
	_, issuer := h.fakeProbes(t)
	externalPlatform(t, issuer)
	for name, data := range map[string]map[string]string{
		"other-database": {v1alpha1.CredentialsUsernameKey: "db-user", v1alpha1.CredentialsPasswordKey: "db-password"},
		"other-broker":   {v1alpha1.CredentialsUsernameKey: "mq-user", v1alpha1.CredentialsPasswordKey: "mq-password"},
		"trusted-cas":    {"database.pem": "database CA", "broker.pem": "broker CA"},
	} {
		secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: SystemNamespace}, StringData: data}
		if err := testClient.Create(context.Background(), secret); err != nil {
			t.Fatal(err)
		}
	}
	a := getAppliance(t)
	a.Spec.Platform.Database.CredentialsRef, a.Spec.Platform.Database.TLSMode = "other-database", v1alpha1.DatabaseTLSVerifyFull
	a.Spec.Platform.Database.CA = &v1alpha1.SecretKeyRef{Name: "trusted-cas", Key: "database.pem"}
	a.Spec.Platform.Messaging.CredentialsRef, a.Spec.Platform.Messaging.TLS = "other-broker", true
	a.Spec.Platform.Messaging.CA = &v1alpha1.SecretKeyRef{Name: "trusted-cas", Key: "broker.pem"}
	if err := testClient.Update(context.Background(), a); err != nil {
		t.Fatal(err)
	}
	var got []string
	h.srv.deps.CheckDatabase = func(_ context.Context, _ backup.ExternalDatabase, user, password string, ca []byte) error {
		got = append(got, user, password, string(ca))
		return nil
	}
	h.srv.openBroker = func(_ context.Context, _ v1alpha1.ExternalMessaging, user, password string, ca []byte) error {
		got = append(got, user, password, string(ca))
		return nil
	}
	for _, id := range []string{diagnostics.NodePostgreSQL, diagnostics.NodeRabbitMQ} {
		if r, err := h.srv.probe(context.Background(), id); err != nil || !r.ok {
			t.Errorf("probe of %s = %+v, %v; want passed", id, r, err)
		}
	}
	want := []string{"db-user", "db-password", "database CA", "mq-user", "mq-password", "broker CA"}
	if !slices.Equal(got, want) {
		t.Errorf("checked with %q, want %q", got, want)
	}
}

func TestDeploymentProbeFailsWithoutTheSavedCA(t *testing.T) {
	h := newHarness(t)
	_, issuer := h.fakeProbes(t)
	externalPlatform(t, issuer)
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "empty-cas", Namespace: SystemNamespace},
		StringData: map[string]string{"broker.pem": ""}}
	if err := testClient.Create(context.Background(), secret); err != nil {
		t.Fatal(err)
	}
	a := getAppliance(t)
	a.Spec.Platform.Messaging.TLS = true
	a.Spec.Platform.Messaging.CA = &v1alpha1.SecretKeyRef{Name: "empty-cas", Key: "broker.pem"}
	if err := testClient.Update(context.Background(), a); err != nil {
		t.Fatal(err)
	}
	dialed := false
	h.srv.openBroker = func(context.Context, v1alpha1.ExternalMessaging, string, string, []byte) error {
		dialed = true
		return nil
	}
	r, err := h.srv.probe(context.Background(), diagnostics.NodeRabbitMQ)
	if err != nil || r.ok || dialed {
		t.Errorf("probe with an empty CA = %+v, %v, dialed %v; want failed without a dial", r, err, dialed)
	}
}

// crashLoopingConnector installs the connector testConnector, crash-looping, and returns the view-only identity that
// reads it: its pod, events of the pod, its ReplicaSet, its Deployment, its Connector and others, and the Connector
// with a registration and a condition.
func crashLoopingConnector(t *testing.T, now time.Time, message string) support.KubeSource {
	t.Helper()
	installedAppliance(t, testConnector)
	setConnectorStates(t, v1alpha1.ConnectorState{Name: testConnector, State: "failed", Problem: "the connector keeps stopping"})
	pod := connectorPod(testConnector, testPod, "pod-1", now)
	other := connectorPod("other-connector", "other-connector-1", "pod-2", now)
	registered := metav1.NewTime(now.Add(-15 * time.Minute))
	conn := connectorResourceOf(t, testConnector, platform.Namespace, otilm.ConnectorStatus{
		Registration: &otilm.RegistrationStatus{UUID: "uuid-1", Status: otilm.RegistrationStatusWaitingForApproval, RegisteredAt: &registered},
		Conditions: []metav1.Condition{{Type: "Healthy", Status: metav1.ConditionFalse, Reason: "Unhealthy", Message: message,
			LastTransitionTime: registered}},
	})
	return supportSource([]runtime.Object{
		pod, other,
		event("backoff-1", "pod-1", "BackOff", "Back-off restarting failed container", 2, now.Add(-5*time.Minute)),
		event("backoff-2", "pod-1", "BackOff", "Back-off restarting failed container", 1, now.Add(-time.Minute)),
		event("rs", "pod-1-rs", "SuccessfulCreate", "Created pod: "+testPod, 1, now.Add(-30*time.Minute)),
		event("deployment", "deployment-1", "ScalingReplicaSet", "Scaled up", 1, now.Add(-31*time.Minute)),
		event("connector", testConnector+"-connector", "Unhealthy", message, 1, now.Add(-3*time.Minute)),
		event("other", "pod-2", "BackOff", "not this one", 1, now.Add(-time.Minute)),
		event("old", "pod-1", "Pulled", "Pulled an hour ago", 1, now.Add(-2*time.Hour)),
	}, []runtime.Object{conn}, deploymentMeta(platform.Namespace, testConnector, "deployment-1"))
}

func TestComponentDetailsOfACrashLoopingConnector(t *testing.T) {
	h := newHarness(t)
	s := h.signIn()
	src := crashLoopingConnector(t, h.now, "readiness failed with password=hunter2-hunter2")
	h.withDiagnostics(src)
	store := diagnostics.NewRegistrations(h.now.Add(-time.Hour))
	store.Listed([]ilmclient.Connector{{UUID: "uuid-1", Status: "waitingForApproval"}}, h.now.Add(-10*time.Minute))
	h.srv.deps.Registrations = store

	rec := h.request(http.MethodGet, pathComponents+testConnector, nil, s)
	wantStatus(t, rec, http.StatusOK)
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("Cache-Control = %q", got)
	}
	var d ComponentDetails
	decode(t, rec, &d)
	if d.Node.Id != testConnector || d.Node.State != ComponentStateFailed || d.Probe != nil {
		t.Errorf("node = %+v, probe %+v", d.Node, d.Probe)
	}
	var steps []string
	for _, st := range d.Steps {
		steps = append(steps, string(st.Name)+"="+string(st.Result))
	}
	if got := strings.Join(steps, " "); got != "scheduled=done imagePulled=done running=failed ready=notReached registered=notReached approved=notReached" {
		t.Errorf("steps = %s", got)
	}
	wantPod := ComponentPod{Name: testPod, Node: "node-2", Phase: "Running", Restarts: 4, Containers: []ComponentContainer{{
		Name: "connector", Restarts: 4, LastTermination: &ComponentTermination{Reason: "Error", ExitCode: 3, Time: h.now.Add(-2 * time.Minute)}}}}
	if len(d.Pods) != 1 || d.PodsTruncated || !podEqual(d.Pods[0], wantPod) {
		t.Errorf("pods = %+v, want %+v", d.Pods, wantPod)
	}
	var events []string
	for _, e := range d.Events {
		events = append(events, e.Reason+"×"+string(rune('0'+e.Count)))
	}
	if got := strings.Join(events, " "); got != "BackOff×3 Unhealthy×1 SuccessfulCreate×1 ScalingReplicaSet×1" || d.EventsTruncated {
		t.Errorf("events = %s", got)
	}
	if d.Ilm == nil || d.Ilm.Status != "waitingForApproval" || d.Ilm.StatusTime == nil || !d.Ilm.StatusTime.Equal(h.now.Add(-10*time.Minute)) ||
		d.Ilm.NoAnswerSince != nil || d.Ilm.Refusal != nil {
		t.Fatalf("ilm = %+v", d.Ilm)
	}
	if c := *d.Ilm.Conditions; len(c) != 1 || c[0].Type != "Healthy" || c[0].Status != ComponentConditionFalse || *c[0].Reason != "Unhealthy" ||
		strings.Contains(*c[0].Message, "hunter2") {
		t.Errorf("conditions = %+v", c)
	}
	for _, leaked := range []string{"hunter2", "env-only-value", "PASSWORD"} {
		if strings.Contains(rec.Body.String(), leaked) {
			t.Errorf("the details hold %q: %s", leaked, rec.Body)
		}
	}
	if e := h.entry(string(AuditEntryActionComponentDetailsView)); e.Result != string(Success) || len(e.Details) != 1 || e.Details["component"] != testConnector || e.User != testUser {
		t.Errorf("audit entry = %+v", e)
	}
}

// ILM's status shows since it last changed, not since the connector was first listed or connected.
func TestComponentDetailsShowWhenTheILMStatusChanged(t *testing.T) {
	h := newHarness(t)
	s := h.signIn()
	h.withDiagnostics(crashLoopingConnector(t, h.now, "unhealthy"))
	store := diagnostics.NewRegistrations(h.now.Add(-time.Hour))
	store.Listed([]ilmclient.Connector{{UUID: "uuid-1", Status: "connected"}}, h.now.Add(-50*time.Minute))
	store.Listed([]ilmclient.Connector{{UUID: "uuid-1", Status: "offline"}}, h.now.Add(-10*time.Minute))
	store.Listed([]ilmclient.Connector{{UUID: "uuid-1", Status: "offline"}}, h.now.Add(-time.Minute))
	h.srv.deps.Registrations = store
	d := getComponent(t, h, s, testConnector)
	if d.Ilm == nil || d.Ilm.Status != "offline" || d.Ilm.StatusTime == nil || !d.Ilm.StatusTime.Equal(h.now.Add(-10*time.Minute)) {
		t.Errorf("ilm = %+v, want offline since ten minutes ago", d.Ilm)
	}
	store.Listed([]ilmclient.Connector{{UUID: "uuid-1", Status: "connected"}}, h.now)
	d = getComponent(t, h, s, testConnector)
	if !d.Ilm.StatusTime.Equal(h.now) {
		t.Errorf("connected again since %v, want %v", d.Ilm.StatusTime, h.now)
	}
}

// Approval is a past fact: a connector ILM approved stays approved while it is offline.
func TestComponentDetailsKeepTheApprovalOfAnOfflineConnector(t *testing.T) {
	h := newHarness(t)
	s := h.signIn()
	installedAppliance(t, testConnector)
	ready := connectorPod(testConnector, testPod, "pod-1", h.now)
	ready.Status.ContainerStatuses[0].State = corev1.ContainerState{Running: &corev1.ContainerStateRunning{StartedAt: metav1.NewTime(h.now.Add(-time.Hour))}}
	ready.Status.Conditions[1].Status = corev1.ConditionTrue
	registered := metav1.NewTime(h.now.Add(-time.Hour))
	conn := connectorResourceOf(t, testConnector, platform.Namespace, otilm.ConnectorStatus{
		Registration: &otilm.RegistrationStatus{UUID: "uuid-1", Status: otilm.RegistrationStatusConnected, RegisteredAt: &registered}})
	h.withDiagnostics(supportSource([]runtime.Object{ready}, []runtime.Object{conn}))
	store := diagnostics.NewRegistrations(h.now.Add(-time.Hour))
	store.Listed([]ilmclient.Connector{{UUID: "uuid-1", Status: "connected"}}, h.now.Add(-50*time.Minute))
	store.Listed([]ilmclient.Connector{{UUID: "uuid-1", Status: "offline"}}, h.now.Add(-10*time.Minute))
	h.srv.deps.Registrations = store

	d := getComponent(t, h, s, testConnector)
	if d.Ilm == nil || d.Ilm.Status != "offline" {
		t.Fatalf("ilm = %+v, want offline", d.Ilm)
	}
	if last := d.Steps[len(d.Steps)-1]; last.Name != "approved" || last.Result != ComponentStepResultDone || last.Time == nil ||
		!last.Time.Equal(h.now.Add(-50*time.Minute)) {
		t.Errorf("approved = %+v, want done fifty minutes ago", last)
	}
}

func podEqual(a, b ComponentPod) bool {
	ja, _ := json.Marshal(a)
	jb, _ := json.Marshal(b)
	return bytes.Equal(ja, jb)
}

// A v1 connector is found in ILM's list by its URL; a refusal shows with the steps stopping at registered.
func TestComponentDetailsOfARefusedV1Connector(t *testing.T) {
	h := newHarness(t)
	s := h.signIn()
	installedAppliance(t, testMailComponent)
	ready := connectorPod(testMailComponent, testMailComponent+"-1", "pod-1", h.now)
	ready.Status.ContainerStatuses[0].State = corev1.ContainerState{Running: &corev1.ContainerStateRunning{StartedAt: metav1.NewTime(h.now.Add(-time.Hour))}}
	ready.Status.Conditions[1].Status = corev1.ConditionTrue
	h.withDiagnostics(supportSource([]runtime.Object{ready}, nil))
	store := diagnostics.NewRegistrations(h.now.Add(-time.Hour))
	entry, _ := catalogueEntry(testRelease, testMailComponent)
	store.Listed([]ilmclient.Connector{{UUID: "u", URL: platform.ConnectorURL(entry), Status: "connected"}}, h.now.Add(-20*time.Minute))
	store.Failed(testMailComponent, &ilmclient.Error{Status: http.StatusUnprocessableEntity, Reason: "invalid",
		Answer: []byte(`{"message":"Connector with the same URL already exists"}`)}, h.now.Add(-5*time.Minute))
	h.srv.deps.Registrations = store

	d := getComponent(t, h, s, testMailComponent)
	want := ComponentRefusal{Time: h.now.Add(-5 * time.Minute), HttpStatus: http.StatusUnprocessableEntity, Reason: "invalid",
		Answer: ptr("Connector with the same URL already exists")}
	if d.Ilm == nil || d.Ilm.Refusal == nil || !refusalEqual(*d.Ilm.Refusal, want) || d.Ilm.Status != "connected" || d.Ilm.Conditions != nil {
		t.Fatalf("ilm = %+v", d.Ilm)
	}
	last := d.Steps[len(d.Steps)-2:]
	if last[0].Result != ComponentStepResultFailed || last[1].Result != ComponentStepResultNotReached {
		t.Errorf("steps = %+v", d.Steps)
	}

	store.Forget(testMailComponent)
	d = getComponent(t, h, s, testMailComponent)
	if last := d.Steps[len(d.Steps)-1]; last.Result != ComponentStepResultDone || last.Time == nil || !last.Time.Equal(h.now.Add(-20*time.Minute)) {
		t.Errorf("approved = %+v", last)
	}
}

func refusalEqual(a, b ComponentRefusal) bool {
	return a.Time.Equal(b.Time) && a.HttpStatus == b.HttpStatus && a.Reason == b.Reason && a.AnswerTruncated == b.AnswerTruncated &&
		(a.Answer == nil) == (b.Answer == nil) && (a.Answer == nil || *a.Answer == *b.Answer)
}

// After a change of manager the store is empty: the panel says since when nothing was recorded, and fails nothing.
func TestComponentDetailsWithAnEmptyStore(t *testing.T) {
	h := newHarness(t)
	s := h.signIn()
	installedAppliance(t, testConnector)
	h.withDiagnostics(supportSource(nil, nil))
	started := h.now.Add(-time.Minute)
	h.srv.deps.Registrations = diagnostics.NewRegistrations(started)

	d := getComponent(t, h, s, testConnector)
	if d.Ilm == nil || d.Ilm.Status != "notListed" || d.Ilm.NoAnswerSince == nil || !d.Ilm.NoAnswerSince.Equal(started) {
		t.Errorf("ilm = %+v", d.Ilm)
	}
	if len(d.Pods) != 0 || len(d.Steps) != 6 || d.Steps[0].Result != ComponentStepResultNotReached {
		t.Errorf("details without pods = %+v", d)
	}
}

// The operator's record that ILM refused a connector it registers fails the registered step.
func TestComponentDetailsOfAConnectorTheOperatorFailedToRegister(t *testing.T) {
	h := newHarness(t)
	s := h.signIn()
	installedAppliance(t, testConnector)
	ready := connectorPod(testConnector, testPod, "pod-1", h.now)
	ready.Status.ContainerStatuses[0].State = corev1.ContainerState{Running: &corev1.ContainerStateRunning{StartedAt: metav1.NewTime(h.now.Add(-time.Hour))}}
	ready.Status.Conditions[1].Status = corev1.ConditionTrue
	conn := connectorResourceOf(t, testConnector, platform.Namespace, otilm.ConnectorStatus{
		Registration: &otilm.RegistrationStatus{Status: otilm.RegistrationStatusFailed}})
	h.withDiagnostics(supportSource([]runtime.Object{ready}, []runtime.Object{conn}))
	h.srv.deps.Registrations = diagnostics.NewRegistrations(h.now.Add(-time.Hour))

	d := getComponent(t, h, s, testConnector)
	last := d.Steps[len(d.Steps)-2:]
	if last[0].Name != ComponentStepNameRegistered || last[0].Result != ComponentStepResultFailed || last[1].Result != ComponentStepResultNotReached {
		t.Errorf("steps = %+v", d.Steps)
	}
}

func TestComponentDetailsOfAnILMRowAndAnHSMConnector(t *testing.T) {
	installClusterCRD(t)
	h := newHarness(t)
	s := h.signIn()
	installedAppliance(t)
	a := getAppliance(t)
	a.Spec.Hsm = []v1alpha1.HsmProfile{{Name: "soft", Kind: "network", Vendor: "softhsm", SecretRef: "hsm-soft-pin"}}
	if err := testClient.Update(context.Background(), a); err != nil {
		t.Fatal(err)
	}
	hsmID := "hsm-" + a.Spec.Hsm[0].Name
	core := connectorPod(diagnostics.RowCore, "core-1", "pod-core", h.now)
	core.Labels = diagnostics.WorkloadsOf(diagnostics.RowCore)[0].Selector
	conn := connectorResourceOf(t, hsmID, diagnostics.WorkloadsOf(hsmID)[0].Namespace, otilm.ConnectorStatus{})
	h.withDiagnostics(supportSource([]runtime.Object{core}, []runtime.Object{conn}))

	row := getComponent(t, h, s, diagnostics.RowCore)
	if row.Ilm != nil || len(row.Steps) != 4 || len(row.Pods) != 1 || row.Node.Group == nil {
		t.Errorf("row details = %+v", row)
	}
	hsm := getComponent(t, h, s, hsmID)
	if hsm.Ilm == nil || hsm.Ilm.Status != "notListed" || hsm.Ilm.NoAnswerSince == nil || len(hsm.Steps) != 6 {
		t.Errorf("HSM connector details = %+v", hsm)
	}
}

func TestComponentNotOnTheMap(t *testing.T) {
	h := newHarness(t)
	s := h.signIn()
	installedAppliance(t, testConnector)
	h.withDiagnostics(supportSource(nil, nil))
	for _, id := range []string{diagnostics.NodeILM, "unknown", "..%2Fsecrets"} {
		wantStatus(t, h.request(http.MethodGet, pathComponents+id, nil, s), http.StatusNotFound)
		wantStatus(t, h.request(http.MethodGet, pathComponents+id+"/log?pod=p&container=c", nil, s), http.StatusNotFound)
	}
	if e := h.entry(string(AuditEntryActionComponentDetailsView)); e.Result != string(Failure) || e.Details["status"] != "404" {
		t.Errorf("audit entry = %+v", e)
	}
}

func TestComponentLog(t *testing.T) {
	h := newHarness(t)
	s := h.signIn()
	calls := h.withDiagnostics(crashLoopingConnector(t, h.now, "unhealthy"))

	rec := h.request(http.MethodGet, pathComponents+testConnector+"/log?pod="+testPod+"&container=connector&previous=true&lines=50", nil, s)
	wantStatus(t, rec, http.StatusOK)
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("Cache-Control = %q", got)
	}
	var log ComponentLog
	decode(t, rec, &log)
	if log.Pod != testPod || log.Container != "connector" || !log.Previous || len(log.Lines) != 1 {
		t.Errorf("log = %+v", log)
	}
	if want := (diagnostics.LogRequest{Namespace: platform.Namespace, Pod: testPod, Container: "connector", Previous: true, Lines: 50}); len(*calls) != 1 || (*calls)[0] != want {
		t.Errorf("reads = %+v, want %+v", *calls, want)
	}
	e := h.entry(string(AuditEntryActionComponentLogView))
	want := map[string]string{"component": testConnector, "pod": testPod, "container": "connector", "previous": "true", "lines": "50"}
	if e.Result != string(Success) || !mapsEqual(e.Details, want) {
		t.Errorf("audit entry = %+v, want details %v", e, want)
	}

	wantStatus(t, h.request(http.MethodGet, pathComponents+testConnector+"/log?pod="+testPod+"&container=connector", nil, s), http.StatusOK)
	if got := (*calls)[1]; got.Lines != diagnostics.DefaultLogLines || got.Previous {
		t.Errorf("default read = %+v", got)
	}
}

func mapsEqual(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

func TestComponentLogLinesOutOfRange(t *testing.T) {
	h := newHarness(t)
	s := h.signIn()
	calls := h.withDiagnostics(crashLoopingConnector(t, h.now, "unhealthy"))
	for _, lines := range []string{"0", "1001", "-1"} {
		rec := h.request(http.MethodGet, pathComponents+testConnector+"/log?pod="+testPod+"&container=connector&lines="+lines, nil, s)
		wantStatus(t, rec, http.StatusBadRequest)
		e := h.entry(string(AuditEntryActionComponentLogView))
		if e.Result != string(Failure) || e.Details["lines"] != lines || e.Details["field"] != "lines" {
			t.Errorf("audit entry = %+v", e)
		}
	}
	if len(*calls) != 0 {
		t.Errorf("read the log %d times", len(*calls))
	}
}

// A pod or container that is not the component's own is refused before any log is read.
func TestComponentLogRejectsForeignPod(t *testing.T) {
	h := newHarness(t)
	s := h.signIn()
	calls := h.withDiagnostics(crashLoopingConnector(t, h.now, "unhealthy"))
	for _, q := range []string{
		"pod=other-connector-1&container=connector",
		"pod=" + testPod + "&container=other",
		"pod=../" + testPod + "&container=connector",
		"pod=" + url.QueryEscape("kube-system/"+testPod) + "&container=connector",
		"pod=&container=",
	} {
		wantStatus(t, h.request(http.MethodGet, pathComponents+testConnector+"/log?"+q, nil, s), http.StatusNotFound)
	}
	wantStatus(t, h.request(http.MethodGet, pathComponents+diagnostics.RowCore+"/log?pod="+testPod+"&container=connector", nil, s), http.StatusNotFound)
	if len(*calls) != 0 {
		t.Errorf("read the log %d times: %+v", len(*calls), *calls)
	}
	if e := h.entry(string(AuditEntryActionComponentLogView)); e.Result != string(Failure) || e.Details["pod"] != testPod {
		t.Errorf("audit entry = %+v", e)
	}
}

func TestComponentLogOfAContainerWithoutOne(t *testing.T) {
	h := newHarness(t)
	s := h.signIn()
	h.withDiagnostics(crashLoopingConnector(t, h.now, "unhealthy"))
	h.srv.readLog = func(context.Context, kubernetes.Interface, diagnostics.LogRequest, *support.Scrubber) (diagnostics.Log, error) {
		return diagnostics.Log{}, fmt.Errorf("read: %w", apierrors.NewBadRequest("previous terminated container not found"))
	}
	wantStatus(t, h.request(http.MethodGet, pathComponents+testConnector+"/log?pod="+testPod+"&container=connector&previous=true", nil, s), http.StatusNotFound)
	h.srv.readLog = func(context.Context, kubernetes.Interface, diagnostics.LogRequest, *support.Scrubber) (diagnostics.Log, error) {
		return diagnostics.Log{}, errors.New("stream broke")
	}
	wantStatus(t, h.request(http.MethodGet, pathComponents+testConnector+"/log?pod="+testPod+"&container=connector", nil, s), http.StatusInternalServerError)
	if e := h.entry(string(AuditEntryActionComponentLogView)); e.Result != string(Failure) {
		t.Errorf("audit entry = %+v", e)
	}
}

// replicaSetMeta is a ReplicaSet in the platform's namespace owned by the object of the UID owner.
func replicaSetMeta(name string, uid, owner types.UID) *metav1.PartialObjectMetadata {
	return &metav1.PartialObjectMetadata{
		TypeMeta: metav1.TypeMeta{APIVersion: "apps/v1", Kind: "ReplicaSet"},
		ObjectMeta: metav1.ObjectMeta{Namespace: platform.Namespace, Name: name, UID: uid,
			OwnerReferences: []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "Deployment", Name: "owner", UID: owner}}},
	}
}

// The events of a ReplicaSet of the component's Deployment are shown when it could create no pod.
func TestComponentDetailsShowTheEventsOfAReplicaSetWithoutPods(t *testing.T) {
	h := newHarness(t)
	s := h.signIn()
	installedAppliance(t, testConnector)
	h.withDiagnostics(supportSource([]runtime.Object{
		event("quota", "rs-1", "FailedCreate", "exceeded quota", 3, h.now.Add(-time.Minute)),
		event("other", "rs-2", "FailedCreate", "not this one", 1, h.now.Add(-time.Minute)),
	}, nil, deploymentMeta(platform.Namespace, testConnector, "deployment-1"),
		replicaSetMeta(testConnector+"-rs", "rs-1", "deployment-1"), replicaSetMeta("other-rs", "rs-2", "deployment-2")))
	d := getComponent(t, h, s, testConnector)
	if len(d.Pods) != 0 || len(d.Events) != 1 || d.Events[0].Reason != "FailedCreate" || d.Events[0].Message != "exceeded quota" {
		t.Errorf("pods = %+v, events = %+v; want the FailedCreate of the ReplicaSet only", d.Pods, d.Events)
	}
}

// Each read of a component's details scrubs the secrets as they are saved at that moment.
func TestComponentDetailsScrubASecretSavedJustBefore(t *testing.T) {
	h := newHarness(t)
	s := h.signIn()
	h.withDiagnostics(crashLoopingConnector(t, h.now, "connected with fresh-rotated-value"))
	getComponent(t, h, s, testConnector)
	h.srv.deps.Known = func(context.Context) ([][]byte, error) { return [][]byte{[]byte("fresh-rotated-value")}, nil }
	rec := h.request(http.MethodGet, pathComponents+testConnector, nil, s)
	wantStatus(t, rec, http.StatusOK)
	if strings.Contains(rec.Body.String(), "fresh-rotated-value") {
		t.Error("the details show a secret saved after the previous read")
	}
}

// Without the appliance's secrets nothing is read, so that nothing unscrubbed is answered.
func TestComponentDetailsNeedTheKnownSecrets(t *testing.T) {
	h := newHarness(t)
	s := h.signIn()
	calls := h.withDiagnostics(crashLoopingConnector(t, h.now, "unhealthy"))
	failing := func(context.Context) ([][]byte, error) { return nil, errors.New("secrets unreadable") }
	h.srv.deps.Known = failing
	wantStatus(t, h.request(http.MethodGet, pathComponents+testConnector, nil, s), http.StatusInternalServerError)
	wantStatus(t, h.request(http.MethodGet, pathComponents+testConnector+"/log?pod="+testPod+"&container=connector", nil, s), http.StatusInternalServerError)
	if len(*calls) != 0 {
		t.Errorf("read the log without a scrubber")
	}
	h.srv.deps.SupportKube = nil
	wantStatus(t, h.request(http.MethodGet, pathComponents+testConnector, nil, s), http.StatusInternalServerError)
	h.srv.deps.SupportKube = func(context.Context) (support.KubeSource, error) { return support.KubeSource{}, errors.New("no token") }
	h.srv.deps.Known = func(context.Context) ([][]byte, error) { return nil, nil }
	wantStatus(t, h.request(http.MethodGet, pathComponents+testConnector, nil, s), http.StatusInternalServerError)
	if e := h.entry(string(AuditEntryActionComponentDetailsView)); e.Result != string(Failure) || e.Details["status"] != "500" {
		t.Errorf("audit entry = %+v", e)
	}
}

// secretForms are the forms of a value the scrubber knows, as internal/support's scrubber lists them.
func secretForms(v string) []string {
	hexed := hex.EncodeToString([]byte(v))
	escaped := func(s string, html bool) string {
		var buf bytes.Buffer
		enc := json.NewEncoder(&buf)
		enc.SetEscapeHTML(html)
		_ = enc.Encode(s)
		return strings.TrimSuffix(strings.TrimPrefix(strings.TrimSuffix(buf.String(), "\n"), `"`), `"`)
	}
	return []string{
		v,
		base64.StdEncoding.EncodeToString([]byte(v)),
		base64.RawStdEncoding.EncodeToString([]byte(v)),
		base64.URLEncoding.EncodeToString([]byte(v)),
		base64.RawURLEncoding.EncodeToString([]byte(v)),
		hexed,
		strings.ToUpper(hexed),
		url.QueryEscape(v),
		url.PathEscape(v),
		escaped(v, true),
		escaped(v, false),
		escaped(escaped(v, true), true),
		escaped(escaped(v, false), false),
	}
}

// logServer is a Kubernetes API that serves body as the log of any pod.
func logServer(t *testing.T, body string) kubernetes.Interface {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(body)) }))
	t.Cleanup(srv.Close)
	kube, err := kubernetes.NewForConfig(&rest.Config{Host: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	return kube
}

// jsonStrings collects every string of a JSON document, keys included.
func jsonStrings(t *testing.T, body []byte) string {
	t.Helper()
	var doc any
	if err := json.Unmarshal(body, &doc); err != nil {
		t.Fatal(err)
	}
	var out []string
	var walk func(any)
	walk = func(v any) {
		switch v := v.(type) {
		case string:
			out = append(out, v)
		case []any:
			for _, item := range v {
				walk(item)
			}
		case map[string]any:
			for k, item := range v {
				out = append(out, k)
				walk(item)
			}
		}
	}
	walk(doc)
	return strings.Join(out, "\n")
}

// Each known secret, in each form the scrubber knows, planted in an event, a Connector condition, a container's last
// termination, ILM's listing and stored answer and a log line, is absent from every answer.
func TestDeploymentNeverReturnsASecret(t *testing.T) {
	installClusterCRD(t)
	h := newHarness(t)
	s := h.signIn()
	known := []string{"pl@nted/Secret+value<1>&", "second-known-secret-42"}
	var planted []string
	for _, k := range known {
		planted = append(planted, secretForms(k)...)
	}
	installedAppliance(t, testConnector)
	setConnectorStates(t, v1alpha1.ConnectorState{Name: testConnector, State: "failed", Problem: "the connector keeps stopping"})
	pod := connectorPod(testConnector, testPod, "pod-1", h.now)
	pod.Status.ContainerStatuses[0].LastTerminationState.Terminated.Reason = "Error " + planted[0]
	typed := []runtime.Object{pod}
	conditions := make([]metav1.Condition, len(planted))
	var logLines strings.Builder
	for i, form := range planted {
		e := event("planted-"+strings.Repeat("x", i+1), "pod-1", "Planted "+form, "connecting with "+form+" now", 1, h.now.Add(-time.Minute))
		e.Type = "Warning " + form
		typed = append(typed, e)
		conditions[i] = metav1.Condition{Type: form + " " + strings.Repeat("x", i+1), Status: metav1.ConditionFalse, Reason: "Planted " + form,
			Message: "connecting with " + form + " now", LastTransitionTime: metav1.NewTime(h.now)}
		logLines.WriteString(h.now.Format(time.RFC3339Nano) + " connecting with " + form + " now\n")
	}
	conn := connectorResourceOf(t, testConnector, platform.Namespace, otilm.ConnectorStatus{Conditions: conditions,
		Registration: &otilm.RegistrationStatus{UUID: "uuid-1", Status: otilm.RegistrationStatusFailed}})
	h.withDiagnostics(supportSource(typed, []runtime.Object{conn}), known...)
	logKube := logServer(t, logLines.String())
	h.srv.readLog = func(ctx context.Context, _ kubernetes.Interface, req diagnostics.LogRequest, scrubber *support.Scrubber) (diagnostics.Log, error) {
		return diagnostics.ReadLog(ctx, logKube, req, scrubber)
	}
	store := diagnostics.NewRegistrations(h.now)
	store.Listed([]ilmclient.Connector{{UUID: "uuid-1", Status: "offline " + planted[1]}}, h.now)
	store.Failed(testConnector, &ilmclient.Error{Status: http.StatusConflict, Reason: "conflict",
		Answer: []byte("refused: " + strings.Join(planted[:len(planted)/2], " "))}, h.now)
	h.srv.deps.Registrations = store

	bodies := map[string]*httptest.ResponseRecorder{
		"map":     h.request(http.MethodGet, pathDeployment, nil, s),
		"details": h.request(http.MethodGet, pathComponents+testConnector, nil, s),
		"log":     h.request(http.MethodGet, pathComponents+testConnector+"/log?pod="+testPod+"&container=connector&lines=1000", nil, s),
	}
	for name, rec := range bodies {
		wantStatus(t, rec, http.StatusOK)
		text := rec.Body.String() + "\n" + jsonStrings(t, rec.Body.Bytes())
		for _, form := range planted {
			if strings.Contains(text, form) {
				t.Errorf("the %s holds the planted %q", name, form)
			}
		}
	}
	var d ComponentDetails
	decode(t, bodies["details"], &d)
	// Forms that are alike group into one event.
	if len(d.Events) == 0 || d.Ilm.Refusal == nil || d.Ilm.Refusal.Answer == nil || len(*d.Ilm.Conditions) != len(planted) ||
		d.Ilm.Status != "offline <redacted>" || d.Pods[0].Containers[0].LastTermination.Reason != "Error <redacted>" {
		t.Errorf("not every planted text was answered: %+v", d)
	}
	var log ComponentLog
	decode(t, bodies["log"], &log)
	if len(log.Lines) != len(planted) {
		t.Errorf("log lines = %d, want %d", len(log.Lines), len(planted))
	}
	for _, e := range h.entries() {
		data, _ := json.Marshal(e)
		for _, form := range planted {
			if strings.Contains(string(data), form) {
				t.Errorf("audit entry %s holds the planted %q", e.Action, form)
			}
		}
	}
}

func TestComponentConditionsCutTheirMessages(t *testing.T) {
	conn := &otilm.Connector{Status: otilm.ConnectorStatus{Conditions: []metav1.Condition{
		{Type: "Healthy", Status: metav1.ConditionFalse, Reason: "Unhealthy", Message: strings.Repeat("m", 2*diagnostics.MaxEventMessage)},
	}}}
	got := componentConditions(conn, support.NewScrubber(nil))
	if got == nil || len(*got) != 1 || (*got)[0].Message == nil || *(*got)[0].Message != diagnostics.Cut(strings.Repeat("m", 2*diagnostics.MaxEventMessage), diagnostics.MaxEventMessage) {
		t.Fatalf("componentConditions = %+v, want one message cut at %d bytes", got, diagnostics.MaxEventMessage)
	}
}
