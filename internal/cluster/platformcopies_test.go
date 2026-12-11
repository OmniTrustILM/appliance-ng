package cluster

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	otilm "github.com/OmniTrustILM/operator/api/v1alpha1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"github.com/OmniTrustILM/appliance-ng/api/v1alpha1"
	"github.com/OmniTrustILM/appliance-ng/internal/kube"
	"github.com/OmniTrustILM/appliance-ng/internal/platform"
)

// copiesWorld is a cluster of voting nodes whose platform data has a copy on each, on an API server with the
// manager's RBAC. Its operators are simulated: CloudNativePG promotes the target primary and scales down to the
// Platform's count, the reconciler sizes the
// Platform as SizingOf the Appliance, the garbage collector removes the StatefulSet of a deleted broker, the ILM
// operator creates the broker at the Platform's size once the Platform is touched without one, and the StatefulSet
// controller makes its first member again.
type copiesWorld struct {
	t      *testing.T
	c      client.Client
	admin  client.Client
	copies *Copies
	mu     sync.Mutex
	// writes are the manager's deletions and patches, in order.
	writes []string
	// execs are the commands run in the broker, each prefixed with the pod.
	execs []string
	// disk and running are the broker's members as cluster_status reports them.
	disk, running []string
	// idleQueues is how many times list_queues reports no consumers before it reports some.
	idleQueues int
	// quorum are the members of ILM's quorum queue core.
	quorum []string
	// alone are the members that formed a broker of their own, which knows none of the others nor their queues.
	alone []string
	// app is where each member's app is in a join: stopped, reset or joined.
	app map[string]string
	// joinFails fails join_cluster; joinLost lets a joined member start alone again.
	joinFails, joinLost bool
	// eagerBroker lets the ILM operator make the broker again as soon as the old one and its StatefulSet are gone,
	// without waiting for the Platform to be touched or the old members to go.
	eagerBroker bool
	// booting is how many more times each member answers cluster_status with no running member before it runs in
	// the broker.
	booting map[string]int
}

func member(pod string) string {
	return "rabbit@" + pod + ".ilm-messaging-nodes.ilm"
}

func newCopiesWorld(t *testing.T, a *v1alpha1.Appliance, objs ...client.Object) *copiesWorld {
	t.Helper()
	manager, admin := managerEnvs(t, a)
	w := &copiesWorld{t: t, admin: admin}
	w.c = interceptor.NewClient(manager, interceptor.Funcs{
		Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			w.record("delete", obj)
			return c.Delete(ctx, obj, opts...)
		},
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			w.record("patch", obj)
			return c.Patch(ctx, obj, patch, opts...)
		},
		SubResourcePatch: func(ctx context.Context, c client.Client, sub string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
			w.record(sub, obj)
			return c.SubResource(sub).Patch(ctx, obj, patch, opts...)
		},
	})
	for _, obj := range objs {
		w.create(obj)
	}
	w.copies = NewCopies(CopiesDeps{
		Client: w.c, Exec: w.exec, Log: slog.New(slog.NewTextHandler(io.Discard, nil)), Poll: 10 * time.Millisecond,
		Timeout: 5 * time.Second,
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	t.Cleanup(func() { cancel(); <-done })
	go func() {
		defer close(done)
		for ctx.Err() == nil {
			w.operate(ctx)
			select {
			case <-ctx.Done():
			case <-time.After(5 * time.Millisecond):
			}
		}
	}()
	return w
}

// create creates obj with its status as the administrator.
func (w *copiesWorld) create(obj client.Object) {
	w.t.Helper()
	ctx := context.Background()
	content, err := runtime.DefaultUnstructuredConverter.ToUnstructured(obj)
	if err != nil {
		w.t.Fatal(err)
	}
	status, hasStatus := content["status"]
	if err := w.admin.Create(ctx, obj); err != nil {
		w.t.Fatalf("create %s: %v", obj.GetName(), err)
	}
	if !hasStatus {
		return
	}
	created, err := runtime.DefaultUnstructuredConverter.ToUnstructured(obj)
	if err != nil {
		w.t.Fatal(err)
	}
	created["status"] = status
	u := &unstructured.Unstructured{Object: created}
	gvk, err := apiutil.GVKForObject(obj, w.admin.Scheme())
	if err != nil {
		w.t.Fatal(err)
	}
	u.SetGroupVersionKind(gvk)
	if err := w.admin.Status().Update(ctx, u); err != nil {
		w.t.Fatalf("set the status of %s: %v", obj.GetName(), err)
	}
}

func (w *copiesWorld) record(verb string, obj client.Object) {
	gvk, err := apiutil.GVKForObject(obj, w.admin.Scheme())
	if err != nil {
		w.t.Error(err)
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.writes = append(w.writes, verb+" "+gvk.Kind+" "+obj.GetName())
}

func (w *copiesWorld) snapshot() (writes, execs []string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.Clone(w.writes), slices.Clone(w.execs)
}

// exec runs cmd as the broker in c would, refusing a pod that is not a broker member whose broker runs.
func (w *copiesWorld) exec(ctx context.Context, c kube.Container, cmd []string) ([]byte, error) {
	pod := &corev1.Pod{}
	if err := w.admin.Get(ctx, client.ObjectKey{Namespace: c.Namespace, Name: c.Pod}, pod); err != nil {
		return nil, err
	}
	if !brokerRuns(pod) || c.Name != "rabbitmq" || !strings.HasPrefix(c.Pod, "ilm-messaging-server-") {
		return nil, errors.New("not a running broker member")
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.execs = append(w.execs, c.Pod+" "+strings.Join(cmd, " "))
	if done, err := w.join(c.Pod, cmd); done {
		return nil, err
	}
	if at := w.app[c.Pod]; slices.Contains(cmd, "cluster_status") && (at == "stopped" || at == "reset") {
		return json.Marshal(map[string]any{"disk_nodes": []string{member(c.Pod)}, "running_nodes": []string{}})
	}
	if slices.Contains(cmd, "cluster_status") && w.booting[member(c.Pod)] > 0 {
		if w.booting[member(c.Pod)]--; w.booting[member(c.Pod)] == 0 {
			w.running = append(w.running, member(c.Pod))
		}
		return json.Marshal(map[string]any{"disk_nodes": w.disk, "running_nodes": []string{}})
	}
	switch {
	case slices.Contains(cmd, "cluster_status") && slices.Contains(w.alone, member(c.Pod)):
		return json.Marshal(map[string]any{"disk_nodes": []string{member(c.Pod)}, "running_nodes": []string{member(c.Pod)}})
	case slices.Contains(cmd, "list_queues") && slices.Contains(w.alone, member(c.Pod)):
		return json.Marshal([]map[string]any{})
	case slices.Contains(cmd, "cluster_status"):
		return json.Marshal(map[string]any{"disk_nodes": w.disk, "running_nodes": w.running})
	case slices.Contains(cmd, "forget_cluster_node"):
		gone := cmd[len(cmd)-1]
		if slices.Contains(w.running, gone) || !slices.Contains(w.disk, gone) {
			return nil, &kube.ExitError{Code: 69}
		}
		w.disk = slices.DeleteFunc(w.disk, func(m string) bool { return m == gone })
		return nil, nil
	case cmd[0] == "rabbitmq-queues" && cmd[1] == "grow":
		if !slices.Contains(w.quorum, cmd[2]) {
			w.quorum = append(w.quorum, cmd[2])
		}
		return nil, nil
	case slices.Contains(cmd, "list_queues") && slices.Contains(cmd, "members"):
		return json.Marshal([]map[string]any{
			{"name": "core", "type": "quorum", "members": w.quorum},
			{"name": "time-quality.config", "type": "classic", "members": ""},
		})
	case slices.Contains(cmd, "list_queues"):
		consumers := 2
		if w.idleQueues > 0 {
			w.idleQueues--
			consumers = 0
		}
		return json.Marshal([]map[string]any{{"name": "core", "consumers": consumers}, {"name": "core.events", "consumers": 0}})
	}
	return nil, &kube.ExitError{Code: 64}
}

// join runs the commands that join the member in pod to the broker, as rabbitmqctl does in that order, and reports
// whether cmd was one. Must be called with w.mu held.
func (w *copiesWorld) join(pod string, cmd []string) (bool, error) {
	if w.app == nil {
		w.app = map[string]string{}
	}
	at, refused := w.app[pod], &kube.ExitError{Code: 69}
	switch {
	case slices.Contains(cmd, "stop_app"):
		w.app[pod] = "stopped"
	case slices.Contains(cmd, "reset") && at == "stopped":
		w.app[pod] = "reset"
	case slices.Contains(cmd, "join_cluster") && at == "reset" && !w.joinFails && !slices.Contains(w.disk, member(pod)):
		w.app[pod] = "joined"
	case slices.Contains(cmd, "start_app"):
		delete(w.app, pod)
		if at == "joined" && !w.joinLost {
			w.alone = slices.DeleteFunc(w.alone, func(m string) bool { return m == member(pod) })
			w.disk, w.running = append(w.disk, member(pod)), append(w.running, member(pod))
		}
	case slices.Contains(cmd, "reset"), slices.Contains(cmd, "join_cluster"):
		return true, refused
	default:
		return false, nil
	}
	return true, nil
}

// operate runs the simulated operators once.
func (w *copiesWorld) operate(ctx context.Context) {
	for _, op := range []func(context.Context) error{w.promote, w.scaleDown, w.reconcile, w.collect, w.release, w.recreate, w.restartMember} {
		if err := op(ctx); err != nil && ctx.Err() == nil {
			w.t.Logf("simulated operator: %v", err)
		}
	}
}

// promote makes the target primary of the database cluster its current primary.
func (w *copiesWorld) promote(ctx context.Context) error {
	db := &unstructured.Unstructured{}
	db.SetGroupVersionKind(databaseGVK)
	if err := w.admin.Get(ctx, client.ObjectKey{Namespace: platform.Namespace, Name: platform.DatabaseCluster}, db); err != nil {
		return client.IgnoreNotFound(err)
	}
	target, _, _ := unstructured.NestedString(db.Object, "status", "targetPrimary")
	current, _, _ := unstructured.NestedString(db.Object, "status", "currentPrimary")
	if target == "" || target == current {
		return nil
	}
	if err := unstructured.SetNestedField(db.Object, target, "status", "currentPrimary"); err != nil {
		return err
	}
	return w.admin.Status().Update(ctx, db)
}

// scaleDown removes database instances above the Platform's count as CloudNativePG does: only while every instance
// runs ready, the newest one that is not the primary, with its claim.
func (w *copiesWorld) scaleDown(ctx context.Context) error {
	p := &otilm.Platform{}
	db := &unstructured.Unstructured{}
	db.SetGroupVersionKind(databaseGVK)
	if err := w.admin.Get(ctx, client.ObjectKey{Namespace: platform.Namespace, Name: platform.Name}, p); err != nil {
		return client.IgnoreNotFound(err)
	}
	if err := w.admin.Get(ctx, client.ObjectKey{Namespace: platform.Namespace, Name: platform.DatabaseCluster}, db); err != nil {
		return client.IgnoreNotFound(err)
	}
	pods := &corev1.PodList{}
	if err := w.admin.List(ctx, pods, client.InNamespace(platform.Namespace), client.MatchingLabels{"cnpg.io/podRole": "instance"}); err != nil {
		return err
	}
	instances := slices.DeleteFunc(pods.Items, func(p corev1.Pod) bool { return p.DeletionTimestamp != nil })
	if int32(len(instances)) <= p.Spec.Database.Managed.Instances || slices.ContainsFunc(instances, func(p corev1.Pod) bool { return !podReady(&p) }) {
		return nil
	}
	primary, _, _ := unstructured.NestedString(db.Object, "status", "currentPrimary")
	slices.SortFunc(instances, func(a, b corev1.Pod) int { return strings.Compare(b.Name, a.Name) })
	i := slices.IndexFunc(instances, func(p corev1.Pod) bool { return p.Name != primary })
	if i < 0 {
		return nil
	}
	gone := &instances[i]
	if err := w.admin.Delete(ctx, instanceClaim(gone.Name, gone.Spec.NodeName)); client.IgnoreNotFound(err) != nil {
		return err
	}
	return client.IgnoreNotFound(w.admin.Delete(ctx, gone, client.GracePeriodSeconds(0)))
}

// reconcile sizes the Platform as the reconciler renders it for the Appliance and reports it available.
func (w *copiesWorld) reconcile(ctx context.Context) error {
	a, err := appliance(ctx, w.admin)
	if err != nil {
		return err
	}
	s := SizingOf(a)
	p := &otilm.Platform{}
	if err := w.admin.Get(ctx, client.ObjectKey{Namespace: platform.Namespace, Name: platform.Name}, p); err != nil {
		return client.IgnoreNotFound(err)
	}
	if !platform.Applied(p, s) {
		sizePlatform(p, s)
		if err := w.admin.Update(ctx, p); err != nil {
			return err
		}
		p.Status.ObservedGeneration = p.Generation
		meta.SetStatusCondition(&p.Status.Conditions, metav1.Condition{Type: "Available", Status: metav1.ConditionTrue, Reason: "Ready"})
		return w.admin.Status().Update(ctx, p)
	}
	return nil
}

func sizePlatform(p *otilm.Platform, s platform.Sizing) {
	p.Spec.HighAvailability = &otilm.HighAvailabilitySpec{Enabled: s.HighAvailability}
	p.Spec.Database.Managed.Instances = s.Database
	p.Spec.Database.PgBouncer.Instances = s.Pooler
	p.Spec.Messaging.Managed.Replicas = s.Messaging
	p.Spec.Keycloak.Managed.Instances = s.Keycloak
}

// eager reports whether the ILM operator makes the broker again as soon as the old one is gone.
func (w *copiesWorld) eager() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.eagerBroker
}

// collect deletes the StatefulSet of a broker that is gone, leaving its pods, which hang in their pre-stop hook. An
// eager ILM operator makes the broker again first, at the Platform's size, as it reconciles the deletion.
func (w *copiesWorld) collect(ctx context.Context) error {
	broker := w.broker(ctx)
	if broker == nil && !w.absent(ctx, brokerObject(0), "ilm-messaging") {
		return nil
	}
	eager := w.eager()
	if broker == nil && eager {
		p := &otilm.Platform{}
		if err := w.admin.Get(ctx, client.ObjectKey{Namespace: platform.Namespace, Name: platform.Name}, p); err != nil {
			return err
		}
		broker = brokerObject(p.Spec.Messaging.Managed.Replicas)
		w.create(broker)
	}
	sts := &appsv1.StatefulSet{}
	if err := w.admin.Get(ctx, client.ObjectKey{Namespace: platform.Namespace, Name: "ilm-messaging-server"}, sts); err != nil {
		return client.IgnoreNotFound(err)
	}
	if broker != nil && (!eager || metav1.IsControlledBy(sts, broker)) {
		return nil
	}
	return client.IgnoreNotFound(w.admin.Delete(ctx, sts))
}

// release lets a deleted volume claim go once no pod uses it, as its protection does.
func (w *copiesWorld) release(ctx context.Context) error {
	claims := &corev1.PersistentVolumeClaimList{}
	pods := &corev1.PodList{}
	if err := w.admin.List(ctx, claims, client.InNamespace(platform.Namespace)); err != nil {
		return err
	}
	if err := w.admin.List(ctx, pods, client.InNamespace(platform.Namespace)); err != nil {
		return err
	}
	for i := range claims.Items {
		pvc := &claims.Items[i]
		used := slices.ContainsFunc(pods.Items, func(p corev1.Pod) bool {
			return slices.ContainsFunc(p.Spec.Volumes, func(v corev1.Volume) bool {
				return v.PersistentVolumeClaim != nil && v.PersistentVolumeClaim.ClaimName == pvc.Name
			})
		})
		if pvc.DeletionTimestamp != nil && len(pvc.Finalizers) > 0 && !used {
			pvc.Finalizers = nil
			if err := w.admin.Update(ctx, pvc); err != nil {
				return err
			}
		}
	}
	return nil
}

// recreate creates the broker at the Platform's size once the Platform was touched without one and its old
// StatefulSet and first member are gone; for an eager ILM operator, which made the broker already, the StatefulSet
// once the old one is gone.
func (w *copiesWorld) recreate(ctx context.Context) error {
	p := &otilm.Platform{}
	if err := w.admin.Get(ctx, client.ObjectKey{Namespace: platform.Namespace, Name: platform.Name}, p); err != nil {
		return client.IgnoreNotFound(err)
	}
	broker := w.broker(ctx)
	if !w.absent(ctx, &appsv1.StatefulSet{}, "ilm-messaging-server") {
		return nil
	}
	if w.eager() {
		if broker == nil {
			return nil
		}
		sts := brokerSet(p.Spec.Messaging.Managed.Replicas)
		if err := controllerutil.SetControllerReference(broker, sts, w.admin.Scheme()); err != nil {
			return err
		}
		w.create(sts)
		return nil
	}
	if _, touched := p.Annotations[recreateAnnotation]; !touched || !w.absent(ctx, brokerObject(0), "ilm-messaging") ||
		!w.absent(ctx, &corev1.Pod{}, "ilm-messaging-server-0") {
		return nil
	}
	w.create(brokerObject(p.Spec.Messaging.Managed.Replicas))
	w.create(brokerSet(p.Spec.Messaging.Managed.Replicas))
	return nil
}

// restartMember makes the first member of the broker's StatefulSet again, on ilm, with a new claim when its claim is
// gone.
func (w *copiesWorld) restartMember(ctx context.Context) error {
	// Only a pod that is confirmed missing is made again: a read cut off by the end of the test says nothing.
	missing := apierrors.IsNotFound(w.admin.Get(ctx, client.ObjectKey{Namespace: platform.Namespace, Name: "ilm-messaging-server-0"}, &corev1.Pod{}))
	// As the StatefulSet controller, it waits for a claim being deleted to be gone.
	pvc := &corev1.PersistentVolumeClaim{}
	deleting := w.exists(ctx, pvc, "persistence-ilm-messaging-server-0") && pvc.DeletionTimestamp != nil
	if !w.exists(ctx, &appsv1.StatefulSet{}, "ilm-messaging-server") || !missing || deleting {
		return nil
	}
	if broker := w.broker(ctx); broker != nil && !w.exists(ctx, &corev1.PersistentVolumeClaim{}, "persistence-ilm-messaging-server-0") {
		pvc := brokerClaim("ilm-messaging-server-0", "ilm")
		if err := controllerutil.SetControllerReference(broker, pvc, w.admin.Scheme()); err != nil {
			return err
		}
		w.create(pvc)
	}
	w.create(brokerPod("ilm-messaging-server-0", "ilm", true))
	return nil
}

func (w *copiesWorld) broker(ctx context.Context) *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(brokerGVK)
	if w.admin.Get(ctx, client.ObjectKey{Namespace: platform.Namespace, Name: "ilm-messaging"}, u) != nil {
		return nil
	}
	return u
}

func (w *copiesWorld) exists(ctx context.Context, obj client.Object, name string) bool {
	return w.admin.Get(ctx, client.ObjectKey{Namespace: platform.Namespace, Name: name}, obj) == nil
}

// absent reports whether the object name of obj's kind is confirmed missing: a read cut off by the end of the test
// says nothing, and a simulated operator that took it for missing would make the object again.
func (w *copiesWorld) absent(ctx context.Context, obj client.Object, name string) bool {
	return apierrors.IsNotFound(w.admin.Get(ctx, client.ObjectKey{Namespace: platform.Namespace, Name: name}, obj))
}

// gone reports whether the object name of obj's kind is gone or being deleted.
func (w *copiesWorld) gone(obj client.Object, name string) bool {
	err := w.admin.Get(context.Background(), client.ObjectKey{Namespace: platform.Namespace, Name: name}, obj)
	return apierrors.IsNotFound(err) || err == nil && obj.GetDeletionTimestamp() != nil
}

func platformPod(name, node string, ready bool, labels map[string]string, claim string) *corev1.Pod {
	p := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: platform.Namespace, Name: name, Labels: labels},
		Spec: corev1.PodSpec{
			NodeName:   node,
			Containers: []corev1.Container{{Name: "main", Image: "main"}},
			Volumes: []corev1.Volume{{Name: "data", VolumeSource: corev1.VolumeSource{
				PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: claim},
			}}},
		},
		Status: corev1.PodStatus{Phase: corev1.PodRunning},
	}
	if ready {
		p.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
	}
	return p
}

func instancePod(name, node string, ready bool) *corev1.Pod {
	return platformPod(name, node, ready, map[string]string{"cnpg.io/cluster": platform.DatabaseCluster, "cnpg.io/podRole": "instance"}, name)
}

func brokerPod(name, node string, ready bool) *corev1.Pod {
	return platformPod(name, node, ready, map[string]string{"app.kubernetes.io/name": "ilm-messaging"}, "persistence-"+name)
}

// claim is a volume claim the scheduler bound to node.
func claim(name, node string, labels map[string]string) *corev1.PersistentVolumeClaim {
	return &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: platform.Namespace, Name: name, Labels: labels,
			Annotations: map[string]string{"volume.kubernetes.io/selected-node": node},
		},
		Spec: corev1.PersistentVolumeClaimSpec{
			AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			Resources:   corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Gi")}},
		},
	}
}

func instanceClaim(name, node string) *corev1.PersistentVolumeClaim {
	return claim(name, node, map[string]string{"cnpg.io/cluster": platform.DatabaseCluster, "cnpg.io/instanceName": name})
}

func brokerClaim(pod, node string) *corev1.PersistentVolumeClaim {
	return claim("persistence-"+pod, node, map[string]string{"app.kubernetes.io/name": "ilm-messaging"})
}

func brokerObject(replicas int32) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "rabbitmq.com/v1beta1", "kind": "RabbitmqCluster",
		"metadata": map[string]any{"namespace": platform.Namespace, "name": "ilm-messaging"},
		"spec":     map[string]any{"replicas": int64(replicas)},
		"status": map[string]any{"conditions": []any{
			map[string]any{"type": "AllReplicasReady", "status": "True"},
			map[string]any{"type": "ReconcileSuccess", "status": "True"},
		}},
	}}
}

func brokerSet(replicas int32) *appsv1.StatefulSet {
	labels := map[string]string{"app.kubernetes.io/name": "ilm-messaging"}
	return &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{Namespace: platform.Namespace, Name: "ilm-messaging-server"},
		Spec: appsv1.StatefulSetSpec{
			Replicas: &replicas, Selector: &metav1.LabelSelector{MatchLabels: labels},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels},
				Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "rabbitmq", Image: "rabbitmq"}}},
			},
		},
	}
}

func topologyOperatorObject() *appsv1.Deployment {
	labels := map[string]string{"app.kubernetes.io/name": "messaging-topology-operator"}
	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Namespace: "rabbitmq-system", Name: "messaging-topology-operator"},
		Spec: appsv1.DeploymentSpec{
			Selector: &metav1.LabelSelector{MatchLabels: labels},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels},
				Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "manager", Image: "manager"}}},
			},
		},
	}
}

// platformObject is the Platform sized for s and made available.
func platformObject(s platform.Sizing) *otilm.Platform {
	p := &otilm.Platform{
		ObjectMeta: metav1.ObjectMeta{Namespace: platform.Namespace, Name: platform.Name},
		Spec: otilm.PlatformSpec{
			Database:  otilm.DatabaseSpec{Managed: &otilm.ManagedDatabaseSpec{}, PgBouncer: &otilm.PgBouncerSpec{Managed: true}},
			Messaging: otilm.MessagingSpec{Managed: &otilm.ManagedMessagingSpec{}},
			Keycloak:  &otilm.KeycloakSpec{Managed: &otilm.ManagedKeycloakSpec{}},
		},
	}
	sizePlatform(p, s)
	return p
}

// databaseObject is the database cluster of instances with primary.
func databaseObject(primary string, instances, ready int64) *unstructured.Unstructured {
	db := dbCluster(primary)
	_ = unstructured.SetNestedField(db.Object, instances, "spec", "instances")
	_ = unstructured.SetNestedField(db.Object, ready, "status", "readyInstances")
	return db
}

// threeCopies are the platform data of the voting nodes ilm, ilm2 and ilm3: the database instances ilm-db-1 to 3,
// ilm-db-1 the primary, and the broker members 0 to 2, the copies on ilm3 ready when ilm3Ready.
func threeCopies(ilm3Ready bool) []client.Object {
	var objs []client.Object
	for i, node := range []string{"ilm", "ilm2", "ilm3"} {
		ready := node != "ilm3" || ilm3Ready
		instance, pod := "ilm-db-"+string(rune('1'+i)), "ilm-messaging-server-"+string(rune('0'+i))
		objs = append(objs, instancePod(instance, node, ready), instanceClaim(instance, node), brokerPod(pod, node, ready), brokerClaim(pod, node))
	}
	return objs
}

// removedNode is the Appliance while the voting node ilm3 is removed, at step.
func removedNode(step string) *v1alpha1.Appliance {
	a := actionAppliance()
	a.Status.Cluster.Action = &v1alpha1.NodeAction{
		Action: v1alpha1.NodeActionRemove, Node: "ilm3.example.com", Role: v1alpha1.NodeRoleVoting, Step: step,
		StartedAt: metav1.Now(),
	}
	return a
}

// TestRemoveCopiesOfDeadNode: the copies of a node that is gone, its Kubernetes node deleted already, are dropped:
// its broker member is forgotten from a running member, and its database instance's and broker member's claims and
// pods are deleted, without waiting for the node. The remaining copies stay.
func TestRemoveCopiesOfDeadNode(t *testing.T) {
	objs := append(threeCopies(false), readyKubeNode("ilm2", "10.0.1.12", true), databaseObject("ilm-db-1", 3, 2),
		brokerObject(3), brokerSet(3))
	w := newCopiesWorld(t, actionAppliance(), objs...)
	w.disk = []string{member("ilm-messaging-server-0"), member("ilm-messaging-server-1"), member("ilm-messaging-server-2")}
	w.running = w.disk[:2]

	if err := w.copies.RemoveCopies(context.Background(), "ilm3.example.com"); err != nil {
		t.Fatalf("remove the copies of ilm3: %v", err)
	}
	_, execs := w.snapshot()
	forget := slices.IndexFunc(execs, func(e string) bool {
		return strings.Contains(e, "forget_cluster_node "+member("ilm-messaging-server-2"))
	})
	if forget < 0 || strings.HasPrefix(execs[forget], "ilm-messaging-server-2 ") {
		t.Errorf("execs %v, want the member on ilm3 forgotten from a running member", execs)
	}
	for _, name := range []string{"ilm-db-3", "persistence-ilm-messaging-server-2"} {
		if !w.gone(&corev1.PersistentVolumeClaim{}, name) {
			t.Errorf("claim %s stays, want it deleted", name)
		}
	}
	for _, name := range []string{"ilm-db-3", "ilm-messaging-server-2"} {
		if !w.gone(&corev1.Pod{}, name) || w.exists(context.Background(), &corev1.Pod{}, name) {
			t.Errorf("pod %s stays, want it force-deleted", name)
		}
	}
	for _, name := range []string{"ilm-db-1", "ilm-db-2", "persistence-ilm-messaging-server-0", "persistence-ilm-messaging-server-1"} {
		if w.gone(&corev1.PersistentVolumeClaim{}, name) {
			t.Errorf("claim %s of a remaining copy was deleted", name)
		}
	}
}

// TestRemoveCopiesIdempotent: a removal resumed after a leader change runs again from its start and finds its work
// done: the member is not forgotten twice and nothing fails.
func TestRemoveCopiesIdempotent(t *testing.T) {
	objs := append(threeCopies(false), readyKubeNode("ilm2", "10.0.1.12", true), bootedNode("ilm3", "10.0.1.13", true),
		databaseObject("ilm-db-1", 3, 2))
	w := newCopiesWorld(t, actionAppliance(), objs...)
	w.disk = []string{member("ilm-messaging-server-0"), member("ilm-messaging-server-1"), member("ilm-messaging-server-2")}
	w.running = w.disk[:2]
	ctx := context.Background()

	for range 2 {
		if err := w.copies.RemoveCopies(ctx, "ilm3.example.com"); err != nil {
			t.Fatalf("remove the copies of ilm3: %v", err)
		}
	}
	writes, execs := w.snapshot()
	forgets := slices.DeleteFunc(execs, func(e string) bool { return !strings.Contains(e, "forget_cluster_node") })
	if len(forgets) != 1 {
		t.Errorf("forgets %v, want the member forgotten once", forgets)
	}
	deletes := slices.DeleteFunc(writes, func(e string) bool { return !strings.HasPrefix(e, "delete PersistentVolumeClaim") })
	if len(deletes) != 2 {
		t.Errorf("claim deletions %v, want each claim deleted once", deletes)
	}
}

// TestRemoveCopiesOfOnlyBrokerMember: the broker's only member on a node that leaves a cluster of two voting nodes
// has no member to be forgotten from; its claim and pod go, the broker starts anew on the staying node, and the
// topology operator, restarted once, declares ILM's users, permissions and queues on it again.
func TestRemoveCopiesOfOnlyBrokerMember(t *testing.T) {
	a := actionAppliance()
	a.Spec.Cluster.Nodes = a.Spec.Cluster.Nodes[:2]
	objs := []client.Object{
		readyKubeNode("ilm2", "10.0.1.12", true), instancePod("ilm-db-1", "ilm", true), instanceClaim("ilm-db-1", "ilm"),
		databaseObject("ilm-db-1", 1, 1), brokerObject(1), brokerSet(1), topologyOperatorObject(),
		// The member evicted by the drain waits for its claim on ilm2.
		brokerPod("ilm-messaging-server-0", "", false), brokerClaim("ilm-messaging-server-0", "ilm2"),
	}
	w := newCopiesWorld(t, a, objs...)
	w.idleQueues = 1
	ctx := context.Background()
	old := &corev1.PersistentVolumeClaim{}
	if err := w.admin.Get(ctx, client.ObjectKey{Namespace: platform.Namespace, Name: "persistence-ilm-messaging-server-0"}, old); err != nil {
		t.Fatal(err)
	}

	if err := w.copies.RemoveCopies(ctx, "ilm2.example.com"); err != nil {
		t.Fatalf("remove the copies of ilm2: %v", err)
	}
	pvc := &corev1.PersistentVolumeClaim{}
	if err := w.admin.Get(ctx, client.ObjectKey{Namespace: platform.Namespace, Name: "persistence-ilm-messaging-server-0"}, pvc); err == nil && pvc.UID == old.UID {
		t.Error("the claim of the only member stays")
	}
	pod := &corev1.Pod{}
	if err := w.admin.Get(ctx, client.ObjectKey{Namespace: platform.Namespace, Name: "ilm-messaging-server-0"}, pod); err != nil || pod.Spec.NodeName != "ilm" {
		t.Fatalf("the broker did not start anew on ilm: %v", err)
	}
	if got := topologyRestartedFor(t, w.admin); got != string(pod.UID) {
		t.Errorf("topology operator restarted for %q, want the new member %q", got, pod.UID)
	}
	_, execs := w.snapshot()
	if slices.ContainsFunc(execs, func(e string) bool { return strings.Contains(e, "forget_cluster_node") }) {
		t.Errorf("execs %v, want no member forgotten", execs)
	}
	if queues := slices.DeleteFunc(execs, func(e string) bool { return !strings.Contains(e, "list_queues") }); len(queues) < 2 {
		t.Errorf("queue listings %v, want them until ILM's queues have consumers", queues)
	}
}

// TestRemoveCopiesRefusesARunningMember: a broker member that still runs is not forgotten, as it would not rejoin, and
// nothing of the node's data is deleted.
func TestRemoveCopiesRefusesARunningMember(t *testing.T) {
	objs := append(threeCopies(true), readyKubeNode("ilm2", "10.0.1.12", true), bootedNode("ilm3", "10.0.1.13", true),
		databaseObject("ilm-db-1", 3, 3))
	w := newCopiesWorld(t, actionAppliance(), objs...)
	w.disk = []string{member("ilm-messaging-server-0"), member("ilm-messaging-server-1"), member("ilm-messaging-server-2")}
	w.running = w.disk

	err := w.copies.RemoveCopies(context.Background(), "ilm3.example.com")
	if err == nil || !strings.Contains(err.Error(), "still runs") {
		t.Errorf("RemoveCopies = %v, want the running member refused", err)
	}
	if writes, _ := w.snapshot(); len(writes) > 0 {
		t.Errorf("writes %v, want none", writes)
	}
}

func TestNewCopiesDefaults(t *testing.T) {
	c := NewCopies(CopiesDeps{})
	if c.deps.Now == nil || c.deps.Poll != defaultPoll || c.deps.Timeout != CopiesTimeout {
		t.Errorf("deps %+v, want the defaults", c.deps)
	}
}

// TestRemoveCopiesWaitsForFailover: the copies of a node that still holds the database primary are kept until
// CloudNativePG failed over; nothing is forgotten or deleted before, and the wait names the primary.
func TestRemoveCopiesWaitsForFailover(t *testing.T) {
	ctx := context.Background()
	objs := append(threeCopies(false), readyKubeNode("ilm2", "10.0.1.12", true), databaseObject("ilm-db-3", 3, 2),
		brokerObject(3), brokerSet(3))
	w := newCopiesWorld(t, actionAppliance(), objs...)
	w.disk = []string{member("ilm-messaging-server-0"), member("ilm-messaging-server-1"), member("ilm-messaging-server-2")}
	w.running = w.disk[:2]
	w.copies.deps.Timeout = 2 * time.Second

	err := w.copies.RemoveCopies(ctx, "ilm3.example.com")
	if err == nil || !strings.Contains(err.Error(), `"ilm-db-3" is on the node`) {
		t.Errorf("RemoveCopies = %v, want it to wait for the failover of ilm-db-3", err)
	}
	if writes, execs := w.snapshot(); len(writes) > 0 || len(execs) > 0 {
		t.Errorf("writes %v and execs %v before the failover, want none", writes, execs)
	}

	db := databaseObject("ilm-db-1", 3, 2)
	if err := w.admin.Get(ctx, client.ObjectKeyFromObject(db), db); err != nil {
		t.Fatal(err)
	}
	_ = unstructured.SetNestedField(db.Object, "ilm-db-1", "status", "currentPrimary")
	_ = unstructured.SetNestedField(db.Object, "ilm-db-1", "status", "targetPrimary")
	if err := w.admin.Status().Update(ctx, db); err != nil {
		t.Fatal(err)
	}
	w.copies.deps.Timeout = 5 * time.Second
	if err := w.copies.RemoveCopies(ctx, "ilm3.example.com"); err != nil {
		t.Errorf("remove the copies of ilm3 once it failed over: %v", err)
	}
	if !w.gone(&corev1.PersistentVolumeClaim{}, "ilm-db-3") {
		t.Error("the claim of the former primary stays after the failover")
	}
}

// TestRemoveCopiesOfNodeWithoutInstance: a node without a database instance waits for no failover, even while
// CloudNativePG reports no primary or there is no database cluster at all.
func TestRemoveCopiesOfNodeWithoutInstance(t *testing.T) {
	ctx := context.Background()
	objs := []client.Object{
		readyKubeNode("ilm2", "10.0.1.12", true), bootedNode("ilm3", "10.0.1.13", true), databaseObject("", 1, 0),
		instancePod("ilm-db-1", "ilm", true), instanceClaim("ilm-db-1", "ilm"), brokerPod("ilm-messaging-server-0", "ilm2", true),
	}
	w := newCopiesWorld(t, actionAppliance(), objs...)
	w.copies.deps.Timeout = 100 * time.Millisecond

	if err := w.copies.RemoveCopies(ctx, "ilm3.example.com"); err != nil {
		t.Errorf("remove ilm3 while no primary is reported: %v", err)
	}
	if err := w.admin.Delete(ctx, databaseObject("", 1, 0)); err != nil {
		t.Fatal(err)
	}
	if err := w.copies.RemoveCopies(ctx, "ilm3.example.com"); err != nil {
		t.Errorf("remove ilm3 without a database cluster: %v", err)
	}
	if writes, execs := w.snapshot(); len(writes) > 0 || len(execs) > 0 {
		t.Errorf("writes %v and execs %v, want none", writes, execs)
	}
}

func topologyRestartedFor(t *testing.T, c client.Client) string {
	t.Helper()
	d := &appsv1.Deployment{}
	if err := c.Get(context.Background(), client.ObjectKey{Namespace: "rabbitmq-system", Name: "messaging-topology-operator"}, d); err != nil {
		t.Fatal(err)
	}
	return d.Spec.Template.Annotations[brokerAnnotation]
}

// TestRemoveCopiesWaitsForTheRemainingCopies: a removal ends once the remaining copies are healthy, and fails with
// what is not when they do not become so in time.
func TestRemoveCopiesWaitsForTheRemainingCopies(t *testing.T) {
	objs := append(threeCopies(false), readyKubeNode("ilm2", "10.0.1.12", true), databaseObject("ilm-db-1", 3, 2))
	objs[0] = instancePod("ilm-db-1", "ilm", false)
	w := newCopiesWorld(t, actionAppliance(), objs...)
	w.disk = []string{member("ilm-messaging-server-0"), member("ilm-messaging-server-1"), member("ilm-messaging-server-2")}
	w.running = w.disk[:2]
	w.copies.deps.Timeout = 2 * time.Second

	err := w.copies.RemoveCopies(context.Background(), "ilm3.example.com")
	if err == nil || !strings.Contains(err.Error(), "ilm-db-1") {
		t.Errorf("RemoveCopies = %v, want it to wait for the database instance ilm-db-1", err)
	}
}

// shrinkWorld is a cluster of three voting nodes whose voting node ilm3 is removed, at the copies step, with the
// database primary on primary and the Platform and broker at three copies.
func shrinkWorld(t *testing.T, primary string) *copiesWorld {
	t.Helper()
	objs := append(threeCopies(false), readyKubeNode("ilm2", "10.0.1.12", true), bootedNode("ilm3", "10.0.1.13", true),
		databaseObject(primary, 3, 2), platformObject(Sizing(3)), brokerObject(3), brokerSet(3), topologyOperatorObject())
	w := newCopiesWorld(t, removedNode(v1alpha1.ActionStepCopies), objs...)
	w.idleQueues = 1
	return w
}

// TestShrinkRecreatesBroker: going below three voting nodes recreates the broker at one member, which its operator
// cannot scale down to: the reconciler lowers the counts, the broker is deleted with its members hanging in their
// pre-stop hook force-deleted, the Platform is touched for the ILM operator to make it again, the topology operator
// restarts once it is ready and the shrink waits for consumers on ILM's queues. Run again, as after a leader change,
// it finds the broker at its size and does not recreate or restart anything twice.
func TestShrinkRecreatesBroker(t *testing.T) {
	w := shrinkWorld(t, "ilm-db-1")
	ctx := context.Background()

	if err := w.copies.Shrink(ctx, "ilm3.example.com", []string{"ilm.example.com", "ilm2.example.com"}); err != nil {
		t.Fatalf("shrink: %v", err)
	}
	p := &otilm.Platform{}
	if err := w.admin.Get(ctx, client.ObjectKey{Namespace: platform.Namespace, Name: platform.Name}, p); err != nil || !platform.Applied(p, Sizing(2)) {
		t.Errorf("the Platform is not sized for two voting nodes: %v", err)
	}
	broker := w.broker(ctx)
	if broker == nil {
		t.Fatal("the broker was not made again")
	}
	if replicas, _, _ := unstructured.NestedInt64(broker.Object, "spec", "replicas"); replicas != 1 {
		t.Errorf("broker with %d members, want it recreated with one", replicas)
	}
	for _, name := range []string{"ilm-messaging-server-1", "ilm-messaging-server-2"} {
		if w.exists(ctx, &corev1.Pod{}, name) {
			t.Errorf("old member %s stays", name)
		}
	}
	pod := &corev1.Pod{}
	if err := w.admin.Get(ctx, client.ObjectKey{Namespace: platform.Namespace, Name: "ilm-messaging-server-0"}, pod); err != nil {
		t.Fatal(err)
	}
	if got := topologyRestartedFor(t, w.admin); got != string(pod.UID) {
		t.Errorf("topology operator restarted for %q, want the new broker's member %q", got, pod.UID)
	}
	writes, _ := w.snapshot()
	order := []string{
		"delete PersistentVolumeClaim persistence-ilm-messaging-server-0", "delete RabbitmqCluster ilm-messaging",
		"delete Pod ilm-messaging-server-0", "patch Platform ilm",
		"patch Deployment messaging-topology-operator",
	}
	if !inOrder(writes, order) {
		t.Errorf("writes %v, want %v in order", writes, order)
	}

	if err := w.copies.Shrink(ctx, "ilm3.example.com", []string{"ilm.example.com", "ilm2.example.com"}); err != nil {
		t.Fatalf("shrink again: %v", err)
	}
	again, _ := w.snapshot()
	if extra := again[len(writes):]; len(extra) > 0 {
		t.Errorf("shrinking again wrote %v, want nothing", extra)
	}
}

// TestShrinkRecreatesAnEagerlyMadeBroker: a broker the ILM operator makes again as soon as the old one is gone,
// before the Platform is touched, counts as gone; its members and their claims are dropped, so that it does not keep
// the old broker's data.
func TestShrinkRecreatesAnEagerlyMadeBroker(t *testing.T) {
	w := shrinkWorld(t, "ilm-db-1")
	ctx := context.Background()
	sts := &appsv1.StatefulSet{}
	if err := w.admin.Get(ctx, client.ObjectKey{Namespace: platform.Namespace, Name: "ilm-messaging-server"}, sts); err != nil {
		t.Fatal(err)
	}
	if err := controllerutil.SetControllerReference(w.broker(ctx), sts, w.admin.Scheme()); err != nil {
		t.Fatal(err)
	}
	if err := w.admin.Update(ctx, sts); err != nil {
		t.Fatal(err)
	}
	w.mu.Lock()
	w.eagerBroker = true
	w.mu.Unlock()

	if err := w.copies.Shrink(ctx, "ilm3.example.com", []string{"ilm.example.com", "ilm2.example.com"}); err != nil {
		t.Fatalf("shrink: %v", err)
	}
	broker := w.broker(ctx)
	if broker == nil {
		t.Fatal("the broker was not made again")
	}
	if replicas, _, _ := unstructured.NestedInt64(broker.Object, "spec", "replicas"); replicas != 1 {
		t.Errorf("broker with %d members, want one", replicas)
	}
	writes, _ := w.snapshot()
	order := []string{
		"patch Platform ilm", "delete PersistentVolumeClaim persistence-ilm-messaging-server-0",
		"delete RabbitmqCluster ilm-messaging", "delete Pod ilm-messaging-server-0", "patch Platform ilm",
	}
	if !inOrder(writes, order) {
		t.Errorf("writes %v, want %v in order", writes, order)
	}
}

// TestShrinkResumesAMarkedRecreate: a shrink resumed after the broker was deleted and made again at its size, before
// all its old data was dropped, drops the old claims, as the Platform still marks the old broker, keeps the claim the
// new broker made, and clears the mark.
func TestShrinkResumesAMarkedRecreate(t *testing.T) {
	ctx := context.Background()
	p := platformObject(Sizing(2))
	p.Annotations = map[string]string{recreatingAnnotation: "old-broker"}
	objs := append(threeCopies(true), readyKubeNode("ilm2", "10.0.1.12", true), bootedNode("ilm3", "10.0.1.13", true),
		databaseObject("ilm-db-1", 2, 2), p, brokerObject(1), topologyOperatorObject())
	w := newCopiesWorld(t, removedNode(v1alpha1.ActionStepCopies), objs...)
	broker := w.broker(ctx)
	sts := brokerSet(1)
	if err := controllerutil.SetControllerReference(broker, sts, w.admin.Scheme()); err != nil {
		t.Fatal(err)
	}
	w.create(sts)
	fresh := &corev1.PersistentVolumeClaim{}
	if err := w.admin.Get(ctx, client.ObjectKey{Namespace: platform.Namespace, Name: "persistence-ilm-messaging-server-0"}, fresh); err != nil {
		t.Fatal(err)
	}
	if err := controllerutil.SetControllerReference(broker, fresh, w.admin.Scheme()); err != nil {
		t.Fatal(err)
	}
	if err := w.admin.Update(ctx, fresh); err != nil {
		t.Fatal(err)
	}

	if err := w.copies.Shrink(ctx, "ilm3.example.com", []string{"ilm.example.com", "ilm2.example.com"}); err != nil {
		t.Fatalf("shrink: %v", err)
	}
	for _, name := range []string{"persistence-ilm-messaging-server-1", "persistence-ilm-messaging-server-2"} {
		if w.exists(ctx, &corev1.PersistentVolumeClaim{}, name) {
			t.Errorf("old claim %s stays", name)
		}
	}
	pvc := &corev1.PersistentVolumeClaim{}
	if err := w.admin.Get(ctx, client.ObjectKey{Namespace: platform.Namespace, Name: fresh.Name}, pvc); err != nil || pvc.UID != fresh.UID {
		t.Errorf("the new broker's claim was dropped: %v", err)
	}
	if err := w.admin.Get(ctx, client.ObjectKey{Namespace: platform.Namespace, Name: platform.Name}, p); err != nil {
		t.Fatal(err)
	}
	if _, marked := p.Annotations[recreatingAnnotation]; marked {
		t.Error("the Platform still marks the broker as being made again")
	}
	writes, _ := w.snapshot()
	if slices.Contains(writes, "delete RabbitmqCluster ilm-messaging") {
		t.Errorf("writes %v, want the broker made again not deleted", writes)
	}
}

// TestShrinkKeepsABrokerMadeAgainBeforeTheOldSetIsGone: a broker made again while the marked broker's StatefulSet,
// with its old members, lingers is not deleted for that StatefulSet's size.
func TestShrinkKeepsABrokerMadeAgainBeforeTheOldSetIsGone(t *testing.T) {
	ctx := context.Background()
	w := newCopiesWorld(t, removedNode(v1alpha1.ActionStepCopies), brokerObject(1), brokerSet(3))

	mark, err := w.copies.deleteBroker(ctx, w.broker(ctx), "old-broker", 1)
	if err != nil {
		t.Fatal(err)
	}
	if mark != "old-broker" {
		t.Errorf("data of broker %q dropped, want the marked one", mark)
	}
	if writes, _ := w.snapshot(); slices.Contains(writes, "delete RabbitmqCluster ilm-messaging") {
		t.Errorf("writes %v, want the broker made again kept", writes)
	}
}

// TestShrinkDeletesAMarkedBroker: a shrink resumed after the Platform was marked, before the broker was deleted,
// deletes the broker it marks and makes it again at its new size; so does a shrink that finds a mark left by an earlier
// removal on a broker that has grown since.
func TestShrinkDeletesAMarkedBroker(t *testing.T) {
	for name, stale := range map[string]bool{"marked": false, "stale mark": true} {
		t.Run(name, func(t *testing.T) {
			w := shrinkWorld(t, "ilm-db-1")
			ctx := context.Background()
			sts := &appsv1.StatefulSet{}
			if err := w.admin.Get(ctx, client.ObjectKey{Namespace: platform.Namespace, Name: "ilm-messaging-server"}, sts); err != nil {
				t.Fatal(err)
			}
			if err := controllerutil.SetControllerReference(w.broker(ctx), sts, w.admin.Scheme()); err != nil {
				t.Fatal(err)
			}
			if err := w.admin.Update(ctx, sts); err != nil {
				t.Fatal(err)
			}
			uid := string(w.broker(ctx).GetUID())
			if stale {
				uid = "deleted-broker"
			}
			mark, err := json.Marshal(map[string]any{"metadata": map[string]any{"annotations": map[string]string{
				recreatingAnnotation: uid,
			}}})
			if err != nil {
				t.Fatal(err)
			}
			p := &otilm.Platform{}
			p.Namespace, p.Name = platform.Namespace, platform.Name
			if err := w.admin.Patch(ctx, p, client.RawPatch(types.MergePatchType, mark)); err != nil {
				t.Fatal(err)
			}

			if err := w.copies.Shrink(ctx, "ilm3.example.com", []string{"ilm.example.com", "ilm2.example.com"}); err != nil {
				t.Fatalf("shrink: %v", err)
			}
			broker := w.broker(ctx)
			if broker == nil {
				t.Fatal("the broker was not made again")
			}
			if replicas, _, _ := unstructured.NestedInt64(broker.Object, "spec", "replicas"); replicas != 1 {
				t.Errorf("broker with %d members, want one", replicas)
			}
			writes, _ := w.snapshot()
			if !slices.Contains(writes, "delete RabbitmqCluster ilm-messaging") {
				t.Errorf("writes %v, want the broker deleted", writes)
			}
		})
	}
}

// TestShrinkDropsTheLeavingInstance: the database instance of the node that leaves, drained and made again by
// CloudNativePG pending on the cordoned node, is dropped with its claim, which CloudNativePG does not do while it
// waits for that instance to run; the database then comes down to one instance on a staying node, the primary, and
// keeps it rather than the newest.
func TestShrinkDropsTheLeavingInstance(t *testing.T) {
	ctx := context.Background()
	w := shrinkWorld(t, "ilm-db-1")
	pending := &corev1.Pod{}
	if err := w.admin.Get(ctx, client.ObjectKey{Namespace: platform.Namespace, Name: "ilm-db-3"}, pending); err != nil {
		t.Fatal(err)
	}
	if err := w.admin.Delete(ctx, pending, client.GracePeriodSeconds(0)); err != nil {
		t.Fatal(err)
	}
	w.create(instancePod("ilm-db-3", "", false))

	if err := w.copies.Shrink(ctx, "ilm3.example.com", []string{"ilm.example.com", "ilm2.example.com"}); err != nil {
		t.Fatalf("shrink: %v", err)
	}
	pods := &corev1.PodList{}
	if err := w.admin.List(ctx, pods, client.InNamespace(platform.Namespace), client.MatchingLabels{"cnpg.io/podRole": "instance"}); err != nil {
		t.Fatal(err)
	}
	var left []string
	for _, p := range pods.Items {
		left = append(left, p.Name+"@"+p.Spec.NodeName)
	}
	if !slices.Equal(left, []string{"ilm-db-1@ilm"}) {
		t.Errorf("database instances %v, want only the primary ilm-db-1 on ilm", left)
	}
	if !w.gone(&corev1.PersistentVolumeClaim{}, "ilm-db-3") {
		t.Error("the claim of the leaving node's instance stays")
	}
	writes, _ := w.snapshot()
	order := []string{"delete PersistentVolumeClaim ilm-db-3", "delete Pod ilm-db-3", "delete RabbitmqCluster ilm-messaging"}
	if !inOrder(writes, order) {
		t.Errorf("writes %v, want %v in order", writes, order)
	}
}

// TestShrinkResumesARecreate: a shrink resumed after the broker was deleted makes it again: the old members hanging in
// their pre-stop hook are force-deleted after their claims are deleted, before the Platform is touched.
func TestShrinkResumesARecreate(t *testing.T) {
	ctx := context.Background()
	objs := append(threeCopies(true), readyKubeNode("ilm2", "10.0.1.12", true), bootedNode("ilm3", "10.0.1.13", true),
		databaseObject("ilm-db-1", 3, 3), platformObject(Sizing(3)), topologyOperatorObject())
	w := newCopiesWorld(t, removedNode(v1alpha1.ActionStepCopies), objs...)
	for _, name := range []string{"ilm-messaging-server-0", "ilm-messaging-server-1"} {
		if err := w.admin.Delete(ctx, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: platform.Namespace, Name: name}}); err != nil {
			t.Fatal(err)
		}
	}

	if err := w.copies.Shrink(ctx, "ilm3.example.com", []string{"ilm.example.com", "ilm2.example.com"}); err != nil {
		t.Fatalf("shrink: %v", err)
	}
	for _, name := range []string{"persistence-ilm-messaging-server-1", "persistence-ilm-messaging-server-2"} {
		if w.exists(ctx, &corev1.PersistentVolumeClaim{}, name) {
			t.Errorf("old claim %s stays", name)
		}
	}
	writes, _ := w.snapshot()
	order := []string{"delete PersistentVolumeClaim persistence-ilm-messaging-server-1", "delete Pod ilm-messaging-server-1", "patch Platform ilm"}
	if !inOrder(writes, order) || slices.Contains(writes, "delete RabbitmqCluster ilm-messaging") {
		t.Errorf("writes %v, want %v in order without deleting the broker again", writes, order)
	}
	if w.broker(ctx) == nil {
		t.Error("the broker was not made again")
	}
}

// TestShrinkLeavesExternalData: a database and a broker outside the appliance have no copies to switch over or
// recreate; the shrink waits for the counts only, a removal for no copy, and no queues are grown.
func TestShrinkLeavesExternalData(t *testing.T) {
	ctx := context.Background()
	a := removedNode(v1alpha1.ActionStepCopies)
	a.Spec.Platform.Database = &v1alpha1.ExternalDatabase{Host: "db.example.com", Port: 5432, Name: "ilm", CredentialsRef: "db"}
	a.Spec.Platform.Messaging = &v1alpha1.ExternalMessaging{Host: "mq.example.com", Port: 5671, CredentialsRef: "mq"}
	w := newCopiesWorld(t, a, readyKubeNode("ilm2", "10.0.1.12", true), platformObject(Sizing(3)))

	if err := w.copies.Shrink(ctx, "ilm3.example.com", []string{"ilm.example.com", "ilm2.example.com"}); err != nil {
		t.Errorf("shrink: %v", err)
	}
	if err := w.copies.RemoveCopies(ctx, "ilm3.example.com"); err != nil {
		t.Errorf("remove the copies of ilm3: %v", err)
	}
	if err := w.copies.GrowQueues(ctx, "ilm3.example.com"); err != nil {
		t.Errorf("grow the queues onto ilm3: %v", err)
	}
	if writes, execs := w.snapshot(); len(writes) > 0 || len(execs) > 0 {
		t.Errorf("writes %v and execs %v, want none", writes, execs)
	}
}

// TestGrowQueuesOntoNewMembers: once the joining node's member is ready, every ready member ILM's quorum queues lack
// joins them, from that member: the member replacing a lost one, and both new members of a broker that grew from one
// to three. Again it finds them grown; a member that is down is left. A broker below three members, or one outside the
// appliance, has no queues to grow.
func TestGrowQueuesOntoNewMembers(t *testing.T) {
	ctx := context.Background()
	objs := append(threeCopies(true), readyKubeNode("ilm2", "10.0.1.12", true), bootedNode("ilm3", "10.0.1.13", true),
		brokerObject(3), brokerSet(3))
	w := newCopiesWorld(t, actionAppliance(), objs...)
	grows := func() []string {
		_, execs := w.snapshot()
		return slices.DeleteFunc(execs, func(e string) bool { return !strings.Contains(e, "rabbitmq-queues grow") })
	}
	grow := func(pod string) string {
		return "ilm-messaging-server-2 rabbitmq-queues grow " + member(pod) + " all"
	}

	// A replacement: the queues lack the third member.
	w.disk = []string{member("ilm-messaging-server-0"), member("ilm-messaging-server-1"), member("ilm-messaging-server-2")}
	w.running = w.disk
	w.quorum = []string{member("ilm-messaging-server-0"), member("ilm-messaging-server-1")}
	for range 2 {
		if err := w.copies.GrowQueues(ctx, "ilm3.example.com"); err != nil {
			t.Fatalf("grow the queues onto ilm3: %v", err)
		}
	}
	if got, want := grows(), []string{grow("ilm-messaging-server-2")}; !slices.Equal(got, want) {
		t.Errorf("grows %v, want %v once", got, want)
	}

	// A growth from one member: the queues lack the second and third.
	w.mu.Lock()
	w.quorum, w.execs = []string{member("ilm-messaging-server-0")}, nil
	w.mu.Unlock()
	if err := w.copies.GrowQueues(ctx, "ilm3.example.com"); err != nil {
		t.Fatalf("grow the queues of a grown broker: %v", err)
	}
	if got, want := grows(), []string{grow("ilm-messaging-server-1"), grow("ilm-messaging-server-2")}; !slices.Equal(got, want) {
		t.Errorf("grows %v, want %v", got, want)
	}
	if len(w.quorum) != 3 {
		t.Errorf("quorum members %v, want all three", w.quorum)
	}

	// Another member that is down is left; the joining node's member still joins.
	down := &corev1.Pod{}
	if err := w.admin.Get(ctx, client.ObjectKey{Namespace: platform.Namespace, Name: "ilm-messaging-server-1"}, down); err != nil {
		t.Fatal(err)
	}
	down.Status.Conditions = nil
	if err := w.admin.Status().Update(ctx, down); err != nil {
		t.Fatal(err)
	}
	w.mu.Lock()
	w.quorum, w.execs = []string{member("ilm-messaging-server-0")}, nil
	w.mu.Unlock()
	if err := w.copies.GrowQueues(ctx, "ilm3.example.com"); err != nil {
		t.Fatalf("grow the queues with a member down: %v", err)
	}
	if got, want := grows(), []string{grow("ilm-messaging-server-2")}; !slices.Equal(got, want) {
		t.Errorf("grows %v, want %v without the member that is down", got, want)
	}

	sts := &appsv1.StatefulSet{}
	if err := w.admin.Get(ctx, client.ObjectKey{Namespace: platform.Namespace, Name: "ilm-messaging-server"}, sts); err != nil {
		t.Fatal(err)
	}
	one := int32(1)
	sts.Spec.Replicas = &one
	if err := w.admin.Update(ctx, sts); err != nil {
		t.Fatal(err)
	}
	_, before := w.snapshot()
	if err := w.copies.GrowQueues(ctx, "ilm2.example.com"); err != nil {
		t.Errorf("grow the queues of a single member: %v", err)
	}
	if _, after := w.snapshot(); len(after) != len(before) {
		t.Errorf("execs %v, want none below three members", after[len(before):])
	}
}

// TestGrowQueuesWaitsForTheMember: the growth waits for the joining node's member to be ready.
func TestGrowQueuesWaitsForTheMember(t *testing.T) {
	objs := append(threeCopies(false), readyKubeNode("ilm2", "10.0.1.12", true), bootedNode("ilm3", "10.0.1.13", true),
		brokerObject(3), brokerSet(3))
	w := newCopiesWorld(t, actionAppliance(), objs...)
	w.copies.deps.Timeout = 100 * time.Millisecond
	err := w.copies.GrowQueues(context.Background(), "ilm3.example.com")
	// A loaded machine can cut off the first check, so the reason it reports is not asserted: the wait ends at its
	// deadline and nothing runs in the broker meanwhile.
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("GrowQueues = %v, want it to wait for the member until the deadline", err)
	}
	if _, execs := w.snapshot(); len(execs) > 0 {
		t.Errorf("execs %v, want none before the member is ready", execs)
	}
}

// splitWorld is the broker after the voting node ilm was replaced: members 1 and 2 run together with ILM's quorum
// queues, and the new member 0 on ilm formed a broker of its own. The others still know member 0 when stale.
func splitWorld(t *testing.T, stale bool) *copiesWorld {
	t.Helper()
	objs := append(threeCopies(true), brokerObject(3), brokerSet(3))
	w := newCopiesWorld(t, actionAppliance(), objs...)
	w.running = []string{member("ilm-messaging-server-1"), member("ilm-messaging-server-2")}
	w.disk = slices.Clone(w.running)
	if stale {
		w.disk = append(w.disk, member("ilm-messaging-server-0"))
	}
	w.quorum = slices.Clone(w.running)
	w.alone = []string{member("ilm-messaging-server-0")}
	return w
}

// TestGrowQueuesJoinsASplitMember: a member that formed a broker of its own is joined to the running broker before
// the queues grow onto it, after the running broker forgets the member it still knows from before. Again it finds
// the member joined and grown.
func TestGrowQueuesJoinsASplitMember(t *testing.T) {
	joins := []string{
		"ilm-messaging-server-0 rabbitmqctl --quiet --formatter json stop_app",
		"ilm-messaging-server-0 rabbitmqctl --quiet --formatter json reset",
		"ilm-messaging-server-0 rabbitmqctl --quiet --formatter json join_cluster " + member("ilm-messaging-server-1"),
		"ilm-messaging-server-0 rabbitmqctl --quiet --formatter json start_app",
		"ilm-messaging-server-0 rabbitmq-queues grow " + member("ilm-messaging-server-0") + " all",
	}
	forget := "ilm-messaging-server-1 rabbitmqctl --quiet --formatter json forget_cluster_node " + member("ilm-messaging-server-0")
	for _, stale := range []bool{false, true} {
		w := splitWorld(t, stale)
		if err := w.copies.GrowQueues(context.Background(), "ilm.example.com"); err != nil {
			t.Fatalf("stale %v: grow the queues onto the split member: %v", stale, err)
		}
		_, execs := w.snapshot()
		want := joins
		if stale {
			want = append([]string{forget}, joins...)
		}
		if !inOrder(execs, want) {
			t.Errorf("stale %v: execs %v, want %v in order", stale, execs, want)
		}
		if got := slices.Contains(execs, forget); got != stale {
			t.Errorf("stale %v: forgotten %v", stale, got)
		}
		if len(w.quorum) != 3 || len(w.running) != 3 {
			t.Errorf("stale %v: quorum %v, running %v, want all three", stale, w.quorum, w.running)
		}
		if err := w.copies.GrowQueues(context.Background(), "ilm.example.com"); err != nil {
			t.Fatalf("stale %v: grow again: %v", stale, err)
		}
		if _, again := w.snapshot(); slices.ContainsFunc(again[len(execs):], func(e string) bool {
			return strings.Contains(e, "stop_app") || strings.Contains(e, "grow")
		}) {
			t.Errorf("stale %v: execs %v on the second run, want neither a join nor a grow", stale, again[len(execs):])
		}
	}
}

// TestGrowQueuesJoinsAMemberItsStartupProbeHolds: a member that formed a broker of its own is not ready, as its startup
// probe waits for the broker's full size, which it never reaches alone. Once its broker answers, it is joined to the
// running broker and the queues grow onto it.
func TestGrowQueuesJoinsAMemberItsStartupProbeHolds(t *testing.T) {
	ctx := context.Background()
	w := splitWorld(t, false)
	pod := &corev1.Pod{}
	if err := w.admin.Get(ctx, client.ObjectKey{Namespace: platform.Namespace, Name: "ilm-messaging-server-0"}, pod); err != nil {
		t.Fatal(err)
	}
	pod.Status.Conditions = nil
	pod.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "rabbitmq", State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}}}
	if err := w.admin.Status().Update(ctx, pod); err != nil {
		t.Fatal(err)
	}
	if err := w.copies.GrowQueues(ctx, "ilm.example.com"); err != nil {
		t.Fatalf("grow the queues onto the member held back by its startup probe: %v", err)
	}
	want := []string{
		"ilm-messaging-server-0 rabbitmqctl --quiet --formatter json join_cluster " + member("ilm-messaging-server-1"),
		"ilm-messaging-server-0 rabbitmq-queues grow " + member("ilm-messaging-server-0") + " all",
	}
	if _, execs := w.snapshot(); !inOrder(execs, want) {
		t.Errorf("execs %v, want %v in order", execs, want)
	}
	if len(w.quorum) != 3 || len(w.running) != 3 {
		t.Errorf("quorum %v, running %v, want all three", w.quorum, w.running)
	}
}

// TestGrowQueuesWaitsForABootingMember: a member whose container runs and answers while its broker still boots, with
// no running member yet, is neither joined nor reset: the growth waits until the broker lists it running.
func TestGrowQueuesWaitsForABootingMember(t *testing.T) {
	ctx := context.Background()
	w := splitWorld(t, false)
	w.alone = nil
	w.booting = map[string]int{member("ilm-messaging-server-0"): 3}
	pod := &corev1.Pod{}
	if err := w.admin.Get(ctx, client.ObjectKey{Namespace: platform.Namespace, Name: "ilm-messaging-server-0"}, pod); err != nil {
		t.Fatal(err)
	}
	pod.Status.Conditions = nil
	pod.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "rabbitmq", State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}}}
	if err := w.admin.Status().Update(ctx, pod); err != nil {
		t.Fatal(err)
	}
	if err := w.copies.GrowQueues(ctx, "ilm.example.com"); err != nil {
		t.Fatalf("grow the queues onto the booting member: %v", err)
	}
	_, execs := w.snapshot()
	if slices.ContainsFunc(execs, func(e string) bool {
		return strings.Contains(e, "stop_app") || strings.Contains(e, "reset") || strings.Contains(e, "join_cluster")
	}) {
		t.Errorf("execs %v, want the booting member neither stopped, reset nor joined", execs)
	}
	grow := "ilm-messaging-server-0 rabbitmq-queues grow " + member("ilm-messaging-server-0") + " all"
	if !slices.Contains(execs, grow) || len(w.quorum) != 3 {
		t.Errorf("execs %v, quorum %v, want the queues grown onto the member once it runs", execs, w.quorum)
	}
}

// TestGrowQueuesStartsAMemberAJoinLeftStopped: a join cut off after it stopped the member's app, as the leadership
// ended, leaves the member stopped; the resumed growth starts its app again, then joins it and grows the queues.
func TestGrowQueuesStartsAMemberAJoinLeftStopped(t *testing.T) {
	w := splitWorld(t, false)
	w.copies.deps.Timeout = 300 * time.Millisecond
	w.app = map[string]string{"ilm-messaging-server-0": "stopped"}
	if err := w.copies.GrowQueues(context.Background(), "ilm.example.com"); err != nil {
		t.Fatalf("grow the queues onto the stopped member: %v", err)
	}
	want := []string{
		"ilm-messaging-server-0 rabbitmqctl --quiet --formatter json start_app",
		"ilm-messaging-server-0 rabbitmqctl --quiet --formatter json stop_app",
		"ilm-messaging-server-0 rabbitmqctl --quiet --formatter json join_cluster " + member("ilm-messaging-server-1"),
		"ilm-messaging-server-0 rabbitmq-queues grow " + member("ilm-messaging-server-0") + " all",
	}
	if _, execs := w.snapshot(); !inOrder(execs, want) || len(w.quorum) != 3 {
		t.Errorf("execs %v, quorum %v, want %v in order", execs, w.quorum, want)
	}
}

// TestGrowQueuesRefusesASplitBroker: a member that does not join the running broker fails the growth, naming it, with
// nothing grown; a failed join starts the member's app again.
func TestGrowQueuesRefusesASplitBroker(t *testing.T) {
	for _, lost := range []bool{false, true} {
		w := splitWorld(t, false)
		w.joinFails, w.joinLost = !lost, lost
		w.copies.deps.Timeout = 300 * time.Millisecond
		err := w.copies.GrowQueues(context.Background(), "ilm.example.com")
		if err == nil || !strings.Contains(err.Error(), member("ilm-messaging-server-0")) {
			t.Errorf("lost %v: GrowQueues = %v, want an error naming the member", lost, err)
		}
		if lost && !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("lost %v: GrowQueues = %v, want it to wait for the member until the deadline", lost, err)
		}
		_, execs := w.snapshot()
		if slices.ContainsFunc(execs, func(e string) bool { return strings.Contains(e, "grow") }) {
			t.Errorf("lost %v: execs %v, want no grow", lost, execs)
		}
		if len(execs) == 0 {
			t.Fatalf("lost %v: no execs, want the join attempted", lost)
		}
		if last := execs[len(execs)-1]; !lost && !strings.HasSuffix(last, "start_app") {
			t.Errorf("lost %v: last exec %q, want the app started again", lost, last)
		}
	}
}

// TestGrowQueuesKeepsTheBrokerOfAPeerOutside: a member that runs with the others is not reset and joined to a peer
// that runs outside the broker; the growth waits for it to its deadline, fails naming both and runs no join.
func TestGrowQueuesKeepsTheBrokerOfAPeerOutside(t *testing.T) {
	w := splitWorld(t, false)
	w.copies.deps.Timeout = 300 * time.Millisecond
	w.alone = []string{member("ilm-messaging-server-1")}
	w.running = []string{member("ilm-messaging-server-0"), member("ilm-messaging-server-2")}
	w.disk = slices.Clone(w.running)
	w.quorum = slices.Clone(w.running)
	err := w.copies.GrowQueues(context.Background(), "ilm.example.com")
	if err == nil || !strings.Contains(err.Error(), member("ilm-messaging-server-0")) ||
		!strings.Contains(err.Error(), member("ilm-messaging-server-1")) {
		t.Errorf("GrowQueues = %v, want an error naming both members", err)
	}
	_, execs := w.snapshot()
	if slices.ContainsFunc(execs, func(e string) bool {
		return strings.Contains(e, "stop_app") || strings.Contains(e, "reset") || strings.Contains(e, "grow")
	}) {
		t.Errorf("execs %v, want no stop, reset or grow", execs)
	}
}

// inOrder reports whether want are among got in their order.
func inOrder(got, want []string) bool {
	i := 0
	for _, g := range got {
		if i < len(want) && g == want[i] {
			i++
		}
	}
	return i == len(want)
}

// TestShrinkSwitchesPrimaryFirst: a primary on the node that leaves is switched over to a ready instance on a staying
// node before anything else changes.
func TestShrinkSwitchesPrimaryFirst(t *testing.T) {
	w := shrinkWorld(t, "ilm-db-3")
	if err := w.copies.Shrink(context.Background(), "ilm3.example.com", []string{"ilm.example.com", "ilm2.example.com"}); err == nil {
		t.Fatal("shrink switched over a cluster whose instances are not all ready")
	}
	writes, _ := w.snapshot()
	if len(writes) > 0 {
		t.Errorf("writes %v, want none while the primary cannot leave ilm3", writes)
	}

	w = shrinkWorld(t, "ilm-db-3")
	db := databaseObject("ilm-db-3", 3, 3)
	if err := w.admin.Get(context.Background(), client.ObjectKeyFromObject(db), db); err != nil {
		t.Fatal(err)
	}
	_ = unstructured.SetNestedField(db.Object, int64(3), "status", "readyInstances")
	if err := w.admin.Status().Update(context.Background(), db); err != nil {
		t.Fatal(err)
	}
	if err := w.copies.Shrink(context.Background(), "ilm3.example.com", []string{"ilm.example.com", "ilm2.example.com"}); err != nil {
		t.Fatalf("shrink: %v", err)
	}
	writes, _ = w.snapshot()
	if len(writes) == 0 || writes[0] != "status Cluster ilm-db" {
		t.Errorf("writes %v, want the switchover first", writes)
	}
	if err := w.admin.Get(context.Background(), client.ObjectKeyFromObject(db), db); err != nil {
		t.Fatal(err)
	}
	if primary, _, _ := unstructured.NestedString(db.Object, "status", "currentPrimary"); primary != "ilm-db-1" && primary != "ilm-db-2" {
		t.Errorf("primary %s, want an instance on a staying node", primary)
	}
}

// TestShrinkWaitsForTheReconcilerToLowerTheCounts: the reconciler keeps the counts of the voting nodes in the spec
// until the removal reaches its copies step; a shrink before that does not touch the broker.
func TestShrinkWaitsForTheReconcilerToLowerTheCounts(t *testing.T) {
	objs := append(threeCopies(true), readyKubeNode("ilm2", "10.0.1.12", true), bootedNode("ilm3", "10.0.1.13", true),
		databaseObject("ilm-db-1", 3, 3), platformObject(Sizing(3)), brokerObject(3), brokerSet(3), topologyOperatorObject())
	w := newCopiesWorld(t, removedNode(v1alpha1.ActionStepEvict), objs...)
	w.copies.deps.Timeout = 2 * time.Second

	err := w.copies.Shrink(context.Background(), "ilm3.example.com", []string{"ilm.example.com", "ilm2.example.com"})
	if err == nil || !strings.Contains(err.Error(), "Platform") {
		t.Errorf("Shrink = %v, want it to wait for the Platform's sizing", err)
	}
	if w.broker(context.Background()) == nil {
		t.Error("the broker was deleted before the counts were lowered")
	}
}

// TestSizingOfARemoval: a voting node a running or failed removal takes away stops counting from the copies step on,
// while its entry is still in the spec, so that the reconciler keeps the counts the shrink lowered.
func TestSizingOfARemoval(t *testing.T) {
	for _, tc := range []struct {
		name string
		act  *v1alpha1.NodeAction
		want platform.Sizing
	}{
		{"no action", nil, Sizing(3)},
		{"draining", &v1alpha1.NodeAction{Action: v1alpha1.NodeActionRemove, Node: "ilm3.example.com", Step: v1alpha1.ActionStepEvict}, Sizing(3)},
		{"copies", &v1alpha1.NodeAction{Action: v1alpha1.NodeActionRemove, Node: "ilm3.example.com", Step: v1alpha1.ActionStepCopies}, Sizing(2)},
		{"reset", &v1alpha1.NodeAction{Action: v1alpha1.NodeActionRemove, Node: "ilm3.example.com", Step: v1alpha1.ActionStepReset}, Sizing(2)},
		{"failed at copies", &v1alpha1.NodeAction{Action: v1alpha1.NodeActionRemove, Node: "ilm3.example.com", Step: v1alpha1.ActionStepCopies, Failure: ReasonCopiesFailed}, Sizing(2)},
		{"failed at reset", &v1alpha1.NodeAction{Action: v1alpha1.NodeActionRemove, Node: "ilm3.example.com", Step: v1alpha1.ActionStepReset, Failure: ReasonResetFailed}, Sizing(2)},
		{"failed while draining", &v1alpha1.NodeAction{Action: v1alpha1.NodeActionRemove, Node: "ilm3.example.com", Step: v1alpha1.ActionStepEvict, Failure: ReasonDrainTimedOut}, Sizing(3)},
		{"done", &v1alpha1.NodeAction{Action: v1alpha1.NodeActionRemove, Node: "ilm3.example.com", Step: v1alpha1.ActionStepDone}, Sizing(3)},
		{"replace", &v1alpha1.NodeAction{Action: v1alpha1.NodeActionReplace, Node: "ilm3.example.com", Step: v1alpha1.ActionStepCopies}, Sizing(3)},
		{"worker", &v1alpha1.NodeAction{Action: v1alpha1.NodeActionRemove, Node: "ilm4.example.com", Step: v1alpha1.ActionStepCopies}, Sizing(3)},
		{"stray", &v1alpha1.NodeAction{Action: v1alpha1.NodeActionRemove, Node: "ilm5", Stray: true, Step: v1alpha1.ActionStepCopies}, Sizing(3)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := actionAppliance()
			a.Status.Cluster.Action = tc.act
			if got := SizingOf(a); got != tc.want {
				t.Errorf("SizingOf = %+v, want %+v", got, tc.want)
			}
		})
	}
}

// TestBrokerExecIsBounded: an exec whose stream stalls is cut off at the timeout instead of holding the action.
func TestBrokerExecIsBounded(t *testing.T) {
	c := NewCopies(CopiesDeps{Timeout: 50 * time.Millisecond, Exec: func(ctx context.Context, _ kube.Container, _ []string) ([]byte, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}})
	start := time.Now()
	_, err := c.brokerCtl(context.Background(), "ilm-messaging-server-0", "cluster_status")
	if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) > 5*time.Second {
		t.Errorf("brokerCtl = %v after %v, want it cut off at the timeout", err, time.Since(start))
	}
}

func TestPinnedNode(t *testing.T) {
	claimed := &corev1.Pod{Spec: corev1.PodSpec{Volumes: []corev1.Volume{
		{Name: "config"},
		{Name: "data", VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "ilm-db-1"}}},
	}}}
	claims := []corev1.PersistentVolumeClaim{
		{ObjectMeta: metav1.ObjectMeta{Name: "other", Annotations: map[string]string{SelectedNodeAnnotation: "ilm2"}}},
		{ObjectMeta: metav1.ObjectMeta{Name: "ilm-db-1", Annotations: map[string]string{SelectedNodeAnnotation: "ilm"}}},
	}
	running := &corev1.Pod{Spec: corev1.PodSpec{NodeName: "ilm3"}}
	if PinnedNode(claimed, claims) != "ilm" || PinnedNode(running, claims) != "ilm3" || PinnedNode(claimed, nil) != "" {
		t.Error("PinnedNode does not tell the node of a running pod or of an unscheduled pod's volume claim")
	}
}

func TestPinnedPod(t *testing.T) {
	member := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: brokerServer + "-0", Labels: map[string]string{brokerLabel: brokerCluster}}}
	instance := dbPod("ilm-db-1", "ilm", "replica")
	other := readyPod(platform.Namespace, "core", "ilm", map[string]string{brokerLabel: "core"})
	if !PinnedPod(member) || !PinnedPod(instance) || PinnedPod(other) {
		t.Error("PinnedPod does not tell the database instances and messaging members from other pods")
	}
}

// TestPinnedPodsSized: the platform's database instances and messaging members must all exist, at the count of its
// sizing, except those of data the appliance does not run itself.
func TestPinnedPodsSized(t *testing.T) {
	var pods []corev1.Pod
	for i, node := range []string{"ilm", "ilm2", "ilm3"} {
		pods = append(pods, *instancePod("ilm-db-"+string(rune('1'+i)), node, true))
		if i < 2 {
			pods = append(pods, *brokerPod("ilm-messaging-server-"+string(rune('0'+i)), node, true))
		}
	}
	for _, tc := range []struct {
		name     string
		platform *v1alpha1.PlatformSpec
		want     bool
	}{
		{"a broker member missing", nil, false},
		{"an external broker", &v1alpha1.PlatformSpec{Messaging: &v1alpha1.ExternalMessaging{}}, true},
		{"an external database", &v1alpha1.PlatformSpec{Database: &v1alpha1.ExternalDatabase{}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := actionAppliance()
			a.Spec.Platform = tc.platform
			if got := PinnedPodsSized(a, pods); got != tc.want {
				t.Errorf("PinnedPodsSized = %v, want %v", got, tc.want)
			}
		})
	}
}
