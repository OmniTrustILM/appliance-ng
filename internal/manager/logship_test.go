package manager

import (
	"context"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/OmniTrustILM/appliance-ng/api/v1alpha1"
	"github.com/OmniTrustILM/appliance-ng/internal/logship"
	"github.com/OmniTrustILM/appliance-ng/internal/nodeconfig"
)

// collectorObject reads the collector's object of obj's kind into obj and reports whether it exists.
func collectorObject(t *testing.T, obj client.Object) bool {
	t.Helper()
	err := testClient.Get(context.Background(), client.ObjectKey{Namespace: logship.Namespace, Name: logship.Name}, obj)
	if err != nil && !apierrors.IsNotFound(err) {
		t.Fatal(err)
	}
	return err == nil
}

func TestLogShippingAppliedAndRemoved(t *testing.T) {
	ctx := context.Background()
	createAppliance(t, v1alpha1.ApplianceSpec{})
	writeSystemSecret(t, v1alpha1.DestinationSecretName("otel"), map[string][]byte{
		v1alpha1.LogSecretToken: []byte("t0ken"), v1alpha1.LogSecretServer: []byte("otlp-grpc otel.example.com:4317"),
	})
	c := managerClient(t)
	r, _ := newReconciler(c, &fakeCluster{})

	editSpec(t, func(s *v1alpha1.ApplianceSpec) {
		s.SetLogDestination(v1alpha1.LogDestination{Name: "siem", Protocol: v1alpha1.LogProtocolSyslog, Endpoint: "siem.example.com:6514",
			Content: v1alpha1.LogContentEverything, CA: v1alpha1.LogCAAppliance})
	})
	a := getAppliance(t)
	err := r.reconcileLogShipping(ctx, a)
	setLogShippingCondition(a, err)
	if err != nil {
		t.Fatalf("as the manager: %v", err)
	}
	ds := &appsv1.DaemonSet{}
	if !collectorObject(t, ds) || !metav1.IsControlledBy(ds, a) {
		t.Fatalf("daemon set %+v, want the Appliance's", ds.ObjectMeta)
	}
	first := ds.Spec.Template.Annotations[logship.ChecksumAnnotation]
	if cond := meta.FindStatusCondition(a.Status.Conditions, v1alpha1.ConditionLogShippingApplied); cond == nil || cond.Status != metav1.ConditionTrue {
		t.Errorf("condition %+v, want applied", cond)
	}

	editSpec(t, func(s *v1alpha1.ApplianceSpec) {
		s.SetLogDestination(v1alpha1.LogDestination{Name: "otel", Protocol: v1alpha1.LogProtocolOTLPGRPC, Endpoint: "otel.example.com:4317",
			Content: v1alpha1.LogContentAudit, CA: v1alpha1.LogCAAppliance, Auth: v1alpha1.LogAuthBearer})
	})
	if err := r.reconcileLogShipping(ctx, getAppliance(t)); err != nil {
		t.Fatal(err)
	}
	cm := &corev1.ConfigMap{}
	if !collectorObject(t, ds) || ds.Spec.Template.Annotations[logship.ChecksumAnnotation] == first || !collectorObject(t, cm) {
		t.Fatal("a second destination does not roll the collector")
	}
	for _, v := range cm.Data {
		if strings.Contains(v, "t0ken") {
			t.Fatal("the token is in the ConfigMap")
		}
	}

	editSpec(t, func(s *v1alpha1.ApplianceSpec) { s.RemoveLogDestination("siem"); s.RemoveLogDestination("otel") })
	a = getAppliance(t)
	err = r.deleteLogCollector(ctx)
	setLogShippingCondition(a, err)
	if err != nil {
		t.Fatalf("removal as the manager: %v", err)
	}
	for _, obj := range []client.Object{&appsv1.DaemonSet{}, &corev1.ConfigMap{}, &corev1.Secret{}, &corev1.ServiceAccount{}} {
		if collectorObject(t, obj) {
			t.Errorf("%T left after the last destination", obj)
		}
	}
	if meta.FindStatusCondition(a.Status.Conditions, v1alpha1.ConditionLogShippingApplied) != nil {
		t.Error("the condition stays without destinations")
	}
	if err := r.deleteLogCollector(ctx); err != nil {
		t.Fatalf("nothing to remove: %v", err)
	}
}

func TestReconcileRemovesTheCollector(t *testing.T) {
	ctx := context.Background()
	createAppliance(t, v1alpha1.ApplianceSpec{})
	r, _ := newReconciler(testClient, &fakeCluster{})
	editSpec(t, func(s *v1alpha1.ApplianceSpec) {
		s.SetLogDestination(v1alpha1.LogDestination{Name: "siem", Protocol: v1alpha1.LogProtocolSyslog, Endpoint: "siem.example.com:6514",
			Content: v1alpha1.LogContentEverything, CA: v1alpha1.LogCAAppliance})
	})
	if err := r.reconcileLogShipping(ctx, getAppliance(t)); err != nil {
		t.Fatal(err)
	}
	if !collectorObject(t, &appsv1.DaemonSet{}) {
		t.Fatal("the collector is not applied")
	}

	editSpec(t, func(s *v1alpha1.ApplianceSpec) { s.RemoveLogDestination("siem") })
	runReconcile(t, r)
	for _, obj := range []client.Object{&appsv1.DaemonSet{}, &corev1.ConfigMap{}, &corev1.Secret{}, &corev1.ServiceAccount{}} {
		if collectorObject(t, obj) {
			t.Errorf("%T left after the reconcile without destinations", obj)
		}
	}
}

func TestLogShippingSecretForAnotherServer(t *testing.T) {
	ctx := context.Background()
	createAppliance(t, v1alpha1.ApplianceSpec{})
	r, _ := newReconciler(testClient, &fakeCluster{})
	t.Cleanup(func() { _ = r.deleteLogCollector(ctx) })
	editSpec(t, func(s *v1alpha1.ApplianceSpec) {
		s.SetLogDestination(v1alpha1.LogDestination{Name: "otel", Protocol: v1alpha1.LogProtocolOTLPGRPC, Endpoint: "otel.example.com:4317",
			Content: v1alpha1.LogContentEverything, CA: v1alpha1.LogCAAppliance, Auth: v1alpha1.LogAuthBearer})
	})
	secret := func(server, token string) {
		writeSystemSecret(t, v1alpha1.DestinationSecretName("otel"), map[string][]byte{
			v1alpha1.LogSecretToken: []byte(token), v1alpha1.LogSecretServer: []byte(server),
		})
	}

	for name, server := range map[string]string{
		"another endpoint": "otlp-grpc old.example.com:4317",
		"another protocol": "syslog otel.example.com:4317",
		"no server":        "",
	} {
		secret(server, "t0ken")
		err := r.reconcileLogShipping(ctx, getAppliance(t))
		if err == nil || !strings.Contains(err.Error(), "the secret of log destination otel is for another server") {
			t.Fatalf("%s: %v, want the Secret refused", name, err)
		}
	}
	if collectorObject(t, &appsv1.DaemonSet{}) {
		t.Fatal("the collector is applied with the credentials of another server")
	}

	secret("otlp-grpc otel.example.com:4317", "t0ken")
	if err := r.reconcileLogShipping(ctx, getAppliance(t)); err != nil {
		t.Fatalf("a Secret for the destination's server: %v", err)
	}
	ds := &appsv1.DaemonSet{}
	if !collectorObject(t, ds) {
		t.Fatal("the collector is not applied")
	}
	first := ds.Spec.Template.Annotations[logship.ChecksumAnnotation]

	// A new token changes only the Secret's resource version, which rolls the collector.
	secret("otlp-grpc otel.example.com:4317", "an0ther")
	if err := r.reconcileLogShipping(ctx, getAppliance(t)); err != nil {
		t.Fatal(err)
	}
	if !collectorObject(t, ds) || ds.Spec.Template.Annotations[logship.ChecksumAnnotation] == first {
		t.Error("a changed Secret does not roll the collector")
	}
}

func TestLogShippingMissingSecret(t *testing.T) {
	createAppliance(t, v1alpha1.ApplianceSpec{})
	editSpec(t, func(s *v1alpha1.ApplianceSpec) {
		s.SetLogDestination(v1alpha1.LogDestination{Name: "otel", Protocol: v1alpha1.LogProtocolOTLPGRPC, Endpoint: "otel.example.com:4317",
			Content: v1alpha1.LogContentEverything, CA: v1alpha1.LogCAAppliance, Auth: v1alpha1.LogAuthBearer})
	})
	r, _ := newReconciler(testClient, &fakeCluster{})
	a := getAppliance(t)
	err := r.reconcileLogShipping(context.Background(), a)
	setLogShippingCondition(a, err)
	if err == nil {
		t.Fatal("a destination without its token is applied")
	}
	if cond := meta.FindStatusCondition(a.Status.Conditions, v1alpha1.ConditionLogShippingApplied); cond == nil || cond.Status != metav1.ConditionFalse {
		t.Errorf("condition %+v, want failed", cond)
	}
}

func TestTalosForwardsToTheCollector(t *testing.T) {
	if nodeconfig.LogForwardPort != logship.TalosPort {
		t.Fatalf("Talos forwards to %d, the collector listens on %d", nodeconfig.LogForwardPort, logship.TalosPort)
	}
}
