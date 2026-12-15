package manager

import (
	"context"
	"fmt"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/OmniTrustILM/appliance-ng/api/v1alpha1"
	"github.com/OmniTrustILM/appliance-ng/internal/audit"
)

// auditDebugExpire records a component returned to its normal level when its debug time ended.
const auditDebugExpire = "logging-debug-expire"

// expireDebug removes from the Appliance, which a holds and which is updated in place, the components whose debug
// time ended, and records each in the audit log. The removal is written before anything renders from a, so a manager
// that was down when the time ended turns debug off on its first pass.
func (r *ApplianceReconciler) expireDebug(ctx context.Context, a *v1alpha1.Appliance) error {
	now := r.clock()
	var removed []v1alpha1.DebugLogging
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		if removed = a.Spec.RemoveExpiredDebug(now); len(removed) == 0 {
			return nil
		}
		err := r.Client.Update(ctx, a, client.FieldOwner(fieldManager))
		if apierrors.IsConflict(err) {
			if gerr := r.Client.Get(ctx, client.ObjectKeyFromObject(a), a); gerr != nil {
				return gerr
			}
		}
		return err
	})
	if err != nil {
		return fmt.Errorf("remove the ended debug logging: %w", err)
	}
	for _, d := range removed {
		until := d.Until.UTC().Format(time.RFC3339)
		log.FromContext(ctx).Info("debug logging turned off", "component", d.Component, "until", until)
		entry := audit.Entry{
			Time: now.UTC(), User: AuditActor, Action: auditDebugExpire, Result: auditSuccess,
			Details: map[string]string{"component": d.Component, "until": until},
		}
		if err := r.Audit.Write(entry); err != nil {
			log.FromContext(ctx).Error(err, "record the ended debug logging in the audit log", "component", d.Component)
		}
	}
	return nil
}

// untilDebugEnds lowers the requeue of result to just after the first debug time of a ends; a time that ended
// during the pass is removed on a prompt retry.
func (r *ApplianceReconciler) untilDebugEnds(result ctrl.Result, a *v1alpha1.Appliance) ctrl.Result {
	if a.Spec.Logging == nil {
		return result
	}
	now := r.clock()
	for _, d := range a.Spec.Logging.Debug {
		wait := max(0, d.Until.Sub(now)) + time.Second
		if result.RequeueAfter == 0 || wait < result.RequeueAfter {
			result.RequeueAfter = wait
		}
	}
	return result
}

// clock is the reconciler's time.
func (r *ApplianceReconciler) clock() time.Time {
	if r.now == nil {
		r.now = time.Now
	}
	return r.now()
}
