package hsm

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	otilm "github.com/OmniTrustILM/operator/api/v1alpha1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	v1alpha1 "github.com/OmniTrustILM/appliance-ng/api/v1alpha1"
	"github.com/OmniTrustILM/appliance-ng/internal/kube"
	"github.com/OmniTrustILM/appliance-ng/internal/release"
)

const (
	// pollPeriod is how often the token status is read and the profiles are checked again.
	pollPeriod = 30 * time.Second
	// A pod is recreated at once, then no sooner than backoffBase after the last recreation, doubling up to
	// backoffCap. A pod that has been ready for healthyAfter resets the backoff.
	backoffBase  = 30 * time.Second
	backoffCap   = 10 * time.Minute
	healthyAfter = 10 * time.Minute
	// tokenGrace is how long a broker runs before its missing token counts: a starting broker publishes none yet.
	tokenGrace = time.Minute
	// tokenDown is the provider's health status of a profile whose broker publishes no token.
	tokenDown = "DOWN"
	// usbPath names the USB device nodes; a container that cannot open its device node fails to be created.
	usbPath = "/dev/bus/usb"
)

// Reasons of HsmProfileStatus.
const (
	ReasonNotRendered       = "NotRendered"
	ReasonNodeNotInSpec     = "NodeNotInSpec"
	ReasonNodeNotInCluster  = "NodeNotInCluster"
	ReasonDeviceAbsent      = "DeviceAbsent"
	ReasonConnectorNotReady = "ConnectorNotReady"
	ReasonTokenNotPresent   = "TokenNotPresent"
)

// TokenReader reads the provider's status of a profile's token from a pod of its connector.
type TokenReader interface {
	Token(ctx context.Context, pod *corev1.Pod, profile string) (string, error)
}

// Reconciler keeps one Connector per HSM profile of the Appliance in the HSM namespace, with the namespace and its
// NetworkPolicy, deletes the Connectors it controls whose profile was removed, and records each profile's state in
// the status. It recreates the pod of a USB profile whose device was re-plugged, whose container cannot open its
// USB device node, or whose provider reports no token, with backoff. A profile whose node is gone is reported and
// left as rendered. The Appliance is reconciled one pass at a time, so the recovery state needs no lock.
type Reconciler struct {
	Client client.Client
	// APIReader reads the Connectors, Deployments and pods, which the cache does not hold.
	APIReader client.Reader
	// Images are the release's HSM images; nil when the release has none.
	Images *release.HsmImages
	Tokens TokenReader
	Now    func() time.Time

	recovery map[string]*recovery
}

// recovery is the recreation state of one profile; it is kept in memory, the last recreation also in the status.
type recovery struct {
	last  time.Time
	delay time.Duration
	// absent is set while the device is seen missing; returned is when it was seen back.
	absent   bool
	returned time.Time
}

func (s *recovery) allowed(now time.Time) bool {
	return s.last.IsZero() || now.Sub(s.last) >= s.delay
}

func (s *recovery) recreated(now time.Time) {
	s.last, s.delay, s.returned = now, min(max(2*s.delay, backoffBase), backoffCap), time.Time{}
}

func (s *recovery) observeDevice(present bool, now time.Time) {
	switch {
	case !present:
		s.absent = true
	case s.absent:
		s.absent, s.returned = false, now
	}
}

// SetupWithManager watches the Appliance's spec and the nodes' devices; the pass repeats every pollPeriod.
func (r *Reconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		Named("hsm").
		For(&v1alpha1.Appliance{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Watches(&corev1.Node{}, handler.EnqueueRequestsFromMapFunc(applianceRequest), builder.WithPredicates(deviceChanged{})).
		Complete(r)
}

func applianceRequest(context.Context, client.Object) []reconcile.Request {
	return []reconcile.Request{{NamespacedName: client.ObjectKey{Name: v1alpha1.ApplianceName}}}
}

// deviceChanged lets through the node updates that change the YubiHSMs the node advertises, of any device or by serial.
type deviceChanged struct{ predicate.Funcs }

func (deviceChanged) Update(e event.UpdateEvent) bool {
	before, ok1 := e.ObjectOld.(*corev1.Node)
	after, ok2 := e.ObjectNew.(*corev1.Node)
	return !ok1 || !ok2 || !maps.Equal(devices(before), devices(after))
}

// devices is the number of each YubiHSM resource n advertises.
func devices(n *corev1.Node) map[corev1.ResourceName]int64 {
	out := map[corev1.ResourceName]int64{}
	for name, q := range n.Status.Allocatable {
		if strings.HasPrefix(string(name), string(yubiHSMResource)) {
			out[name] = q.Value()
		}
	}
	return out
}

// Reconcile applies the profiles' Connectors, recovers their pods, records their state and sweeps the Secrets no
// profile references any more.
func (r *Reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	a := &v1alpha1.Appliance{}
	if err := r.Client.Get(ctx, req.NamespacedName, a); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	failed, err := r.applyConnectors(ctx, a)
	if err != nil {
		return ctrl.Result{}, err
	}
	previous := map[string]v1alpha1.HsmProfileStatus{}
	for _, s := range a.Status.Hsm {
		previous[s.Name] = s
	}
	// The recovery state of a removed profile is dropped.
	kept := map[string]*recovery{}
	for _, p := range a.Spec.Hsm {
		kept[p.Name] = r.recoveryOf(p.Name, previous[p.Name])
	}
	r.recovery = kept
	// A profile that cannot be observed keeps its previous status; the others, a recovery included, are recorded.
	var statuses []v1alpha1.HsmProfileStatus
	var errs []error
	for _, p := range a.Spec.Hsm {
		s, err := r.observe(ctx, a, p, previous[p.Name], failed[p.Name])
		if err != nil {
			errs = append(errs, fmt.Errorf("hsm profile %s: %w", p.Name, err))
			if prev, ok := previous[p.Name]; ok {
				statuses = append(statuses, prev)
			}
			continue
		}
		statuses = append(statuses, s)
	}
	if err := r.writeStatus(ctx, a.Spec.Hsm, statuses); err != nil {
		errs = append(errs, err)
	}
	next, err := r.sweepSecrets(ctx)
	if err != nil {
		errs = append(errs, err)
	}
	if len(errs) > 0 {
		return ctrl.Result{}, errors.Join(errs...)
	}
	return ctrl.Result{RequeueAfter: next}, nil
}

// recoveryOf returns the recovery state of the profile name. A new state starts from the status: from the last
// recreation, so that a restarted or new leader does not recreate the pod again at once, and with the device absent
// when it was last seen so, so that the device coming back before the first pass still counts as a re-plug.
func (r *Reconciler) recoveryOf(name string, previous v1alpha1.HsmProfileStatus) *recovery {
	if rec := r.recovery[name]; rec != nil {
		return rec
	}
	rec := &recovery{absent: previous.DevicePresent != nil && !*previous.DevicePresent}
	if previous.LastRecovery != nil {
		rec.last, rec.delay = previous.LastRecovery.Time, backoffBase
	}
	return rec
}

// applyConnectors applies the namespace, the NetworkPolicy and the Connector of every profile, and deletes the
// Connectors the Appliance controls whose profile was removed. It returns the profiles that could not be rendered.
func (r *Reconciler) applyConnectors(ctx context.Context, a *v1alpha1.Appliance) (map[string]bool, error) {
	failed := map[string]bool{}
	wanted := map[string]bool{}
	if len(a.Spec.Hsm) > 0 {
		// The add-on manifest of the manager applies the same Namespace, so it carries no owner.
		if err := r.apply(ctx, nil, RenderNamespace()); err != nil {
			return nil, err
		}
		if err := r.apply(ctx, a, RenderNetworkPolicy()); err != nil {
			return nil, err
		}
	}
	images := release.HsmImages{}
	if r.Images != nil {
		images = *r.Images
	}
	for _, p := range a.Spec.Hsm {
		secret, err := secretVersion(ctx, r.APIReader, p)
		if err != nil {
			return nil, err
		}
		c, err := Render(p, images, secret)
		if err != nil {
			log.FromContext(ctx).Error(err, "render the connector of an hsm profile", "profile", p.Name)
			failed[p.Name] = true
			continue
		}
		wanted[c.Name] = true
		// The key data claim has no owner: it outlives its profile.
		if claim := RenderKeyData(p); claim != nil {
			if err := r.apply(ctx, nil, claim); err != nil {
				return nil, err
			}
		}
		if err := r.apply(ctx, a, &c); err != nil {
			return nil, err
		}
	}
	return failed, r.deleteRemoved(ctx, a, wanted)
}

// secretVersion returns the UID and resource version of a SoftHSM profile's PIN Secret or of a utimaco or nshield
// profile's files Secret, or "" for another profile or a missing Secret. An update that changes nothing keeps the
// resource version.
func secretVersion(ctx context.Context, reader client.Reader, p v1alpha1.HsmProfile) (string, error) {
	name := ""
	switch {
	case p.Vendor == v1alpha1.HsmVendorSoftHSM:
		name = p.SecretRef
	case isVendorImage(p.Vendor):
		name = p.FilesRef
	}
	if name == "" {
		return "", nil
	}
	s := &corev1.Secret{}
	err := reader.Get(ctx, client.ObjectKey{Namespace: Namespace, Name: name}, s)
	if apierrors.IsNotFound(err) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("read Secret %s of hsm profile %s: %w", name, p.Name, err)
	}
	return string(s.UID) + "/" + s.ResourceVersion, nil
}

// apply server-side-applies obj, with owner as its controller unless owner is nil.
func (r *Reconciler) apply(ctx context.Context, owner *v1alpha1.Appliance, obj client.Object) error {
	if owner != nil {
		if err := controllerutil.SetControllerReference(owner, obj, r.Client.Scheme()); err != nil {
			return err
		}
	}
	content, err := runtime.DefaultUnstructuredConverter.ToUnstructured(obj)
	if err != nil {
		return err
	}
	u := &unstructured.Unstructured{Object: content}
	unstructured.RemoveNestedField(u.Object, "status")
	unstructured.RemoveNestedField(u.Object, "metadata", "creationTimestamp")
	if err := r.Client.Apply(ctx, client.ApplyConfigurationFromUnstructured(u), client.FieldOwner(kube.ManagerFieldManager), client.ForceOwnership); err != nil {
		return fmt.Errorf("apply %s %s: %w", u.GetKind(), client.ObjectKeyFromObject(u), err)
	}
	return nil
}

// deleteRemoved deletes the hsm- Connectors the Appliance controls that are not wanted.
func (r *Reconciler) deleteRemoved(ctx context.Context, a *v1alpha1.Appliance, wanted map[string]bool) error {
	current := &otilm.ConnectorList{}
	err := r.APIReader.List(ctx, current, client.InNamespace(Namespace))
	if meta.IsNoMatchError(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("list connectors in %s: %w", Namespace, err)
	}
	for i := range current.Items {
		c := &current.Items[i]
		if wanted[c.Name] || !strings.HasPrefix(c.Name, "hsm-") || !metav1.IsControlledBy(c, a) {
			continue
		}
		if err := r.Client.Delete(ctx, c, client.Preconditions{UID: &c.UID}); client.IgnoreNotFound(err) != nil {
			return fmt.Errorf("delete connector %s/%s: %w", c.Namespace, c.Name, err)
		}
		log.FromContext(ctx).Info("deleted the connector of a removed hsm profile", "connector", c.Name)
	}
	return nil
}

// observe returns the state of profile p, recreating its pod when it needs it.
func (r *Reconciler) observe(ctx context.Context, a *v1alpha1.Appliance, p v1alpha1.HsmProfile, previous v1alpha1.HsmProfileStatus, notRendered bool) (v1alpha1.HsmProfileStatus, error) {
	now := r.Now()
	rec := r.recovery[p.Name]
	s := v1alpha1.HsmProfileStatus{Name: p.Name, LastRecovery: previous.LastRecovery}

	nodeReason, err := r.observeNode(ctx, a, p, rec, &s, now)
	if err != nil {
		return s, err
	}
	name := "hsm-" + p.Name
	ready, err := r.connectorReady(ctx, name)
	if err != nil {
		return s, err
	}
	pod, err := r.pod(ctx, name)
	if err != nil {
		return s, err
	}
	// The token is read whether the connector is ready or not: a broker without its token fails its readiness probe.
	if pod != nil && r.Tokens != nil {
		token, err := r.Tokens.Token(ctx, pod, p.Name)
		if err != nil {
			log.FromContext(ctx).V(1).Info("could not read the token status", "profile", p.Name, "error", err.Error())
		}
		s.Token = token
	}

	switch {
	case notRendered:
		s.Reason = ReasonNotRendered
	case nodeReason != "":
		s.Reason = nodeReason
	case s.DevicePresent != nil && !*s.DevicePresent:
		s.Reason = ReasonDeviceAbsent
	case !ready:
		s.Reason = ReasonConnectorNotReady
	case s.Token == tokenDown:
		s.Reason = ReasonTokenNotPresent
	}
	s.Available = s.Reason == ""

	// A profile whose node is gone is left alone; recovery needs a device, so it is for USB profiles only.
	if nodeReason != "" || p.Kind != v1alpha1.HsmKindUSB || pod == nil {
		return s, nil
	}
	why := recreateReason(rec, pod, s.Token, now)
	switch {
	case why == "":
		if readySince(pod, now) >= healthyAfter {
			*rec = recovery{absent: rec.absent}
		}
	case !rec.allowed(now):
		log.FromContext(ctx).V(1).Info("hsm pod recreation backed off", "profile", p.Name, "reason", why)
	default:
		if err := r.Client.Delete(ctx, pod, client.Preconditions{UID: &pod.UID}); client.IgnoreNotFound(err) != nil {
			return s, fmt.Errorf("recreate pod %s: %w", pod.Name, err)
		}
		rec.recreated(now)
		recovered := metav1.NewTime(now).Rfc3339Copy()
		s.LastRecovery = &recovered
		log.FromContext(ctx).Info("recreated the hsm pod", "profile", p.Name, "pod", pod.Name, "reason", why)
	}
	return s, nil
}

// observeNode returns why the node of p is gone, if it is, and records whether a USB profile's device is present.
func (r *Reconciler) observeNode(ctx context.Context, a *v1alpha1.Appliance, p v1alpha1.HsmProfile, rec *recovery, s *v1alpha1.HsmProfileStatus, now time.Time) (string, error) {
	if p.Node == "" {
		return "", nil
	}
	if a.Spec.NodeNamed(p.Node) == nil {
		return ReasonNodeNotInSpec, nil
	}
	name := NodeName(p.Node)
	kn := &corev1.Node{}
	err := r.Client.Get(ctx, client.ObjectKey{Name: name}, kn)
	if apierrors.IsNotFound(err) {
		return ReasonNodeNotInCluster, nil
	}
	if err != nil {
		return "", fmt.Errorf("read node %s: %w", name, err)
	}
	if p.Kind == v1alpha1.HsmKindUSB {
		q := kn.Status.Allocatable[usbResource(p)]
		present := q.Value() > 0
		s.DevicePresent = &present
		rec.observeDevice(present, now)
	}
	return "", nil
}

// connectorReady reports whether the operator runs the current generation of the Connector name.
func (r *Reconciler) connectorReady(ctx context.Context, name string) (bool, error) {
	c := &otilm.Connector{}
	err := r.APIReader.Get(ctx, client.ObjectKey{Namespace: Namespace, Name: name}, c)
	if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read connector %s: %w", name, err)
	}
	return c.Status.ObservedGeneration == c.Generation && c.Status.Phase == otilm.ConnectorPhaseRunning, nil
}

// pod returns the pod of the Deployment name that is not being deleted, or nil while there is none.
func (r *Reconciler) pod(ctx context.Context, name string) (*corev1.Pod, error) {
	deploy, err := deployment(ctx, r.APIReader, name)
	if err != nil || deploy == nil {
		return nil, err
	}
	return deploymentPod(ctx, r.APIReader, deploy)
}

// deployment reads the Deployment name in the HSM namespace with reader; nil when it does not exist.
func deployment(ctx context.Context, reader client.Reader, name string) (*appsv1.Deployment, error) {
	deploy := &appsv1.Deployment{}
	err := reader.Get(ctx, client.ObjectKey{Namespace: Namespace, Name: name}, deploy)
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read deployment %s: %w", name, err)
	}
	return deploy, nil
}

// deploymentPod returns the pod of deploy that is not being deleted, read with reader; nil while there is none.
func deploymentPod(ctx context.Context, reader client.Reader, deploy *appsv1.Deployment) (*corev1.Pod, error) {
	selector, err := metav1.LabelSelectorAsSelector(deploy.Spec.Selector)
	if err != nil {
		return nil, fmt.Errorf("read the pod selector of %s: %w", deploy.Name, err)
	}
	pods := &corev1.PodList{}
	if err := reader.List(ctx, pods, client.InNamespace(Namespace), client.MatchingLabelsSelector{Selector: selector}); err != nil {
		return nil, fmt.Errorf("list the pods of %s: %w", deploy.Name, err)
	}
	for i := range pods.Items {
		if pods.Items[i].DeletionTimestamp == nil {
			return &pods.Items[i], nil
		}
	}
	return nil, nil
}

// NodeName is the Kubernetes name of the node with the host name host: its first label.
func NodeName(host string) string {
	name, _, _ := strings.Cut(host, ".")
	return name
}

// recreateReason returns why pod needs recreating, or "" when it does not: a container cannot open its USB device
// node, the pod started before its device was plugged back, or its broker, running for tokenGrace, publishes no
// token. Readiness does not count, since the broker's probe fails without its token. While the device is absent the
// pod is kept, since a new one could not get the device either.
func recreateReason(rec *recovery, pod *corev1.Pod, token string, now time.Time) string {
	if rec.absent {
		return ""
	}
	brokerSettled := false
	for _, c := range append(pod.Status.InitContainerStatuses, pod.Status.ContainerStatuses...) {
		if w := c.State.Waiting; w != nil && w.Reason == "CreateContainerError" && strings.Contains(w.Message, usbPath) {
			return "a container cannot open its USB device"
		}
		if run := c.State.Running; strings.HasPrefix(c.Name, "broker-") && run != nil && now.Sub(run.StartedAt.Time) >= tokenGrace {
			brokerSettled = true
		}
	}
	if start := pod.Status.StartTime; start != nil && !rec.returned.IsZero() && start.Time.Before(rec.returned) {
		return "the device was plugged in again"
	}
	if token == tokenDown && brokerSettled {
		return "the provider reports no token"
	}
	return ""
}

// readySince returns how long pod has been ready, zero while it is not.
func readySince(pod *corev1.Pod, now time.Time) time.Duration {
	for _, c := range pod.Status.Conditions {
		if c.Type == corev1.PodReady && c.Status == corev1.ConditionTrue {
			return now.Sub(c.LastTransitionTime.Time)
		}
	}
	return 0
}

// writeStatus records statuses, observed for the profiles observed, as the Appliance's HSM status, retrying on
// conflicts with the other writers. The status of a profile whose settings changed since is left out: the next pass
// observes it.
func (r *Reconciler) writeStatus(ctx context.Context, observed []v1alpha1.HsmProfile, statuses []v1alpha1.HsmProfileStatus) error {
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		a := &v1alpha1.Appliance{}
		if err := r.Client.Get(ctx, client.ObjectKey{Name: v1alpha1.ApplianceName}, a); err != nil {
			return err
		}
		current := unchanged(a.Spec.Hsm, observed, statuses)
		if equality.Semantic.DeepEqual(a.Status.Hsm, current) {
			return nil
		}
		a.Status.Hsm = current
		return r.Client.Status().Update(ctx, a, client.FieldOwner(kube.ManagerFieldManager))
	})
	if err != nil {
		return fmt.Errorf("record the hsm status: %w", err)
	}
	return nil
}

// unchanged returns the statuses whose profile has the same settings in spec as in observed.
func unchanged(spec, observed []v1alpha1.HsmProfile, statuses []v1alpha1.HsmProfileStatus) []v1alpha1.HsmProfileStatus {
	var kept []v1alpha1.HsmProfileStatus
	for _, s := range statuses {
		named := func(p v1alpha1.HsmProfile) bool { return p.Name == s.Name }
		i, j := slices.IndexFunc(spec, named), slices.IndexFunc(observed, named)
		if i >= 0 && j >= 0 && equality.Semantic.DeepEqual(spec[i], observed[j]) {
			kept = append(kept, s)
		}
	}
	return kept
}
