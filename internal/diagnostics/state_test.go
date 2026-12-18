package diagnostics

import (
	"context"
	"errors"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	otilm "github.com/OmniTrustILM/operator/api/v1alpha1"

	"github.com/OmniTrustILM/appliance-ng/api/v1alpha1"
	"github.com/OmniTrustILM/appliance-ng/internal/hsm"
)

var stateNow = time.Date(2026, 12, 17, 14, 0, 0, 0, time.UTC)

func podCreated(age time.Duration) corev1.Pod {
	return corev1.Pod{ObjectMeta: metav1.ObjectMeta{CreationTimestamp: metav1.NewTime(stateNow.Add(-age))}}
}

func TestWorkloadState(t *testing.T) {
	crashing := waitingPod("CrashLoopBackOff")
	crashing.CreationTimestamp = metav1.NewTime(stateNow.Add(-time.Minute))
	cases := []struct {
		name           string
		ready, desired int32
		rolledOut      bool
		pods           []corev1.Pod
		state, problem string
	}{
		{"all ready", 2, 2, true, nil, StateReady, ""},
		{"none desired", 0, 0, true, nil, StateWaiting, ""},
		{"pod problem", 0, 1, true, []corev1.Pod{crashing}, StateFailed, "the service keeps restarting; see its log"},
		{"young pod", 0, 1, true, []corev1.Pod{podCreated(time.Minute)}, StateWaiting, ""},
		{"at ten minutes", 0, 1, true, []corev1.Pod{podCreated(NotReadyAfter)}, StateWaiting, ""},
		{"past ten minutes", 0, 1, true, []corev1.Pod{podCreated(NotReadyAfter + time.Second)}, StateFailed, ProblemNotReady},
		{"some ready", 2, 3, true, []corev1.Pod{podCreated(time.Hour)}, StateDegraded, ""},
		{"some ready, one crashing", 1, 2, true, []corev1.Pod{crashing}, StateDegraded, "the service keeps restarting; see its log"},
		{"some ready long ago stays degraded", 1, 2, true, []corev1.Pod{podCreated(time.Hour)}, StateDegraded, ""},
		{"all ready of an older spec", 2, 2, false, []corev1.Pod{podCreated(time.Minute)}, StateWaiting, ""},
		{"some ready while rolling out", 1, 2, false, []corev1.Pod{podCreated(time.Hour), podCreated(time.Minute)}, StateWaiting, ""},
		{"no pods", 0, 1, true, nil, StateWaiting, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			state, problem := workloadState(tc.ready, tc.desired, tc.rolledOut, tc.pods, stateNow)
			if state != tc.state || problem != tc.problem {
				t.Errorf("workloadState = %q, %q, want %q, %q", state, problem, tc.state, tc.problem)
			}
		})
	}
}

// cluster is a fake reader holding every in-cluster workload of the managed platform, ready, plus objs.
func cluster(t *testing.T, objs ...client.Object) *fake.ClientBuilder {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := v1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := otilm.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, o := range objs {
		seen[o.GetNamespace()+"/"+o.GetName()] = true
	}
	for _, workloads := range platformWorkloads {
		w := workloads[0]
		if !seen[w.Namespace+"/"+w.Name] {
			objs = append(objs, readyWorkload(w, 1, 1))
		}
	}
	return fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...)
}

// readyWorkload is the object of w with ready of desired replicas ready.
func readyWorkload(w Workload, ready, desired int32) client.Object {
	meta := metav1.ObjectMeta{Namespace: w.Namespace, Name: w.Name}
	switch w.Resource {
	case ResourceDaemonSets:
		return &appsv1.DaemonSet{ObjectMeta: meta, Status: appsv1.DaemonSetStatus{NumberReady: ready, DesiredNumberScheduled: desired,
			CurrentNumberScheduled: desired, UpdatedNumberScheduled: desired}}
	case ResourceStatefulSets:
		return &appsv1.StatefulSet{ObjectMeta: meta, Spec: appsv1.StatefulSetSpec{Replicas: ptr.To(desired)},
			Status: appsv1.StatefulSetStatus{ReadyReplicas: ready, Replicas: desired, UpdatedReplicas: desired}}
	case ResourceCNPGClusters:
		u := &unstructured.Unstructured{Object: map[string]any{
			"spec": map[string]any{"instances": int64(desired)}, "status": map[string]any{"readyInstances": int64(ready)}}}
		u.SetGroupVersionKind(cnpgCluster)
		u.SetNamespace(w.Namespace)
		u.SetName(w.Name)
		return u
	}
	return &appsv1.Deployment{ObjectMeta: meta, Spec: appsv1.DeploymentSpec{Replicas: ptr.To(desired)},
		Status: appsv1.DeploymentStatus{ReadyReplicas: ready, UpdatedReplicas: desired, Replicas: desired}}
}

// podOf is a pod of the workload of id, created age ago, with the containers waiting for reason when it is set.
func podOf(id, name string, age time.Duration, reason string) *corev1.Pod {
	w := WorkloadsOf(id)[0]
	p := podCreated(age)
	if reason != "" {
		p = waitingPod(reason)
		p.CreationTimestamp = metav1.NewTime(stateNow.Add(-age))
	}
	p.Namespace, p.Name, p.Labels = w.Namespace, name, w.Selector
	return &p
}

func notProbed(context.Context, string) (string, string) { return StateReady, "" }

func statesOf(t *testing.T, r client.Reader, a *v1alpha1.Appliance, probe ExternalProbe) map[string]State {
	t.Helper()
	states, err := States(t.Context(), r, a, Build(a, catalogue), probe, stateNow)
	if err != nil {
		t.Fatalf("States: %v", err)
	}
	out := map[string]State{}
	for _, s := range states {
		out[s.ID] = s
	}
	return out
}

func TestStatesOfAReadyPlatform(t *testing.T) {
	a := appliance(&v1alpha1.PlatformSpec{})
	got := statesOf(t, cluster(t).Build(), a, notProbed)
	if len(got) != len(Build(a, catalogue).Nodes) {
		t.Fatalf("got %d states, want one per node", len(got))
	}
	for id, s := range got {
		if s.State != StateReady || s.Problem != "" || s.BlockedBy != "" {
			t.Errorf("%s = %+v, want ready", id, s)
		}
	}
}

// While CloudNativePG upgrades PostgreSQL, the instances of the older image that stay ready do not hide a new one that
// fails; once it upgrades no longer, the ones that are ready serve degraded.
func TestStatesOfAnUpgradingPostgreSQL(t *testing.T) {
	for phase, want := range map[string]State{
		"Upgrading cluster":        {State: StateFailed, Problem: "the image cannot be pulled; check the registry credentials and the proxy"},
		"Cluster in healthy state": {State: StateDegraded, Problem: "the image cannot be pulled; check the registry credentials and the proxy"},
	} {
		t.Run(phase, func(t *testing.T) {
			db := readyWorkload(WorkloadsOf(NodePostgreSQL)[0], 2, 3).(*unstructured.Unstructured)
			if err := unstructured.SetNestedField(db.Object, phase, "status", "phase"); err != nil {
				t.Fatal(err)
			}
			r := cluster(t, db, podOf(NodePostgreSQL, "ilm-postgresql-3", time.Minute, "ImagePullBackOff")).Build()
			if got := statesOf(t, r, appliance(nil), notProbed)[NodePostgreSQL]; got.State != want.State || got.Problem != want.Problem {
				t.Errorf("postgresql = %+v, want %s %q", got, want.State, want.Problem)
			}
		})
	}
}

// A Deployment that lost a pod, as to an eviction, has fewer pods than it wants; the ones it has are of its newest
// spec, so it serves degraded rather than rolling out.
func TestStatesOfADeploymentThatLostAPod(t *testing.T) {
	d := readyWorkload(WorkloadsOf(NodeOperator)[0], 1, 2).(*appsv1.Deployment)
	d.Status.Replicas, d.Status.UpdatedReplicas = 1, 1
	got := statesOf(t, cluster(t, d, podOf(NodeOperator, "operator-old", time.Hour, "")).Build(), appliance(nil), notProbed)
	if s := got[NodeOperator]; s.State != StateDegraded || s.Ready != 1 || s.Desired != 2 {
		t.Errorf("operator = %+v, want degraded with 1 of 2 ready", s)
	}
}

func TestStatesReadEveryResource(t *testing.T) {
	cases := []struct {
		id   string
		obj  client.Object
		want string
	}{
		{NodeTraefik, readyWorkload(WorkloadsOf(NodeTraefik)[0], 0, 0), StateWaiting},
		{NodePostgreSQL, readyWorkload(WorkloadsOf(NodePostgreSQL)[0], 1, 2), StateDegraded},
		{NodeRabbitMQ, readyWorkload(WorkloadsOf(NodeRabbitMQ)[0], 0, 1), StateWaiting},
		{NodeKeycloak, readyWorkload(WorkloadsOf(NodeKeycloak)[0], 2, 3), StateDegraded},
		{NodeOperator, readyWorkload(WorkloadsOf(NodeOperator)[0], 0, 1), StateWaiting},
	}
	for _, tc := range cases {
		t.Run(tc.id, func(t *testing.T) {
			got := statesOf(t, cluster(t, tc.obj).Build(), appliance(nil), notProbed)
			if got[tc.id].State != tc.want {
				t.Errorf("%s = %+v, want %s", tc.id, got[tc.id], tc.want)
			}
			if tc.want == StateDegraded && (got[tc.id].Ready == 0 || got[tc.id].Ready >= got[tc.id].Desired) {
				t.Errorf("%s counts %d of %d ready, want some of them", tc.id, got[tc.id].Ready, got[tc.id].Desired)
			}
		})
	}
}

// A workload whose rollout has not finished is not ready, even when as many pods of its older spec are ready as it
// wants: the problem of a pod of the newer spec shows.
func TestStatesOfAnUnfinishedRollout(t *testing.T) {
	deployment := readyWorkload(WorkloadsOf(NodeOperator)[0], 1, 1).(*appsv1.Deployment)
	deployment.Status.Replicas = 2
	unseen := readyWorkload(WorkloadsOf(RowCore)[0], 1, 1).(*appsv1.Deployment)
	unseen.Generation, unseen.Status.ObservedGeneration = 2, 1
	statefulSet := readyWorkload(WorkloadsOf(NodeKeycloak)[0], 1, 1).(*appsv1.StatefulSet)
	statefulSet.Status.UpdatedReplicas = 0
	daemonSet := readyWorkload(WorkloadsOf(NodeTraefik)[0], 1, 1).(*appsv1.DaemonSet)
	daemonSet.Status.UpdatedNumberScheduled = 0
	r := cluster(t, deployment, unseen, statefulSet, daemonSet,
		podOf(NodeOperator, "operator-old", time.Hour, ""),
		podOf(NodeOperator, "operator-new", time.Minute, "CrashLoopBackOff"),
		podOf(NodeKeycloak, "ilm-keycloak-0", time.Minute, "ImagePullBackOff"),
	).Build()
	got := statesOf(t, r, appliance(nil), notProbed)
	want := map[string]State{
		NodeOperator: {State: StateFailed, Problem: "the service keeps restarting; see its log"},
		RowCore:      {State: StateWaiting},
		NodeKeycloak: {State: StateFailed, Problem: "the image cannot be pulled; check the registry credentials and the proxy"},
		NodeTraefik:  {State: StateWaiting},
	}
	for id, w := range want {
		if got[id].State != w.State || got[id].Problem != w.Problem {
			t.Errorf("%s = %+v, want %s %q", id, got[id], w.State, w.Problem)
		}
	}
}

func TestStatesOfAMissingWorkloadWaits(t *testing.T) {
	r := cluster(t).WithInterceptorFuncs(interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if key.Name == "core" {
				return c.Get(ctx, client.ObjectKey{Namespace: "nowhere", Name: "core"}, obj, opts...)
			}
			return c.Get(ctx, key, obj, opts...)
		}}).Build()
	got := statesOf(t, r, appliance(nil), notProbed)
	if got[RowCore].State != StateWaiting {
		t.Errorf("core = %+v, want waiting", got[RowCore])
	}
}

// Before the CNPG add-on installs its CRD the Cluster's kind is unknown; PostgreSQL then waits like a missing workload.
func TestStatesWaitForAnUnknownKind(t *testing.T) {
	r := cluster(t).WithInterceptorFuncs(interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*unstructured.Unstructured); ok {
				return &meta.NoKindMatchError{GroupKind: cnpgCluster.GroupKind(), SearchedVersions: []string{cnpgCluster.Version}}
			}
			return c.Get(ctx, key, obj, opts...)
		}}).Build()
	got := statesOf(t, r, appliance(nil), notProbed)
	if got[NodePostgreSQL].State != StateWaiting {
		t.Errorf("postgresql = %+v, want waiting", got[NodePostgreSQL])
	}
}

func TestStatesReturnReadErrors(t *testing.T) {
	boom := errors.New("boom")
	for name, funcs := range map[string]interceptor.Funcs{
		"get": {Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
			return boom
		}},
		"list": {List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error { return boom }},
	} {
		t.Run(name, func(t *testing.T) {
			r := cluster(t, readyWorkload(WorkloadsOf(RowCore)[0], 0, 1)).WithInterceptorFuncs(funcs).Build()
			a := appliance(nil)
			if _, err := States(t.Context(), r, a, Build(a, catalogue), notProbed, stateNow); !errors.Is(err, boom) {
				t.Errorf("States error = %v, want %v", err, boom)
			}
		})
	}
}

func TestStatesSinceTheLastReadyChange(t *testing.T) {
	changed := stateNow.Add(-time.Hour)
	p := podOf(RowAuth, "auth-1", 2*time.Hour, "")
	p.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue,
		LastTransitionTime: metav1.NewTime(changed)}}
	got := statesOf(t, cluster(t, p).Build(), appliance(nil), notProbed)
	if s := got[RowAuth].Since; s == nil || !s.Equal(changed) {
		t.Errorf("auth since = %v, want %v", s, changed)
	}
	if got[RowCore].Since != nil {
		t.Errorf("core since = %v, want none without pods", got[RowCore].Since)
	}
}

func TestStatesBlockedBy(t *testing.T) {
	r := cluster(t,
		readyWorkload(WorkloadsOf(NodePostgreSQL)[0], 0, 1),
		podOf(NodePostgreSQL, "ilm-db-1", time.Minute, "ImagePullBackOff"),
		readyWorkload(WorkloadsOf(NodeKeycloak)[0], 0, 1),
		podOf(NodeKeycloak, "ilm-keycloak-0", time.Minute, ""),
	).Build()
	got := statesOf(t, r, appliance(nil), notProbed)
	if pg := got[NodePostgreSQL]; pg.State != StateFailed || pg.Problem != "the image cannot be pulled; check the registry credentials and the proxy" {
		t.Errorf("postgresql = %+v, want failed pulling its image", pg)
	}
	if kc := got[NodeKeycloak]; kc.State != StateWaiting || kc.BlockedBy != NodePostgreSQL {
		t.Errorf("keycloak = %+v, want waiting blocked by postgresql", kc)
	}
	if tr := got[NodeTraefik]; tr.State != StateReady || tr.BlockedBy != "" {
		t.Errorf("traefik = %+v, want ready and not blocked", tr)
	}
}

func TestILMBoxTakesWorstRow(t *testing.T) {
	cases := []struct {
		name string
		objs []client.Object
		want string
	}{
		{"all ready", nil, StateReady},
		{"one waiting", []client.Object{readyWorkload(WorkloadsOf(RowScheduler)[0], 0, 1)}, StateWaiting},
		{"one failed", []client.Object{
			readyWorkload(WorkloadsOf(RowScheduler)[0], 0, 1),
			readyWorkload(WorkloadsOf(RowOPA)[0], 0, 1),
			podOf(RowOPA, "opa-1", time.Hour, ""),
		}, StateFailed},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := statesOf(t, cluster(t, tc.objs...).Build(), appliance(nil), notProbed)
			if box := got[NodeILM]; box.State != tc.want || box.Problem != "" {
				t.Errorf("ilm = %+v, want %s", box, tc.want)
			}
		})
	}
}

func TestCatalogueConnectorStatesComeFromTheStatus(t *testing.T) {
	a := appliance(&v1alpha1.PlatformSpec{Components: chosen("x509-compliance-provider", "common-credential-provider")})
	a.Status.Connectors = []v1alpha1.ConnectorState{
		{Name: "x509-compliance-provider", State: StateFailed, Problem: "ILM refused the registration"}}
	got := statesOf(t, cluster(t).Build(), a, notProbed)
	if x := got["x509-compliance-provider"]; x.State != StateFailed || x.Problem != "ILM refused the registration" {
		t.Errorf("x509 = %+v, want the status' state and problem", x)
	}
	if c := got["common-credential-provider"]; c.State != StateWaiting || c.Problem != "" {
		t.Errorf("credential provider = %+v, want waiting while absent from the status", c)
	}
}

func TestHSMStates(t *testing.T) {
	usb := v1alpha1.HsmProfile{Name: "yubi", Kind: v1alpha1.HsmKindUSB, Vendor: v1alpha1.HsmVendorYubiHSM, Node: "node-2"}
	crashing := podOf("hsm-yubi", "hsm-yubi-1", time.Minute, "CrashLoopBackOff")
	cases := []struct {
		name, reason   string
		available      bool
		pods           []client.Object
		state, problem string
	}{
		{"available", "", true, nil, StateReady, ""},
		{"device absent", hsm.ReasonDeviceAbsent, false, nil, StateFailed, "the HSM device is not plugged into node-2"},
		{"token not present", hsm.ReasonTokenNotPresent, false, nil, StateFailed, "the token is not present in the HSM"},
		{"node not in spec", hsm.ReasonNodeNotInSpec, false, nil, StateFailed, "the HSM profile names a node that is not in the appliance"},
		{"node not in cluster", hsm.ReasonNodeNotInCluster, false, nil, StateFailed, "the HSM profile names a node that is not in the cluster"},
		{"not rendered", hsm.ReasonNotRendered, false, nil, StateFailed, "the HSM connector could not be configured"},
		{"connector crashing", hsm.ReasonConnectorNotReady, false, []client.Object{crashing}, StateFailed, "the connector keeps restarting; see its log"},
		{"connector starting", hsm.ReasonConnectorNotReady, false, nil, StateWaiting, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a := appliance(nil, usb)
			a.Status.Hsm = []v1alpha1.HsmProfileStatus{{Name: "yubi", Available: tc.available, Reason: tc.reason}}
			got := statesOf(t, cluster(t, tc.pods...).Build(), a, notProbed)["hsm-yubi"]
			if got.State != tc.state || got.Problem != tc.problem {
				t.Errorf("hsm-yubi = %+v, want %q, %q", got, tc.state, tc.problem)
			}
		})
	}
	t.Run("no status yet", func(t *testing.T) {
		got := statesOf(t, cluster(t).Build(), appliance(nil, usb), notProbed)["hsm-yubi"]
		if got.State != StateWaiting {
			t.Errorf("hsm-yubi = %+v, want waiting", got)
		}
	})
}

func TestHSMRegistrationStates(t *testing.T) {
	usb := v1alpha1.HsmProfile{Name: "yubi", Kind: v1alpha1.HsmKindUSB, Vendor: v1alpha1.HsmVendorYubiHSM, Node: "node-2"}
	cases := []struct {
		name           string
		registration   *otilm.RegistrationStatus
		state, problem string
	}{
		{"connected", &otilm.RegistrationStatus{Status: otilm.RegistrationStatusConnected}, StateReady, ""},
		{"not registering", nil, StateReady, ""},
		{"refused", &otilm.RegistrationStatus{Status: otilm.RegistrationStatusFailed}, StateFailed, ProblemRegistration},
		{"offline", &otilm.RegistrationStatus{Status: otilm.RegistrationStatusOffline}, StateFailed, ProblemUnreachable},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a := appliance(nil, usb)
			a.Status.Hsm = []v1alpha1.HsmProfileStatus{{Name: "yubi", Available: true}}
			conn := &otilm.Connector{ObjectMeta: metav1.ObjectMeta{Namespace: hsm.Namespace, Name: "hsm-yubi"},
				Status: otilm.ConnectorStatus{Phase: otilm.ConnectorPhaseRunning, Registration: tc.registration}}
			got := statesOf(t, cluster(t, conn).Build(), a, notProbed)["hsm-yubi"]
			if got.State != tc.state || got.Problem != tc.problem {
				t.Errorf("hsm-yubi = %+v, want %q, %q", got, tc.state, tc.problem)
			}
		})
	}
}

func TestExternalUsesProbe(t *testing.T) {
	a := appliance(&v1alpha1.PlatformSpec{
		Database:  &v1alpha1.ExternalDatabase{Host: "db.example.com"},
		Messaging: &v1alpha1.ExternalMessaging{},
		Identity:  &v1alpha1.ExternalIdentity{},
	})
	reasons := map[string]string{NodePostgreSQL: "unreachable", NodeRabbitMQ: "", NodeKeycloak: "authFailed"}
	var probed []string
	probe := func(_ context.Context, id string) (string, string) {
		probed = append(probed, id)
		if reasons[id] == "" {
			return StateReady, ""
		}
		return StateFailed, reasons[id]
	}
	got := statesOf(t, cluster(t).Build(), a, probe)
	if pg := got[NodePostgreSQL]; pg.State != StateFailed || pg.Problem != "PostgreSQL cannot be reached" {
		t.Errorf("postgresql = %+v, want failed, cannot be reached", pg)
	}
	if kc := got[NodeKeycloak]; kc.State != StateFailed || kc.Problem != "Keycloak refused the saved credentials" {
		t.Errorf("keycloak = %+v, want failed, refused the credentials", kc)
	}
	if mq := got[NodeRabbitMQ]; mq.State != StateReady {
		t.Errorf("rabbitmq = %+v, want ready", mq)
	}
	if len(probed) != 3 {
		t.Errorf("probed %v, want each external service once", probed)
	}
}

// An external service that was not checked yet waits, without a problem.
func TestExternalNotCheckedYetWaits(t *testing.T) {
	a := appliance(&v1alpha1.PlatformSpec{Messaging: &v1alpha1.ExternalMessaging{}})
	unchecked := func(context.Context, string) (string, string) { return StateWaiting, "" }
	if mq := statesOf(t, cluster(t).Build(), a, unchecked)[NodeRabbitMQ]; mq.State != StateWaiting || mq.Problem != "" {
		t.Errorf("rabbitmq = %+v, want waiting", mq)
	}
}

func TestExternalReasonTexts(t *testing.T) {
	want := map[string]string{
		"unreachable": "cannot be reached",
		"untrusted":   "its certificate is not trusted",
		"authFailed":  "refused the saved credentials",
		"notFound":    "the database, virtual host or realm does not exist",
		"timeout":     "did not answer in time",
		"invalid":     "answered something unexpected",
		"failed":      "the check failed",
		"surprise":    "the check failed",
	}
	for reason, text := range want {
		if got := externalProblem("RabbitMQ", reason); got != "RabbitMQ "+text {
			t.Errorf("externalProblem(%q) = %q, want %q", reason, got, "RabbitMQ "+text)
		}
	}
}
