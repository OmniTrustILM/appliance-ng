package cluster

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/OmniTrustILM/appliance-ng/api/v1alpha1"
	"github.com/OmniTrustILM/appliance-ng/internal/kube"
	"github.com/OmniTrustILM/appliance-ng/internal/platform"
)

// databaseGVK is the kind of the CloudNativePG cluster of the managed database.
var databaseGVK = schema.GroupVersionKind{Group: "postgresql.cnpg.io", Version: "v1", Kind: "Cluster"}

// mirrorAnnotation marks the mirror pod of a static pod, which the kubelet runs and the API cannot evict.
const mirrorAnnotation = "kubernetes.io/config.mirror"

// switchover makes a ready replica on another node the database primary when the node holds it, and waits until it
// is: planned work does not wait for the loss of the node to be detected. Without such a replica the primary goes
// with the drain, as its disruption budget allows.
func (j *Actions) switchover(ctx context.Context, act *v1alpha1.NodeAction) error {
	kn, err := j.kubeNode(ctx, act)
	if err != nil || kn == nil {
		return err
	}
	instances, err := j.databaseInstances(ctx)
	if err != nil {
		return err
	}
	primary, target := false, ""
	for i := range instances {
		p := &instances[i]
		role := p.Labels["cnpg.io/instanceRole"]
		switch {
		case p.Spec.NodeName == kn.Name:
			primary = primary || role == "primary"
		case role == "replica" && target == "" && podReady(p):
			target = p.Name
		}
	}
	if !primary {
		return nil
	}
	if target == "" {
		j.deps.Log.Warn("the database primary has no ready replica on another node; it goes with the drain", "node", act.Node)
		return nil
	}
	return j.promote(ctx, act, target)
}

// databaseInstances returns the pods of the database instances that are not going away.
func (j *Actions) databaseInstances(ctx context.Context) ([]corev1.Pod, error) {
	pods := &corev1.PodList{}
	err := j.deps.Client.List(ctx, pods, client.InNamespace(platform.Namespace),
		client.MatchingLabels{"cnpg.io/cluster": platform.DatabaseCluster, "cnpg.io/podRole": "instance"})
	if err != nil {
		return nil, fmt.Errorf("list the database instances: %w", err)
	}
	return slices.DeleteFunc(pods.Items, func(p corev1.Pod) bool { return p.DeletionTimestamp != nil }), nil
}

// promote makes instance the database primary and waits until it is.
func (j *Actions) promote(ctx context.Context, act *v1alpha1.NodeAction, instance string) error {
	j.deps.Log.Info("database switchover", "node", act.Node, "instance", instance)
	err := switchPrimary(ctx, j.deps.Client, instance, j.deps.Now(), j.deps.Poll, j.deps.DrainTimeout)
	var e *Error
	if errors.As(err, &e) {
		e.Node = act.Node
	}
	return err
}

// switchPrimary makes instance the primary of the database cluster at now and waits until it is, for at most
// timeout. A cluster that cannot switch over, or does not in time, fails with ReasonSwitchoverFailed.
func switchPrimary(ctx context.Context, c client.Client, instance string, now time.Time, every, timeout time.Duration) error {
	key := client.ObjectKey{Namespace: platform.Namespace, Name: platform.DatabaseCluster}
	if err := retry.RetryOnConflict(retry.DefaultRetry, func() error { return startSwitchover(ctx, c, key, instance, now) }); err != nil {
		return err
	}
	err := poll(ctx, every, timeout, func(ctx context.Context) bool {
		current := &unstructured.Unstructured{}
		current.SetGroupVersionKind(databaseGVK)
		if c.Get(ctx, key, current) != nil {
			return false
		}
		primary, _, _ := unstructured.NestedString(current.Object, "status", "currentPrimary")
		return primary == instance
	})
	if err != nil {
		return &Error{Reason: ReasonSwitchoverFailed, err: fmt.Errorf("wait for the database primary to move to %s: %w", instance, err)}
	}
	return nil
}

// startSwitchover makes instance the target primary of the database cluster key at now, unless it is already; the
// patch is refused with a conflict once the cluster changed since it was read.
func startSwitchover(ctx context.Context, c client.Client, key client.ObjectKey, instance string, now time.Time) error {
	db := &unstructured.Unstructured{}
	db.SetGroupVersionKind(databaseGVK)
	if err := c.Get(ctx, key, db); err != nil {
		return fmt.Errorf("read the database cluster: %w", err)
	}
	patch, err := platform.SwitchoverPatch(db.Object, instance, now)
	if err != nil {
		return &Error{Reason: ReasonSwitchoverFailed, err: err}
	}
	if patch == nil {
		return nil
	}
	if err := c.Status().Patch(ctx, db, client.RawPatch(types.MergePatchType, patch)); err != nil {
		return fmt.Errorf("start the switchover to %s: %w", instance, err)
	}
	return nil
}

// Drain takes node out of service as the drain action does: the database primary moves off it, it is put in
// maintenance and cordoned, and its pods are evicted. With stay, for a reboot of a cluster whose database has a single
// instance, the database instance and the pods whose disruption budget refuses their eviction stay on the node and
// stop with it, instead of failing the drain.
func (j *Actions) Drain(ctx context.Context, node v1alpha1.ClusterNode, stay bool) error {
	act := &v1alpha1.NodeAction{Action: v1alpha1.NodeActionDrain, Node: node.HostName, Address: node.Address}
	evict := func(ctx context.Context, act *v1alpha1.NodeAction) error { return j.evictPods(ctx, act, stay) }
	for _, step := range []func(context.Context, *v1alpha1.NodeAction) error{j.switchover, j.cordon, evict} {
		if err := step(ctx, act); err != nil {
			return err
		}
	}
	return nil
}

// Undrain returns node to service as the undrain action does.
func (j *Actions) Undrain(ctx context.Context, node v1alpha1.ClusterNode) error {
	return j.uncordon(ctx, &v1alpha1.NodeAction{Action: v1alpha1.NodeActionUndrain, Node: node.HostName, Address: node.Address})
}

// cordon puts the node in maintenance and makes it unschedulable.
func (j *Actions) cordon(ctx context.Context, act *v1alpha1.NodeAction) error {
	if err := j.setMaintenance(ctx, act, true); err != nil {
		return err
	}
	return j.setUnschedulable(ctx, act, true)
}

// uncordon makes the node schedulable and takes it out of maintenance.
func (j *Actions) uncordon(ctx context.Context, act *v1alpha1.NodeAction) error {
	if err := j.setUnschedulable(ctx, act, false); err != nil {
		return err
	}
	return j.setMaintenance(ctx, act, false)
}

// setMaintenance sets the maintenance mark of the node's entry; a stray node has none.
func (j *Actions) setMaintenance(ctx context.Context, act *v1alpha1.NodeAction, on bool) error {
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		a, err := appliance(ctx, j.deps.Client)
		if err != nil {
			return err
		}
		entry := a.Spec.NodeNamed(act.Node)
		if entry == nil || entry.Maintenance == on {
			return nil
		}
		entry.Maintenance = on
		return j.deps.Client.Update(ctx, a, client.FieldOwner(kube.ManagerFieldManager))
	})
	if err != nil {
		return fmt.Errorf("mark node %s in maintenance: %w", act.Node, err)
	}
	return nil
}

// setUnschedulable cordons or uncordons the node's Kubernetes node.
func (j *Actions) setUnschedulable(ctx context.Context, act *v1alpha1.NodeAction, on bool) error {
	kn, err := j.kubeNode(ctx, act)
	if err != nil || kn == nil || kn.Spec.Unschedulable == on {
		return err
	}
	patch := client.MergeFrom(kn.DeepCopy())
	kn.Spec.Unschedulable = on
	if err := j.deps.Client.Patch(ctx, kn, patch, client.FieldOwner(kube.ManagerFieldManager)); err != nil {
		return fmt.Errorf("cordon node %s: %w", kn.Name, err)
	}
	return nil
}

// evict evicts the node's pods until none is left, respecting their disruption budgets: an eviction a budget refuses
// is tried again every poll interval, for at most DrainTimeout.
func (j *Actions) evict(ctx context.Context, act *v1alpha1.NodeAction) error {
	return j.evictPods(ctx, act, false)
}

// evictPods evicts the node's pods as evict does; with stay, the database instance and the pods whose disruption
// budget refuses their eviction are left on the node.
func (j *Actions) evictPods(ctx context.Context, act *v1alpha1.NodeAction, stay bool) error {
	kn, err := j.kubeNode(ctx, act)
	if err != nil || kn == nil {
		return err
	}
	var last error
	err = poll(ctx, j.deps.Poll, j.deps.DrainTimeout, func(ctx context.Context) bool {
		pods, err := j.evictable(ctx, kn.Name)
		if err != nil {
			last = err
			return false
		}
		left, err := j.evictAll(ctx, pods, stay)
		if err != nil {
			last = err
		}
		return left == 0
	})
	if err != nil {
		return &Error{Reason: ReasonDrainTimedOut, Node: act.Node, err: errors.Join(err, last)}
	}
	if stay {
		j.deps.Log.Warn("the node's single database instance and pods its disruption budgets keep stop with its reboot",
			"node", act.Node)
	}
	return nil
}

// evictAll asks for the eviction of each of pods not yet going away and returns how many are still to go, with the
// last error. With stay, the database instance and a pod whose disruption budget refuses its eviction are not.
func (j *Actions) evictAll(ctx context.Context, pods []corev1.Pod, stay bool) (int, error) {
	left := 0
	var last error
	for i := range pods {
		p := &pods[i]
		switch {
		case stay && databaseInstance(p):
			continue
		case p.DeletionTimestamp != nil:
			left++
			continue
		}
		err := j.evictPod(ctx, p)
		switch {
		case err == nil:
			left++
		case stay && apierrors.IsTooManyRequests(err):
		default:
			left++
			last = err
		}
	}
	return left, last
}

// databaseInstance reports whether p is an instance of the managed database.
func databaseInstance(p *corev1.Pod) bool {
	return p.Namespace == platform.Namespace && p.Labels["cnpg.io/cluster"] == platform.DatabaseCluster &&
		p.Labels["cnpg.io/podRole"] == "instance"
}

// evictable returns the pods on the Kubernetes node node that a drain evicts: neither DaemonSet nor static pods,
// which stay with the node, nor pods that ended.
func (j *Actions) evictable(ctx context.Context, node string) ([]corev1.Pod, error) {
	list := &corev1.PodList{}
	if err := j.deps.Client.List(ctx, list); err != nil {
		return nil, fmt.Errorf("list the pods: %w", err)
	}
	var pods []corev1.Pod
	for _, p := range list.Items {
		ended := p.Status.Phase == corev1.PodSucceeded || p.Status.Phase == corev1.PodFailed
		_, mirror := p.Annotations[mirrorAnnotation]
		if p.Spec.NodeName == node && !ended && !mirror && !DaemonSetPod(&p) {
			pods = append(pods, p)
		}
	}
	return pods, nil
}

// DaemonSetPod reports whether a DaemonSet runs p, which stays with its node.
func DaemonSetPod(p *corev1.Pod) bool {
	owner := metav1.GetControllerOfNoCopy(p)
	if owner == nil && len(p.OwnerReferences) > 0 {
		owner = &p.OwnerReferences[0]
	}
	return owner != nil && owner.Kind == "DaemonSet"
}

// evictPod asks the API server to evict p, as listed: a pod that is gone, or was recreated under its name since, is
// evicted.
func (j *Actions) evictPod(ctx context.Context, p *corev1.Pod) error {
	eviction := &policyv1.Eviction{
		ObjectMeta:    metav1.ObjectMeta{Namespace: p.Namespace, Name: p.Name},
		DeleteOptions: &metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &p.UID}},
	}
	err := j.deps.Client.SubResource("eviction").Create(ctx, p, eviction)
	if err == nil || apierrors.IsNotFound(err) || apierrors.IsConflict(err) {
		return nil
	}
	return fmt.Errorf("evict pod %s/%s: %w", p.Namespace, p.Name, err)
}
