package hsm_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	otilm "github.com/OmniTrustILM/operator/api/v1alpha1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/managedfields"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	v1alpha1 "github.com/OmniTrustILM/appliance-ng/api/v1alpha1"
	"github.com/OmniTrustILM/appliance-ng/internal/hsm"
)

const yubiHSM corev1.ResourceName = "devic.es/yubihsm"

var podLabels = map[string]string{"app.kubernetes.io/instance": "hsm-yubi-1"}

// fakeTokens answers the token status of each profile from status.
type fakeTokens struct{ status map[string]string }

func (f *fakeTokens) Token(_ context.Context, _ *corev1.Pod, profile string) (string, error) {
	return f.status[profile], nil
}

// harness is a reconciler over a fake cluster with one USB profile on node n1, its ready Connector and one pod.
type harness struct {
	t      *testing.T
	c      client.Client
	r      *hsm.Reconciler
	now    time.Time
	tokens *fakeTokens
}

func newHarness(t *testing.T, profiles ...v1alpha1.HsmProfile) *harness {
	t.Helper()
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{clientgoscheme.AddToScheme, v1alpha1.AddToScheme, otilm.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	if len(profiles) == 0 {
		profiles = []v1alpha1.HsmProfile{usb("yubi-1", "n1.example.com")}
	}
	a := &v1alpha1.Appliance{ObjectMeta: metav1.ObjectMeta{Name: v1alpha1.ApplianceName, UID: "appliance-uid"}, Spec: *spec(profiles...)}
	// The deduced type converter alone: client-go's would refuse the NetworkPolicy's status the fake client adds.
	c := fake.NewClientBuilder().WithScheme(scheme).WithTypeConverters(managedfields.NewDeducedTypeConverter()).
		WithStatusSubresource(&v1alpha1.Appliance{}, &otilm.Connector{}, &corev1.Pod{}).
		WithObjects(a, node("n1", 1), &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{Name: "hsm-yubi-1", Namespace: hsm.Namespace},
			Spec:       appsv1.DeploymentSpec{Selector: &metav1.LabelSelector{MatchLabels: podLabels}},
		}).Build()
	h := &harness{t: t, c: c, now: time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC), tokens: &fakeTokens{status: map[string]string{}}}
	h.r = &hsm.Reconciler{Client: c, APIReader: c, Images: &images, Tokens: h.tokens, Now: func() time.Time { return h.now }}
	h.reconcile()
	h.connectorRunning("hsm-yubi-1")
	h.reconcile()
	return h
}

func node(name string, devices int64) *corev1.Node {
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Status: corev1.NodeStatus{Allocatable: corev1.ResourceList{
			yubiHSM: *resource.NewQuantity(devices, resource.DecimalSI),
		}},
	}
}

func (h *harness) reconcile() {
	h.t.Helper()
	res, err := h.r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKey{Name: v1alpha1.ApplianceName}})
	if err != nil {
		h.t.Fatalf("reconcile: %v", err)
	}
	if res.RequeueAfter <= 0 {
		h.t.Errorf("reconcile asks for no requeue; the token status is polled")
	}
}

func (h *harness) connectorRunning(name string) {
	h.t.Helper()
	c := &otilm.Connector{}
	if err := h.c.Get(context.Background(), client.ObjectKey{Namespace: hsm.Namespace, Name: name}, c); err != nil {
		h.t.Fatal(err)
	}
	c.Status.Phase = otilm.ConnectorPhaseRunning
	c.Status.ObservedGeneration = c.Generation
	if err := h.c.Status().Update(context.Background(), c); err != nil {
		h.t.Fatal(err)
	}
}

func (h *harness) setDevices(n int64) {
	h.t.Helper()
	kn := &corev1.Node{}
	if err := h.c.Get(context.Background(), client.ObjectKey{Name: "n1"}, kn); err != nil {
		h.t.Fatal(err)
	}
	kn.Status.Allocatable[yubiHSM] = *resource.NewQuantity(n, resource.DecimalSI)
	if err := h.c.Status().Update(context.Background(), kn); err != nil {
		h.t.Fatal(err)
	}
}

// pod creates the connector's pod, started now, whose broker is ready unless waiting carries its waiting state.
func (h *harness) pod(name string, waiting *corev1.ContainerStateWaiting) *corev1.Pod {
	h.t.Helper()
	ctx := context.Background()
	p := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: hsm.Namespace, Labels: podLabels},
		Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "connector"}, {Name: "broker-yubihsm"}}},
	}
	if err := h.c.Create(ctx, p); err != nil {
		h.t.Fatal(err)
	}
	broker := corev1.ContainerStatus{Name: "broker-yubihsm", Ready: waiting == nil}
	if waiting != nil {
		broker.State.Waiting = waiting
	} else {
		broker.State.Running = &corev1.ContainerStateRunning{StartedAt: metav1.Time{Time: h.now}}
	}
	p.Status = corev1.PodStatus{
		Phase:             corev1.PodRunning,
		StartTime:         &metav1.Time{Time: h.now},
		ContainerStatuses: []corev1.ContainerStatus{{Name: "connector", Ready: true}, broker},
		Conditions: []corev1.PodCondition{{
			Type: corev1.PodReady, Status: corev1.ConditionStatus(map[bool]string{true: "True", false: "False"}[waiting == nil]),
			LastTransitionTime: metav1.Time{Time: h.now},
		}},
	}
	if err := h.c.Status().Update(ctx, p); err != nil {
		h.t.Fatal(err)
	}
	return p
}

func (h *harness) exists(p *corev1.Pod) bool {
	h.t.Helper()
	err := h.c.Get(context.Background(), client.ObjectKeyFromObject(p), &corev1.Pod{})
	if err != nil && !apierrors.IsNotFound(err) {
		h.t.Fatal(err)
	}
	return err == nil
}

func (h *harness) status(name string) v1alpha1.HsmProfileStatus {
	h.t.Helper()
	a := &v1alpha1.Appliance{}
	if err := h.c.Get(context.Background(), client.ObjectKey{Name: v1alpha1.ApplianceName}, a); err != nil {
		h.t.Fatal(err)
	}
	for _, s := range a.Status.Hsm {
		if s.Name == name {
			return s
		}
	}
	h.t.Fatalf("no status of profile %s in %+v", name, a.Status.Hsm)
	return v1alpha1.HsmProfileStatus{}
}

var usbPathError = &corev1.ContainerStateWaiting{
	Reason:  "CreateContainerError",
	Message: `failed to generate container spec: lstat /dev/bus/usb/001/004: no such file or directory`,
}

func TestReconcilesTheConnectorsOfTheProfiles(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()

	ns := &corev1.Namespace{}
	if err := h.c.Get(ctx, client.ObjectKey{Name: hsm.Namespace}, ns); err != nil || ns.Labels["pod-security.kubernetes.io/enforce"] != "restricted" {
		t.Errorf("namespace %v, err %v; want ilm-hsm enforcing restricted", ns.Labels, err)
	}
	if err := h.c.Get(ctx, client.ObjectKey{Namespace: hsm.Namespace, Name: "hsm-connectors"}, &networkingv1.NetworkPolicy{}); err != nil {
		t.Errorf("network policy: %v", err)
	}
	c := &otilm.Connector{}
	if err := h.c.Get(ctx, client.ObjectKey{Namespace: hsm.Namespace, Name: "hsm-yubi-1"}, c); err != nil {
		t.Fatal(err)
	}
	if ref := metav1.GetControllerOf(c); ref == nil || ref.Name != v1alpha1.ApplianceName {
		t.Errorf("connector controller %v, want the Appliance", ref)
	}
	if got := h.status("yubi-1"); !got.Available || got.DevicePresent == nil || !*got.DevicePresent {
		t.Errorf("status %+v, want available with its device present", got)
	}

	// Removing the profile deletes its Connector, but none the manager does not control.
	a := &v1alpha1.Appliance{}
	if err := h.c.Get(ctx, client.ObjectKey{Name: v1alpha1.ApplianceName}, a); err != nil {
		t.Fatal(err)
	}
	foreign := &otilm.Connector{ObjectMeta: metav1.ObjectMeta{Name: "hsm-foreign", Namespace: hsm.Namespace}}
	if err := h.c.Create(ctx, foreign); err != nil {
		t.Fatal(err)
	}
	a.Spec.Hsm = nil
	if err := h.c.Update(ctx, a); err != nil {
		t.Fatal(err)
	}
	h.reconcile()
	if err := h.c.Get(ctx, client.ObjectKeyFromObject(c), &otilm.Connector{}); !apierrors.IsNotFound(err) {
		t.Errorf("connector of a removed profile: %v, want it deleted", err)
	}
	if err := h.c.Get(ctx, client.ObjectKeyFromObject(foreign), &otilm.Connector{}); err != nil {
		t.Errorf("a connector the manager does not control: %v, want it kept", err)
	}
	if err := h.c.Get(ctx, client.ObjectKey{Name: v1alpha1.ApplianceName}, a); err != nil || len(a.Status.Hsm) != 0 {
		t.Errorf("status %+v, err %v; want no HSM profiles", a.Status.Hsm, err)
	}
}

func TestOwnsOnlyItsConnectors(t *testing.T) {
	h := newHarness(t)
	other := &otilm.Connector{ObjectMeta: metav1.ObjectMeta{Name: "hsm-old", Namespace: hsm.Namespace}}
	a := &v1alpha1.Appliance{}
	if err := h.c.Get(context.Background(), client.ObjectKey{Name: v1alpha1.ApplianceName}, a); err != nil {
		t.Fatal(err)
	}
	if err := controllerutil.SetControllerReference(a, other, h.c.Scheme()); err != nil {
		t.Fatal(err)
	}
	if err := h.c.Create(context.Background(), other); err != nil {
		t.Fatal(err)
	}
	h.reconcile()
	if err := h.c.Get(context.Background(), client.ObjectKeyFromObject(other), &otilm.Connector{}); !apierrors.IsNotFound(err) {
		t.Errorf("a controlled connector of no profile: %v, want it deleted", err)
	}
}

func TestRecreatesPodAfterDeviceReplug(t *testing.T) {
	h := newHarness(t)
	p := h.pod("before", nil)

	h.setDevices(0)
	h.now = h.now.Add(time.Minute)
	h.reconcile()
	if got := h.status("yubi-1"); got.Available || got.DevicePresent == nil || *got.DevicePresent || got.Reason == "" {
		t.Errorf("status %+v, want unavailable without its device", got)
	}
	if !h.exists(p) {
		t.Fatal("the pod was recreated while the device is unplugged")
	}

	h.setDevices(1)
	h.now = h.now.Add(time.Minute)
	h.reconcile()
	if h.exists(p) {
		t.Fatal("the pod started before the re-plug was kept")
	}
	if got := h.status("yubi-1"); got.LastRecovery == nil || !got.LastRecovery.Time.Equal(h.now) {
		t.Errorf("last recovery %v, want %v", got.LastRecovery, h.now)
	}

	// The replacement started after the re-plug, so it stays.
	h.now = h.now.Add(time.Minute)
	after := h.pod("after", nil)
	h.reconcile()
	if !h.exists(after) {
		t.Error("the pod started after the re-plug was recreated")
	}
}

func TestRecreatesPodOnCreateContainerErrorUSBPath(t *testing.T) {
	h := newHarness(t)
	other := h.pod("other-error", &corev1.ContainerStateWaiting{Reason: "CreateContainerError", Message: "image config"})
	h.reconcile()
	if !h.exists(other) {
		t.Fatal("a pod failing for another reason was recreated")
	}
	if err := h.c.Delete(context.Background(), other); err != nil {
		t.Fatal(err)
	}

	p := h.pod("usb-error", usbPathError)
	h.reconcile()
	if h.exists(p) {
		t.Fatal("the pod that cannot open its USB path was kept")
	}
	if got := h.status("yubi-1"); got.LastRecovery == nil {
		t.Error("no last recovery recorded")
	}
}

// TestRecreatesAnUnreadyBrokerWithoutItsToken recreates the pod whose running broker fails its readiness probe because
// its token is missing, as after a re-plug the device count did not see.
func TestRecreatesAnUnreadyBrokerWithoutItsToken(t *testing.T) {
	h := newHarness(t)
	p := h.pod("p", nil)
	p.Status.ContainerStatuses[1].Ready = false
	p.Status.Conditions[0].Status = corev1.ConditionFalse
	if err := h.c.Status().Update(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	h.tokens.status["yubi-1"] = "DOWN"
	h.now = h.now.Add(time.Minute)
	h.reconcile()
	if h.exists(p) {
		t.Fatal("the pod whose unready broker publishes no token was kept")
	}
}

func TestRecreatesOnTokenNotPresent(t *testing.T) {
	h := newHarness(t)
	// A broker that is not ready yet publishes no token either.
	starting := h.pod("starting", &corev1.ContainerStateWaiting{Reason: "ContainerCreating"})
	h.tokens.status["yubi-1"] = "DOWN"
	h.reconcile()
	if !h.exists(starting) {
		t.Fatal("the pod whose broker is not ready was recreated")
	}
	if err := h.c.Delete(context.Background(), starting); err != nil {
		t.Fatal(err)
	}

	p := h.pod("p", nil)
	h.tokens.status["yubi-1"] = "UP"
	h.reconcile()
	if !h.exists(p) || h.status("yubi-1").Token != "UP" {
		t.Fatalf("pod kept %v, token %q; want the pod kept and the token UP", h.exists(p), h.status("yubi-1").Token)
	}

	h.tokens.status["yubi-1"] = "DOWN"
	h.reconcile()
	if !h.exists(p) {
		t.Fatal("the pod whose broker has just started was recreated")
	}
	h.now = h.now.Add(time.Minute)
	h.reconcile()
	if h.exists(p) {
		t.Fatal("the pod whose provider reports no token was kept")
	}
	if got := h.status("yubi-1"); got.Token != "DOWN" || got.Available {
		t.Errorf("status %+v, want token DOWN and unavailable", got)
	}
}

func TestBacksOffAfterRepeatedRecreation(t *testing.T) {
	h := newHarness(t)
	recreated := func(name string) bool {
		t.Helper()
		p := h.pod(name, usbPathError)
		h.reconcile()
		if h.exists(p) {
			if err := h.c.Delete(context.Background(), p); err != nil {
				t.Fatal(err)
			}
			return false
		}
		return true
	}
	if !recreated("p1") {
		t.Fatal("the first recreation was held back")
	}
	if recreated("p2") {
		t.Fatal("a second recreation at once was not held back")
	}
	h.now = h.now.Add(30 * time.Second)
	if !recreated("p3") {
		t.Fatal("the recreation after 30s was held back")
	}
	h.now = h.now.Add(30 * time.Second)
	if recreated("p4") {
		t.Fatal("the backoff did not double")
	}
	h.now = h.now.Add(30 * time.Second)
	if !recreated("p5") {
		t.Fatal("the recreation after 60s was held back")
	}

	// A pod that stays healthy long enough resets the backoff.
	healthy := h.pod("healthy", nil)
	h.reconcile()
	h.now = h.now.Add(15 * time.Minute)
	h.reconcile()
	if err := h.c.Delete(context.Background(), healthy); err != nil {
		t.Fatal(err)
	}
	if !recreated("p6") {
		t.Fatal("the first recreation after a healthy pod was held back")
	}
	h.now = h.now.Add(30 * time.Second)
	if !recreated("p7") {
		t.Fatal("the backoff was not reset by a healthy pod")
	}
}

func TestUnavailableWhenNodeLost(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	p := h.pod("p", usbPathError)
	if err := h.c.Delete(ctx, &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "n1"}}); err != nil {
		t.Fatal(err)
	}
	h.reconcile()
	if got := h.status("yubi-1"); got.Available || got.Reason == "" {
		t.Errorf("status %+v, want unavailable with a reason", got)
	}
	if !h.exists(p) {
		t.Error("the pod of a lost node was recreated")
	}
	c := &otilm.Connector{}
	if err := h.c.Get(ctx, client.ObjectKey{Namespace: hsm.Namespace, Name: "hsm-yubi-1"}, c); err != nil {
		t.Fatal(err)
	}
	if c.Spec.NodeSelector[corev1.LabelHostname] != "n1" {
		t.Errorf("node selector %v, want the connector left on n1", c.Spec.NodeSelector)
	}

	// A node gone from the spec reads unavailable too.
	a := &v1alpha1.Appliance{}
	if err := h.c.Get(ctx, client.ObjectKey{Name: v1alpha1.ApplianceName}, a); err != nil {
		t.Fatal(err)
	}
	a.Spec.Cluster.Nodes = a.Spec.Cluster.Nodes[1:]
	if err := h.c.Update(ctx, a); err != nil {
		t.Fatal(err)
	}
	if err := h.c.Create(ctx, node("n1", 1)); err != nil {
		t.Fatal(err)
	}
	h.reconcile()
	if got := h.status("yubi-1"); got.Available || got.Reason == "" {
		t.Errorf("status %+v, want unavailable with a reason", got)
	}
	if !h.exists(p) {
		t.Error("the pod of a node gone from the spec was recreated")
	}
}

func TestProfileWithoutImagesReadsNotRendered(t *testing.T) {
	h := newHarness(t)
	h.r.Images = nil
	a := &v1alpha1.Appliance{}
	if err := h.c.Get(context.Background(), client.ObjectKey{Name: v1alpha1.ApplianceName}, a); err != nil {
		t.Fatal(err)
	}
	a.Spec.Hsm = []v1alpha1.HsmProfile{network("soft", "")}
	if err := h.c.Update(context.Background(), a); err != nil {
		t.Fatal(err)
	}
	h.reconcile()
	if got := h.status("soft"); got.Available || got.Reason != hsm.ReasonNotRendered || got.DevicePresent != nil {
		t.Errorf("status %+v, want not rendered and no device", got)
	}
}

func TestBackoffSurvivesARestart(t *testing.T) {
	h := newHarness(t)
	first := h.pod("first", usbPathError)
	h.reconcile()
	if h.exists(first) {
		t.Fatal("the first recreation was held back")
	}

	// A new leader knows the last recreation only from the status.
	h.r = &hsm.Reconciler{Client: h.c, APIReader: h.c, Images: &images, Tokens: h.tokens, Now: func() time.Time { return h.now }}
	second := h.pod("second", usbPathError)
	h.reconcile()
	if !h.exists(second) {
		t.Fatal("a restarted reconciler recreated the pod again at once")
	}
	h.now = h.now.Add(30 * time.Second)
	h.reconcile()
	if h.exists(second) {
		t.Fatal("the recreation after the backoff was held back")
	}
}

// TestUnavailableWhileTheNodeIsDrained reads a profile unavailable while the operator reports its connector without a
// ready pod, as it does while a system update drains and reboots the profile's node.
func TestUnavailableWhileTheNodeIsDrained(t *testing.T) {
	h := newHarness(t)
	h.pod("p", nil)
	h.tokens.status["yubi-1"] = "UP"
	h.reconcile()
	if got := h.status("yubi-1"); !got.Available {
		t.Fatalf("status %+v, want available before the drain", got)
	}
	c := &otilm.Connector{}
	if err := h.c.Get(context.Background(), client.ObjectKey{Namespace: hsm.Namespace, Name: "hsm-yubi-1"}, c); err != nil {
		t.Fatal(err)
	}
	c.Status.Phase = otilm.ConnectorPhaseFailed
	if err := h.c.Status().Update(context.Background(), c); err != nil {
		t.Fatal(err)
	}
	h.reconcile()
	if got := h.status("yubi-1"); got.Available || got.Reason != hsm.ReasonConnectorNotReady {
		t.Errorf("status %+v, want unavailable with %s", got, hsm.ReasonConnectorNotReady)
	}
}

// TestReplugSeenAcrossALeaderChange recreates the pod when the device was seen missing by the previous leader and is
// back before the new leader's first pass.
func TestReplugSeenAcrossALeaderChange(t *testing.T) {
	h := newHarness(t)
	p := h.pod("before", nil)
	h.setDevices(0)
	h.now = h.now.Add(time.Minute)
	h.reconcile()

	h.r = &hsm.Reconciler{Client: h.c, APIReader: h.c, Images: &images, Tokens: h.tokens, Now: func() time.Time { return h.now }}
	h.setDevices(1)
	h.now = h.now.Add(time.Minute)
	h.reconcile()
	if h.exists(p) {
		t.Fatal("the pod started before the re-plug was kept by the new leader")
	}
}

// TestNoRecreationWhileTheDeviceIsAbsent keeps the pod while its device is missing, though its container cannot open
// the device node or its provider reports no token: a new pod could not get the device either.
func TestNoRecreationWhileTheDeviceIsAbsent(t *testing.T) {
	for name, waiting := range map[string]*corev1.ContainerStateWaiting{"device node missing": usbPathError, "token down": nil} {
		h := newHarness(t)
		h.setDevices(0)
		h.tokens.status["yubi-1"] = "DOWN"
		p := h.pod("p", waiting)
		h.reconcile()
		if !h.exists(p) {
			t.Errorf("%s: the pod was recreated while the device is absent", name)
		}
		if got := h.status("yubi-1"); got.LastRecovery != nil {
			t.Errorf("%s: last recovery %v, want none", name, got.LastRecovery)
		}
	}
}

// TestStatusOfAProfileChangedMeanwhileIsNotWritten drops the observation of a profile whose settings changed between
// the observation and the status write: its new pod is observed by the next pass.
func TestStatusOfAProfileChangedMeanwhileIsNotWritten(t *testing.T) {
	h := newHarness(t, usb("yubi-1", "n1.example.com"), network("soft", ""))
	ctx := context.Background()
	gets := 0
	h.r.Client = interceptor.NewClient(h.c.(client.WithWatch), interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*v1alpha1.Appliance); ok {
				// The status write reads the Appliance second; yubi-1 moves to n2 before it does.
				if gets++; gets == 2 {
					a := &v1alpha1.Appliance{}
					if err := c.Get(ctx, key, a); err != nil {
						return err
					}
					a.Spec.Hsm[0].Node = "n2.example.com"
					if err := c.Update(ctx, a); err != nil {
						return err
					}
				}
			}
			return c.Get(ctx, key, obj, opts...)
		},
	})
	a := &v1alpha1.Appliance{}
	if err := h.c.Get(ctx, client.ObjectKey{Name: v1alpha1.ApplianceName}, a); err != nil {
		t.Fatal(err)
	}
	a.Status.Hsm = nil
	if err := h.c.Status().Update(ctx, a); err != nil {
		t.Fatal(err)
	}
	h.pod("p", nil)
	h.tokens.status["yubi-1"] = "UP"
	h.reconcile()
	if err := h.c.Get(ctx, client.ObjectKey{Name: v1alpha1.ApplianceName}, a); err != nil {
		t.Fatal(err)
	}
	if len(a.Status.Hsm) != 1 || a.Status.Hsm[0].Name != "soft" {
		t.Errorf("status %+v, want only the unchanged profile soft", a.Status.Hsm)
	}
}

// TestAFailedObservationKeepsTheOthers writes the status of the profiles that were observed, with the recovery of
// one, when another profile cannot be observed; that one keeps its previous status.
func TestAFailedObservationKeepsTheOthers(t *testing.T) {
	h := newHarness(t, network("soft", ""), usb("yubi-1", "n1.example.com"))
	h.r.APIReader = interceptor.NewClient(h.c.(client.WithWatch), interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*otilm.Connector); ok && key.Name == "hsm-soft" {
				return errors.New("api server unavailable")
			}
			return c.Get(ctx, key, obj, opts...)
		},
	})
	before := h.status("soft")
	p := h.pod("p", usbPathError)
	_, err := h.r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKey{Name: v1alpha1.ApplianceName}})
	if err == nil {
		t.Fatal("want the failed observation reported")
	}
	if h.exists(p) {
		t.Fatal("the pod of the observed profile was not recreated")
	}
	if got := h.status("yubi-1"); got.LastRecovery == nil || !got.LastRecovery.Time.Equal(h.now) {
		t.Errorf("status %+v, want the recovery recorded", got)
	}
	if got := h.status("soft"); !equality.Semantic.DeepEqual(got, before) {
		t.Errorf("status of soft %+v, want the previous %+v", got, before)
	}
}

// TestASoftHSMProfileFollowsItsPINSecret renders a new Connector for a SoftHSM profile whose PIN Secret was created
// anew, as when the profile is removed and added again under its name, or whose PIN a restore wrote into the Secret:
// the old pod would keep its token and PIN.
func TestASoftHSMProfileFollowsItsPINSecret(t *testing.T) {
	soft := network("soft-1", "")
	soft.SecretRef = "hsm-soft-1-pin"
	h := newHarness(t, usb("yubi-1", "n1.example.com"), soft)
	rendered := func() string {
		t.Helper()
		h.reconcile()
		c := &otilm.Connector{}
		if err := h.c.Get(context.Background(), client.ObjectKey{Namespace: hsm.Namespace, Name: "hsm-soft-1"}, c); err != nil {
			t.Fatal(err)
		}
		for _, e := range c.Spec.Sidecars[0].Env {
			if e.Name == "SOFTHSM_PIN_SECRET_VERSION" {
				return e.Value
			}
		}
		t.Fatal("the sidecar names no PIN Secret version")
		return ""
	}
	key := client.ObjectKey{Namespace: hsm.Namespace, Name: soft.SecretRef}
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: key.Namespace, Name: key.Name, UID: "secret-1"}, Data: map[string][]byte{"pin": []byte("1")}}
	if err := h.c.Create(context.Background(), secret); err != nil {
		t.Fatal(err)
	}
	first := rendered()
	if !strings.HasPrefix(first, "secret-1/") {
		t.Errorf("sidecar names PIN Secret version %q, want one of secret-1", first)
	}
	secret.Data["pin"] = []byte("2")
	if err := h.c.Update(context.Background(), secret); err != nil {
		t.Fatal(err)
	}
	restored := rendered()
	if !strings.HasPrefix(restored, "secret-1/") || restored == first {
		t.Errorf("after the PIN changed the sidecar names %q, want another version of secret-1 than %q", restored, first)
	}
	if err := h.c.Delete(context.Background(), secret); err != nil {
		t.Fatal(err)
	}
	if err := h.c.Create(context.Background(), &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: key.Namespace, Name: key.Name, UID: "secret-2"}}); err != nil {
		t.Fatal(err)
	}
	if got := rendered(); !strings.HasPrefix(got, "secret-2/") {
		t.Errorf("after the Secret was created anew the sidecar names %q, want a version of secret-2", got)
	}
}

// TestAnNShieldProfileKeepsItsKeyData creates the key data claim of an nShield profile, which no owner deletes, and
// keeps it once the profile is removed: it holds the profile's key blobs. The broker follows its files Secret.
func TestAnNShieldProfileKeepsItsKeyData(t *testing.T) {
	ctx := context.Background()
	shield := vendorProfile(v1alpha1.HsmVendorNShield)
	h := newHarness(t, usb("yubi-1", "n1.example.com"), shield)
	files := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: hsm.Namespace, Name: shield.FilesRef, UID: "files-1"}}
	if err := h.c.Create(ctx, files); err != nil {
		t.Fatal(err)
	}
	h.reconcile()

	claim := &corev1.PersistentVolumeClaim{}
	if err := h.c.Get(ctx, client.ObjectKey{Namespace: hsm.Namespace, Name: "hsm-a-kmdata"}, claim); err != nil {
		t.Fatalf("the key data claim: %v", err)
	}
	if len(claim.OwnerReferences) != 0 {
		t.Errorf("claim owners %v, want none: removing the profile must not delete its key blobs", claim.OwnerReferences)
	}
	c := &otilm.Connector{}
	if err := h.c.Get(ctx, client.ObjectKey{Namespace: hsm.Namespace, Name: "hsm-a"}, c); err != nil {
		t.Fatal(err)
	}
	if env := envOf(c.Spec.Sidecars[0]); !strings.HasPrefix(env["PKCS11_VENDOR_FILES_VERSION"].Value, "files-1/") {
		t.Errorf("broker env %v, want the version of the files Secret", c.Spec.Sidecars[0].Env)
	}

	a := &v1alpha1.Appliance{}
	if err := h.c.Get(ctx, client.ObjectKey{Name: v1alpha1.ApplianceName}, a); err != nil {
		t.Fatal(err)
	}
	a.Spec.Hsm = a.Spec.Hsm[:1]
	if err := h.c.Update(ctx, a); err != nil {
		t.Fatal(err)
	}
	h.reconcile()
	if err := h.c.Get(ctx, client.ObjectKey{Namespace: hsm.Namespace, Name: "hsm-a"}, c); !apierrors.IsNotFound(err) {
		t.Errorf("connector of the removed profile: %v, want it deleted", err)
	}
	if err := h.c.Get(ctx, client.ObjectKeyFromObject(claim), claim); err != nil {
		t.Errorf("key data claim of the removed profile: %v, want it kept", err)
	}
}

// hsmSecret creates the Secret name in the HSM namespace with labels, marked unreferenced at since unless it is zero.
func (h *harness) hsmSecret(name string, labels map[string]string, since time.Time) {
	h.t.Helper()
	s := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: hsm.Namespace, Name: name, Labels: labels}, Data: map[string][]byte{"pin": []byte("1")}}
	if !since.IsZero() {
		s.Annotations = map[string]string{hsm.UnreferencedAnnotation: since.UTC().Format(time.RFC3339)}
	}
	if err := h.c.Create(context.Background(), s); err != nil {
		h.t.Fatal(err)
	}
}

// secret reads the Secret name in the HSM namespace; nil when it does not exist.
func (h *harness) secret(name string) *corev1.Secret {
	h.t.Helper()
	s := &corev1.Secret{}
	err := h.c.Get(context.Background(), client.ObjectKey{Namespace: hsm.Namespace, Name: name}, s)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		h.t.Fatal(err)
	}
	return s
}

// requeue runs a pass and returns when it asks for the next.
func (h *harness) requeue() time.Duration {
	h.t.Helper()
	res, err := h.r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKey{Name: v1alpha1.ApplianceName}})
	if err != nil {
		h.t.Fatalf("reconcile: %v", err)
	}
	return res.RequeueAfter
}

// TestSweepsAnUnreferencedSecretAfterTheGrace keeps a marked, unreferenced PIN or vendor files Secret while the pods of
// its connector may still run, requeues for its deletion and deletes it after the grace. A Secret the API did not
// write, or did not mark, stays.
func TestSweepsAnUnreferencedSecretAfterTheGrace(t *testing.T) {
	h := newHarness(t)
	pin, files := map[string]string{hsm.PINLabel: "true"}, map[string]string{hsm.FilesLabel: "true"}
	h.hsmSecret("hsm-old-pin", pin, h.now)
	h.hsmSecret("hsm-old-f12345678", files, h.now.Add(time.Minute))
	h.hsmSecret("hsm-stray-pin", pin, time.Time{})
	h.hsmSecret("custom", nil, h.now)

	h.now = h.now.Add(7*time.Minute + 40*time.Second)
	if got := h.requeue(); got != 20*time.Second {
		t.Errorf("requeue after %v, want 20s, when the first deletion is due", got)
	}
	if h.secret("hsm-old-pin") == nil || h.secret("hsm-old-f12345678") == nil {
		t.Fatal("a Secret was deleted before the grace of the connector pods")
	}

	h.now = h.now.Add(20 * time.Second)
	if got := h.requeue(); got != 30*time.Second {
		t.Errorf("requeue after %v, want the poll period, sooner than the second deletion", got)
	}
	if h.secret("hsm-old-pin") != nil {
		t.Error("the marked, unreferenced PIN Secret was not deleted after the grace")
	}
	if h.secret("hsm-old-f12345678") == nil {
		t.Error("the files Secret was deleted before its own grace")
	}

	h.now = h.now.Add(time.Minute)
	if got := h.requeue(); got != 30*time.Second {
		t.Errorf("requeue after %v, want the poll period, with no deletion pending", got)
	}
	if h.secret("hsm-old-f12345678") != nil {
		t.Error("the marked, unreferenced files Secret was not deleted after the grace")
	}
	if h.secret("hsm-stray-pin") == nil || h.secret("custom") == nil {
		t.Error("an unmarked Secret or one the API did not write was deleted")
	}
}

// TestAReferencedSecretLosesItsMark clears the mark of a Secret a profile references again, which then stays.
func TestAReferencedSecretLosesItsMark(t *testing.T) {
	soft := network("soft-1", "")
	soft.SecretRef = "hsm-soft-1-pin"
	h := newHarness(t, usb("yubi-1", "n1.example.com"), soft)
	h.hsmSecret(soft.SecretRef, map[string]string{hsm.PINLabel: "true"}, h.now)

	h.reconcile()
	if s := h.secret(soft.SecretRef); s == nil || s.Annotations[hsm.UnreferencedAnnotation] != "" {
		t.Fatalf("the referenced Secret %+v keeps its mark", s)
	}
	h.now = h.now.Add(time.Hour)
	h.reconcile()
	if h.secret(soft.SecretRef) == nil {
		t.Error("the referenced Secret was deleted")
	}
}

// TestNoSweepWhileARestoreRuns leaves the Secrets alone while a restore writes them and the profiles that reference
// them.
func TestNoSweepWhileARestoreRuns(t *testing.T) {
	h := newHarness(t)
	h.hsmSecret("hsm-old-pin", map[string]string{hsm.PINLabel: "true"}, h.now)
	a := &v1alpha1.Appliance{}
	if err := h.c.Get(context.Background(), client.ObjectKey{Name: v1alpha1.ApplianceName}, a); err != nil {
		t.Fatal(err)
	}
	a.Status.Restore = &v1alpha1.RestoreStatus{Backup: "b", Step: v1alpha1.RestoreStepSecrets}
	if err := h.c.Status().Update(context.Background(), a); err != nil {
		t.Fatal(err)
	}
	h.now = h.now.Add(time.Hour)
	h.reconcile()
	if h.secret("hsm-old-pin") == nil {
		t.Error("a Secret was deleted while a restore runs")
	}
}

// TestKeepsASecretALiveConsumerReferences keeps a due, marked Secret while a pod or a Deployment template in the HSM
// namespace references it, requeues at the poll period and deletes it once they are gone.
func TestKeepsASecretALiveConsumerReferences(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	h.hsmSecret("hsm-old-pin", map[string]string{hsm.PINLabel: "true"}, h.now)
	h.hsmSecret("hsm-old-f12345678", map[string]string{hsm.FilesLabel: "true"}, h.now)
	h.hsmSecret("hsm-projected-pin", map[string]string{hsm.PINLabel: "true"}, h.now)
	h.hsmSecret("hsm-envfrom-pin", map[string]string{hsm.PINLabel: "true"}, h.now)
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "hsm-old-0", Namespace: hsm.Namespace},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: "broker", Env: []corev1.EnvVar{{Name: "PIN", ValueFrom: &corev1.EnvVarSource{
				SecretKeyRef: &corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: "hsm-old-pin"}, Key: hsm.PINKey},
			}}}}},
			Volumes: []corev1.Volume{{Name: "projected", VolumeSource: corev1.VolumeSource{Projected: &corev1.ProjectedVolumeSource{
				Sources: []corev1.VolumeProjection{{Secret: &corev1.SecretProjection{LocalObjectReference: corev1.LocalObjectReference{Name: "hsm-projected-pin"}}}},
			}}}},
		},
	}
	deploy := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "hsm-old", Namespace: hsm.Namespace},
		Spec: appsv1.DeploymentSpec{
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "hsm-old"}},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "hsm-old"}},
				Spec: corev1.PodSpec{
					InitContainers: []corev1.Container{{Name: "init", EnvFrom: []corev1.EnvFromSource{{
						SecretRef: &corev1.SecretEnvSource{LocalObjectReference: corev1.LocalObjectReference{Name: "hsm-envfrom-pin"}},
					}}}},
					Containers: []corev1.Container{{Name: "broker"}},
					Volumes: []corev1.Volume{{Name: "files", VolumeSource: corev1.VolumeSource{
						Secret: &corev1.SecretVolumeSource{SecretName: "hsm-old-f12345678"},
					}}},
				},
			},
		},
	}
	for _, o := range []client.Object{pod, deploy} {
		if err := h.c.Create(ctx, o); err != nil {
			t.Fatal(err)
		}
	}

	h.now = h.now.Add(time.Hour)
	if got := h.requeue(); got != 30*time.Second {
		t.Errorf("requeue after %v, want the poll period while the Secrets are in use", got)
	}
	consumed := []string{"hsm-old-pin", "hsm-old-f12345678", "hsm-projected-pin", "hsm-envfrom-pin"}
	for _, name := range consumed {
		if s := h.secret(name); s == nil || s.Annotations[hsm.UnreferencedAnnotation] == "" {
			t.Errorf("secret %s = %+v, want it kept with its mark while a consumer references it", name, s)
		}
	}

	for _, o := range []client.Object{pod, deploy} {
		if err := h.c.Delete(ctx, o); err != nil {
			t.Fatal(err)
		}
	}
	h.reconcile()
	for _, name := range consumed {
		if h.secret(name) != nil {
			t.Errorf("secret %s was kept after its consumers were gone", name)
		}
	}
}

// sweepErr runs a pass and returns its error.
func (h *harness) sweepErr() error {
	h.t.Helper()
	_, err := h.r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKey{Name: v1alpha1.ApplianceName}})
	return err
}

// TestMarkUnreferenced marks the unmarked PIN and vendor files Secrets no profile references, keeps an earlier mark
// and leaves a referenced Secret unmarked.
func TestMarkUnreferenced(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	pin := map[string]string{hsm.PINLabel: "true"}
	soft := network("soft-1", "")
	soft.SecretRef = "hsm-soft-1-pin"
	h.hsmSecret(soft.SecretRef, pin, time.Time{})
	h.hsmSecret("hsm-old-pin", pin, time.Time{})
	h.hsmSecret("hsm-old-f12345678", map[string]string{hsm.FilesLabel: "true"}, h.now.Add(-time.Hour))

	if err := hsm.MarkUnreferenced(ctx, h.c, h.c, []v1alpha1.HsmProfile{soft}, h.now); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{
		soft.SecretRef:      "",
		"hsm-old-pin":       h.now.Format(time.RFC3339),
		"hsm-old-f12345678": h.now.Add(-time.Hour).Format(time.RFC3339),
	} {
		if got := h.secret(name).Annotations[hsm.UnreferencedAnnotation]; got != want {
			t.Errorf("mark of %s %q, want %q", name, got, want)
		}
	}
}

// TestMarkUnreferencedReportsItsFailures returns the failure to list the Secrets and to mark one.
func TestMarkUnreferencedReportsItsFailures(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	h.hsmSecret("hsm-old-pin", map[string]string{hsm.PINLabel: "true"}, time.Time{})
	failing := interceptor.NewClient(h.c.(client.WithWatch), interceptor.Funcs{
		List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
			return errors.New("api server unavailable")
		},
		Update: func(context.Context, client.WithWatch, client.Object, ...client.UpdateOption) error {
			return errors.New("api server unavailable")
		},
	})
	if err := hsm.MarkUnreferenced(ctx, failing, h.c, nil, h.now); err == nil || !strings.Contains(err.Error(), "list secrets") {
		t.Errorf("error %v, want the failed list", err)
	}
	if err := hsm.MarkUnreferenced(ctx, h.c, failing, nil, h.now); err == nil || !strings.Contains(err.Error(), "mark secret") {
		t.Errorf("error %v, want the failed mark", err)
	}
}

// TestASecretRewrittenSinceTheListSurvives leaves a Secret written between the list and the deletion for the next
// pass.
func TestASecretRewrittenSinceTheListSurvives(t *testing.T) {
	h := newHarness(t)
	h.hsmSecret("hsm-old-pin", map[string]string{hsm.PINLabel: "true"}, h.now)
	h.r.APIReader = interceptor.NewClient(h.c.(client.WithWatch), interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if err := c.List(ctx, list, opts...); err != nil {
				return err
			}
			if _, ok := list.(*corev1.SecretList); ok {
				s := h.secret("hsm-old-pin")
				s.Data["pin"] = []byte("2")
				return c.Update(ctx, s)
			}
			return nil
		},
	})
	h.now = h.now.Add(time.Hour)
	h.reconcile()
	if h.secret("hsm-old-pin") == nil {
		t.Error("a Secret written since the list was deleted")
	}
}

// TestAnUnreadableMarkKeepsTheSecret leaves a Secret whose mark is not a time.
func TestAnUnreadableMarkKeepsTheSecret(t *testing.T) {
	h := newHarness(t)
	s := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: hsm.Namespace, Name: "hsm-old-pin",
		Labels: map[string]string{hsm.PINLabel: "true"}, Annotations: map[string]string{hsm.UnreferencedAnnotation: "yesterday"}}}
	if err := h.c.Create(context.Background(), s); err != nil {
		t.Fatal(err)
	}
	h.now = h.now.Add(time.Hour)
	h.reconcile()
	if h.secret("hsm-old-pin") == nil {
		t.Error("a Secret with an unreadable mark was deleted")
	}
}

// TestSweepReportsItsFailures returns the failure to list the Secrets, to read the Appliance, to list the pods or the
// Deployments, to clear a mark and to delete a Secret.
func TestSweepReportsItsFailures(t *testing.T) {
	unavailable := errors.New("api server unavailable")
	soft := network("soft-1", "")
	soft.SecretRef = "hsm-soft-1-pin"
	for _, tc := range []struct {
		name          string
		reader, write interceptor.Funcs
		want          string
	}{
		{"list", interceptor.Funcs{List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if _, ok := list.(*corev1.SecretList); ok {
				return unavailable
			}
			return c.List(ctx, list, opts...)
		}}, interceptor.Funcs{}, "list secrets"},
		{"appliance", interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*v1alpha1.Appliance); ok {
				return unavailable
			}
			return c.Get(ctx, key, obj, opts...)
		}}, interceptor.Funcs{}, "read the Appliance"},
		{"pods", interceptor.Funcs{List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if _, ok := list.(*corev1.PodList); ok {
				return unavailable
			}
			return c.List(ctx, list, opts...)
		}}, interceptor.Funcs{}, "list the pods in"},
		{"deployments", interceptor.Funcs{List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if _, ok := list.(*appsv1.DeploymentList); ok {
				return unavailable
			}
			return c.List(ctx, list, opts...)
		}}, interceptor.Funcs{}, "list the deployments in"},
		{"unmark", interceptor.Funcs{}, interceptor.Funcs{Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			if _, ok := obj.(*corev1.Secret); ok {
				return unavailable
			}
			return c.Update(ctx, obj, opts...)
		}}, "unmark secret"},
		{"delete", interceptor.Funcs{}, interceptor.Funcs{Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			if _, ok := obj.(*corev1.Secret); ok {
				return unavailable
			}
			return c.Delete(ctx, obj, opts...)
		}}, "delete secret"},
	} {
		h := newHarness(t, usb("yubi-1", "n1.example.com"), soft)
		pin := map[string]string{hsm.PINLabel: "true"}
		h.hsmSecret(soft.SecretRef, pin, h.now)
		h.hsmSecret("hsm-old-pin", pin, h.now)
		h.r.APIReader = interceptor.NewClient(h.c.(client.WithWatch), tc.reader)
		h.r.Client = interceptor.NewClient(h.c.(client.WithWatch), tc.write)
		h.now = h.now.Add(time.Hour)
		if err := h.sweepErr(); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: error %v, want %q", tc.name, err, tc.want)
		}
	}
}

// TestSerialDeviceMustBePresent: a profile with a serial needs the device of its serial, not just any YubiHSM.
func TestSerialDeviceMustBePresent(t *testing.T) {
	h := newHarness(t, serialUSB("yubi-1", "n1.example.com", "0012345678"))
	if got := h.status("yubi-1"); got.Available || got.DevicePresent == nil || *got.DevicePresent {
		t.Errorf("status %+v, want unavailable while its node advertises no device of its serial", got)
	}
}
