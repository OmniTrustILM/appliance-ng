package hsm

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	v1alpha1 "github.com/OmniTrustILM/appliance-ng/api/v1alpha1"
)

const (
	// PINLabel marks the PIN Secrets the API wrote; only those are ever swept.
	PINLabel = "appliance.otilm.com/hsm-pin"
	// FilesLabel marks the vendor files Secrets the API wrote; only those are ever swept.
	FilesLabel = "appliance.otilm.com/hsm-files"
	// UnreferencedAnnotation holds when a save found a PIN or vendor files Secret unreferenced, in RFC 3339.
	UnreferencedAnnotation = "appliance.otilm.com/hsm-unreferenced-since"
	// sweepDelay is how long an unreferenced Secret stays: the connector pods that mount it may run for their
	// termination grace after the save, and a margin covers their stop and the clocks.
	sweepDelay = time.Duration(gracePeriod)*time.Second + time.Minute
)

// labelledSecrets lists the PIN and vendor files Secrets the API wrote, read with reader.
func labelledSecrets(ctx context.Context, reader client.Reader) ([]corev1.Secret, error) {
	var out []corev1.Secret
	for _, labels := range []client.MatchingLabels{{PINLabel: "true"}, {FilesLabel: "true"}} {
		list := &corev1.SecretList{}
		if err := reader.List(ctx, list, client.InNamespace(Namespace), labels); err != nil {
			return nil, fmt.Errorf("list secrets in %s: %w", Namespace, err)
		}
		out = append(out, list.Items...)
	}
	return out, nil
}

// referenced tells whether one of profiles references the Secret name.
func referenced(profiles []v1alpha1.HsmProfile, name string) bool {
	for _, p := range profiles {
		if p.SecretRef == name || p.FilesRef == name {
			return true
		}
	}
	return false
}

// secretsInUse returns the names of the Secrets that a pod that has not exited, or a Deployment's template, in the HSM
// namespace references, read with reader.
func secretsInUse(ctx context.Context, reader client.Reader) (map[string]bool, error) {
	pods := &corev1.PodList{}
	if err := reader.List(ctx, pods, client.InNamespace(Namespace)); err != nil {
		return nil, fmt.Errorf("list the pods in %s: %w", Namespace, err)
	}
	deploys := &appsv1.DeploymentList{}
	if err := reader.List(ctx, deploys, client.InNamespace(Namespace)); err != nil {
		return nil, fmt.Errorf("list the deployments in %s: %w", Namespace, err)
	}
	inUse := map[string]bool{}
	for i := range pods.Items {
		if p := &pods.Items[i]; p.Status.Phase != corev1.PodSucceeded && p.Status.Phase != corev1.PodFailed {
			addSecretNames(inUse, &p.Spec)
		}
	}
	for i := range deploys.Items {
		addSecretNames(inUse, &deploys.Items[i].Spec.Template.Spec)
	}
	return inUse, nil
}

// addSecretNames adds to names the Secrets that spec mounts as a volume or reads into the environment of a container.
func addSecretNames(names map[string]bool, spec *corev1.PodSpec) {
	for _, v := range spec.Volumes {
		addVolumeSecretNames(names, v)
	}
	for _, c := range slices.Concat(spec.InitContainers, spec.Containers) {
		addEnvSecretNames(names, c)
	}
}

// addVolumeSecretNames adds to names the Secrets that v mounts, directly or projected.
func addVolumeSecretNames(names map[string]bool, v corev1.Volume) {
	if v.Secret != nil {
		names[v.Secret.SecretName] = true
	}
	if v.Projected == nil {
		return
	}
	for _, src := range v.Projected.Sources {
		if src.Secret != nil {
			names[src.Secret.Name] = true
		}
	}
}

// addEnvSecretNames adds to names the Secrets that c reads into its environment.
func addEnvSecretNames(names map[string]bool, c corev1.Container) {
	for _, e := range c.Env {
		if e.ValueFrom != nil && e.ValueFrom.SecretKeyRef != nil {
			names[e.ValueFrom.SecretKeyRef.Name] = true
		}
	}
	for _, e := range c.EnvFrom {
		if e.SecretRef != nil {
			names[e.SecretRef.Name] = true
		}
	}
}

// MarkUnreferenced marks each PIN and vendor files Secret the API wrote that none of profiles references, and that is
// not marked yet, as unreferenced since now. The Secret's data stays as it is.
func MarkUnreferenced(ctx context.Context, reader client.Reader, writer client.Writer, profiles []v1alpha1.HsmProfile, now time.Time) error {
	secrets, err := labelledSecrets(ctx, reader)
	if err != nil {
		return err
	}
	var errs []error
	for i := range secrets {
		s := &secrets[i]
		if referenced(profiles, s.Name) || s.Annotations[UnreferencedAnnotation] != "" {
			continue
		}
		if s.Annotations == nil {
			s.Annotations = map[string]string{}
		}
		s.Annotations[UnreferencedAnnotation] = now.UTC().Format(time.RFC3339)
		if err := writer.Update(ctx, s); client.IgnoreNotFound(err) != nil {
			errs = append(errs, fmt.Errorf("mark secret %s/%s: %w", Namespace, s.Name, err))
		}
	}
	return errors.Join(errs...)
}

// sweepSecrets deletes the marked Secrets that no profile references once sweepDelay has passed since their mark, and
// clears the mark of a Secret a profile references again. A due Secret that a pod or Deployment still references stays
// marked until a later pass finds it unused. The Secrets are listed before the Appliance is read: a mark the list
// holds was set after the save it follows, so the profiles read are those of that save or newer. A Secret written
// since the list is left for the next pass; none is touched while a restore runs. It returns when the next pass is
// due: after pollPeriod, or sooner for a pending deletion.
func (r *Reconciler) sweepSecrets(ctx context.Context) (time.Duration, error) {
	next := pollPeriod
	secrets, err := labelledSecrets(ctx, r.APIReader)
	if err != nil {
		return next, err
	}
	a := &v1alpha1.Appliance{}
	if err := r.APIReader.Get(ctx, client.ObjectKey{Name: v1alpha1.ApplianceName}, a); err != nil {
		return next, fmt.Errorf("read the Appliance: %w", err)
	}
	if a.Status.Restore.Active() {
		return next, nil
	}
	inUse, err := secretsInUse(ctx, r.APIReader)
	if err != nil {
		return next, err
	}
	now := r.Now()
	var errs []error
	for i := range secrets {
		wait, err := r.sweepSecret(ctx, &secrets[i], a.Spec.Hsm, inUse, now)
		if wait > 0 {
			next = min(next, wait)
		}
		if err != nil {
			errs = append(errs, err)
		}
	}
	return next, errors.Join(errs...)
}

// sweepSecret clears the mark of s when one of profiles references it, or deletes it when it is due and not in use. It
// returns how long until a marked Secret is due, 0 when it is not pending.
func (r *Reconciler) sweepSecret(ctx context.Context, s *corev1.Secret, profiles []v1alpha1.HsmProfile, inUse map[string]bool, now time.Time) (time.Duration, error) {
	mark := s.Annotations[UnreferencedAnnotation]
	if mark == "" {
		return 0, nil
	}
	if referenced(profiles, s.Name) {
		delete(s.Annotations, UnreferencedAnnotation)
		if err := r.Client.Update(ctx, s); client.IgnoreNotFound(err) != nil && !apierrors.IsConflict(err) {
			return 0, fmt.Errorf("unmark secret %s/%s: %w", Namespace, s.Name, err)
		}
		return 0, nil
	}
	since, err := time.Parse(time.RFC3339, mark)
	if err != nil {
		log.FromContext(ctx).Error(err, "unreadable mark of an unreferenced hsm Secret", "secret", s.Name)
		return 0, nil
	}
	if wait := since.Add(sweepDelay).Sub(now); wait > 0 {
		return wait, nil
	}
	if inUse[s.Name] {
		log.FromContext(ctx).Info("kept an unreferenced hsm Secret a pod or deployment still uses", "secret", s.Name)
		return 0, nil
	}
	err = r.Client.Delete(ctx, s, client.Preconditions{UID: &s.UID, ResourceVersion: &s.ResourceVersion})
	switch {
	case err == nil:
		log.FromContext(ctx).Info("deleted an unreferenced hsm Secret", "secret", s.Name)
	case !apierrors.IsConflict(err) && !apierrors.IsNotFound(err):
		return 0, fmt.Errorf("delete secret %s/%s: %w", Namespace, s.Name, err)
	}
	return 0, nil
}
