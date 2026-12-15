package manager

import (
	"context"
	"fmt"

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

// Message of a False LogShippingApplied; the error goes to the manager's log only.
const messageLogShippingFailed = "applying the log collector failed, retrying; the manager log has the details"

// setLogShippingCondition records the outcome err of applying the log collector, and drops the condition while no
// destination exists.
func setLogShippingCondition(a *v1alpha1.Appliance, err error) {
	switch {
	case err != nil:
		setCondition(a, v1alpha1.ConditionLogShippingApplied, metav1.ConditionFalse, reasonFailed, messageLogShippingFailed)
	case !a.Spec.ShipsLogs():
		meta.RemoveStatusCondition(&a.Status.Conditions, v1alpha1.ConditionLogShippingApplied)
	default:
		setCondition(a, v1alpha1.ConditionLogShippingApplied, metav1.ConditionTrue, reasonApplied, "the log collector is applied")
	}
}

// reconcileLogShipping applies the log collector for the Appliance's log destinations.
func (r *ApplianceReconciler) reconcileLogShipping(ctx context.Context, a *v1alpha1.Appliance) error {
	in, err := r.logShippingInputs(ctx, a)
	if err != nil {
		return err
	}
	objs, err := logship.Render(in)
	if err != nil {
		return fmt.Errorf("render the log collector: %w", err)
	}
	for _, obj := range objs {
		if _, err := r.apply(ctx, a, obj); err != nil {
			return err
		}
	}
	return nil
}

// logShippingInputs reads what the collector is rendered from: the destinations with their Secrets, the trust
// bundle, the proxy and the pinned images.
func (r *ApplianceReconciler) logShippingInputs(ctx context.Context, a *v1alpha1.Appliance) (logship.Inputs, error) {
	in := logship.Inputs{ApplianceName: a.Spec.HostName(), Version: r.Version, Proxy: a.Spec.Proxy}
	if in.ApplianceName == "" {
		in.ApplianceName = v1alpha1.ApplianceName
	}
	var err error
	if in.Image, err = r.Release.PinnedImage(logship.Image); err != nil {
		return in, err
	}
	if in.InitImage, err = r.Release.PinnedImage(logship.BusyboxImage); err != nil {
		return in, err
	}
	if in.TrustBundle, err = trustBundle(ctx, r.Client, a); err != nil {
		return in, err
	}
	if a.Spec.Proxy != nil {
		in.NoProxy = nodeconfig.NoProxy("", a.Spec.Proxy.NoProxy)
	}
	for _, d := range a.Spec.Logging.Destinations {
		dest := logship.Destination{LogDestination: d}
		secret := &corev1.Secret{}
		err := r.Client.Get(ctx, client.ObjectKey{Namespace: SystemNamespace, Name: v1alpha1.DestinationSecretName(d.Name)}, secret)
		switch {
		case err == nil && string(secret.Data[v1alpha1.LogSecretServer]) != d.Server():
			// The console writes the Secret before the destination: until both are written, the credentials of
			// the new server must not go to the old one.
			return in, fmt.Errorf("the secret of log destination %s is for another server", d.Name)
		case err == nil:
			dest.Secret, dest.SecretVersion = secret.Data, secret.ResourceVersion
		case !apierrors.IsNotFound(err):
			return in, fmt.Errorf(errReadSecret, SystemNamespace, v1alpha1.DestinationSecretName(d.Name), err)
		}
		in.Destinations = append(in.Destinations, dest)
	}
	return in, nil
}

// deleteLogCollector deletes the collector's objects; its namespace stays.
func (r *ApplianceReconciler) deleteLogCollector(ctx context.Context) error {
	om := metav1.ObjectMeta{Namespace: logship.Namespace, Name: logship.Name}
	for _, obj := range []client.Object{
		&appsv1.DaemonSet{ObjectMeta: om}, &corev1.ConfigMap{ObjectMeta: om},
		&corev1.Secret{ObjectMeta: om}, &corev1.ServiceAccount{ObjectMeta: om},
	} {
		if err := r.Client.Delete(ctx, obj); client.IgnoreNotFound(err) != nil {
			return fmt.Errorf("delete %T %s/%s: %w", obj, om.Namespace, om.Name, err)
		}
	}
	return nil
}
