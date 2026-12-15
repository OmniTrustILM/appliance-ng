package manager

import (
	"context"
	"errors"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/OmniTrustILM/appliance-ng/api/v1alpha1"
)

// debugSpec is a platform spec with the components in debug until the times given.
func debugSpec(debug map[string]time.Time) v1alpha1.ApplianceSpec {
	spec := v1alpha1.ApplianceSpec{Platform: platformSpec()}
	for component, until := range debug {
		spec.SetDebug(component, until)
	}
	return spec
}

// TestReconcileTurnsOffEndedDebug: a manager that starts after the debug time of ILM ended removes it, records the
// turn-off and renders the Platform at its normal level, while the manager's debug, still running, is kept and the
// pass comes back when it ends.
func TestReconcileTurnsOffEndedDebug(t *testing.T) {
	cleanCertificates(t)
	now := time.Now()
	createAppliance(t, debugSpec(map[string]time.Time{
		v1alpha1.DebugILM:     now.Add(-time.Minute),
		v1alpha1.DebugManager: now.Add(30 * time.Second),
	}))
	r, _ := newReconciler(testClient, &fakeCluster{})
	res := runReconcile(t, r)

	a := getAppliance(t)
	if a.Spec.Logging == nil || len(a.Spec.Logging.Debug) != 1 || a.Spec.Logging.Debug[0].Component != v1alpha1.DebugManager {
		t.Fatalf("spec.logging = %+v, want only the manager left", a.Spec.Logging)
	}
	if level := getPlatform(t).Spec.Common.Logging.Level; level == "DEBUG" {
		t.Errorf("Platform level = %q, want the normal level", level)
	}
	if res.RequeueAfter <= 0 || res.RequeueAfter > 32*time.Second {
		t.Errorf("RequeueAfter = %v, want just after the manager's debug ends", res.RequeueAfter)
	}
	entries := r.Audit.(*fakeAudit).entries
	if len(entries) != 1 {
		t.Fatalf("audit entries %+v, want one", entries)
	}
	e := entries[0]
	if e.User != AuditActor || e.Action != auditDebugExpire || e.Result != auditSuccess || e.Details["component"] != v1alpha1.DebugILM || e.Details["until"] == "" {
		t.Errorf("audit entry %+v, want the manager's turn-off of ilm", e)
	}
}

// TestReconcileKeepsRunningDebugAcrossARestart: a new reconciler, as after a restart, keeps a debug time that has
// not ended, renders it and removes it once it ends.
func TestReconcileKeepsRunningDebugAcrossARestart(t *testing.T) {
	cleanCertificates(t)
	clock := time.Now()
	createAppliance(t, debugSpec(map[string]time.Time{v1alpha1.DebugILM: clock.Add(time.Hour)}))
	first, _ := newReconciler(testClient, &fakeCluster{})
	runReconcile(t, first)

	restarted, _ := newReconciler(testClient, &fakeCluster{})
	restarted.now = func() time.Time { return clock }
	if res := runReconcile(t, restarted); res.RequeueAfter > time.Hour+time.Second {
		t.Errorf("RequeueAfter = %v, want at most until the debug ends", res.RequeueAfter)
	}
	if !getAppliance(t).Spec.DebugActive(v1alpha1.DebugILM, clock) {
		t.Fatal("the running debug was lost on restart")
	}
	if level := getPlatform(t).Spec.Common.Logging.Level; level != "DEBUG" {
		t.Errorf("Platform level = %q, want DEBUG", level)
	}

	restarted.now = func() time.Time { return clock.Add(2 * time.Hour) }
	runReconcile(t, restarted)
	if getAppliance(t).Spec.Logging != nil {
		t.Error("the ended debug was kept")
	}
	if level := getPlatform(t).Spec.Common.Logging.Level; level == "DEBUG" {
		t.Error("the Platform kept the debug level after it ended")
	}
	if len(restarted.Audit.(*fakeAudit).entries) != 1 {
		t.Errorf("audit entries %+v, want the turn-off", restarted.Audit.(*fakeAudit).entries)
	}
}

// TestReconcileTurnsOffDebugWhileAnUpdateHolds removes an ended debug time while a system update holds the add-on
// pass, which renders nothing.
func TestReconcileTurnsOffDebugWhileAnUpdateHolds(t *testing.T) {
	cleanCertificates(t)
	createAppliance(t, debugSpec(map[string]time.Time{v1alpha1.DebugILM: time.Now().Add(-time.Second)}))
	setUpdate(t, &v1alpha1.UpdateStatus{
		Kind: v1alpha1.UpdateKindSystem, From: "1.0.0", To: "1.1.0", Step: "health", StartedAt: metav1.Now(),
	})
	r, _ := newReconciler(testClient, &fakeCluster{})
	runReconcile(t, r)
	if getAppliance(t).Spec.Logging != nil {
		t.Error("the ended debug was kept while the update holds")
	}
}

func TestExpireDebugRetriesAConflict(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := v1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	stored := &v1alpha1.Appliance{
		ObjectMeta: metav1.ObjectMeta{Name: v1alpha1.ApplianceName},
		Spec:       debugSpec(map[string]time.Time{v1alpha1.DebugILM: time.Now().Add(-time.Second)}),
	}
	conflicts := 1
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(stored).WithInterceptorFuncs(interceptor.Funcs{
		Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			if conflicts > 0 {
				conflicts--
				obj.SetResourceVersion("1")
			}
			return c.Update(ctx, obj, opts...)
		},
	}).Build()
	r := &ApplianceReconciler{Client: c, Audit: &fakeAudit{}}
	a := &v1alpha1.Appliance{}
	if err := c.Get(context.Background(), client.ObjectKey{Name: v1alpha1.ApplianceName}, a); err != nil {
		t.Fatal(err)
	}
	if err := r.expireDebug(context.Background(), a); err != nil {
		t.Fatal(err)
	}
	if a.Spec.Logging != nil || len(r.Audit.(*fakeAudit).entries) != 1 {
		t.Fatalf("spec.logging = %+v, audit %+v; want removed once after the conflict", a.Spec.Logging, r.Audit.(*fakeAudit).entries)
	}
}

func TestExpireDebugReportsAFailedWrite(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := v1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	stored := &v1alpha1.Appliance{
		ObjectMeta: metav1.ObjectMeta{Name: v1alpha1.ApplianceName},
		Spec:       debugSpec(map[string]time.Time{v1alpha1.DebugILM: time.Now().Add(-time.Second)}),
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(stored).WithInterceptorFuncs(interceptor.Funcs{
		Update: func(context.Context, client.WithWatch, client.Object, ...client.UpdateOption) error {
			return errors.New("api down")
		},
	}).Build()
	r := &ApplianceReconciler{Client: c, Audit: &fakeAudit{}}
	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKey{Name: v1alpha1.ApplianceName}}); err == nil {
		t.Fatal("want the failed write reported")
	}
	if len(r.Audit.(*fakeAudit).entries) != 0 {
		t.Error("a turn-off that was not written must not be audited")
	}
}

func TestUntilDebugEnds(t *testing.T) {
	now := time.Now()
	r := &ApplianceReconciler{now: func() time.Time { return now }}
	a := &v1alpha1.Appliance{Spec: debugSpec(map[string]time.Time{v1alpha1.DebugManager: now.Add(time.Hour)})}
	tests := []struct {
		in, want time.Duration
	}{
		{0, time.Hour + time.Second},
		{time.Minute, time.Minute},
		{2 * time.Hour, time.Hour + time.Second},
	}
	for _, tt := range tests {
		got := r.untilDebugEnds(ctrl.Result{RequeueAfter: tt.in}, a).RequeueAfter
		// SetDebug truncates to the second.
		if got > tt.want || got < tt.want-time.Second {
			t.Errorf("untilDebugEnds(%v) = %v, want about %v", tt.in, got, tt.want)
		}
	}
	ended := &v1alpha1.Appliance{Spec: debugSpec(map[string]time.Time{v1alpha1.DebugILM: now.Add(-time.Minute)})}
	if got := r.untilDebugEnds(ctrl.Result{RequeueAfter: 5 * time.Minute}, ended).RequeueAfter; got != time.Second {
		t.Errorf("a time that ended during the pass: RequeueAfter = %v, want a prompt retry", got)
	}
	if got := r.untilDebugEnds(ctrl.Result{}, &v1alpha1.Appliance{}); got.RequeueAfter != 0 {
		t.Errorf("no debug: RequeueAfter = %v, want unchanged", got.RequeueAfter)
	}
}
