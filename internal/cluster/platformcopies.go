package cluster

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	otilm "github.com/OmniTrustILM/operator/api/v1alpha1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/OmniTrustILM/appliance-ng/api/v1alpha1"
	"github.com/OmniTrustILM/appliance-ng/internal/kube"
	"github.com/OmniTrustILM/appliance-ng/internal/peer"
	"github.com/OmniTrustILM/appliance-ng/internal/platform"
)

// CopiesTimeout bounds each wait of Copies: for the database primary, the Platform's sizing, the broker and the
// consumers on ILM's queues.
const CopiesTimeout = 15 * time.Minute

// The broker the ILM operator makes for the managed messaging, its members and what restarts its topology.
const (
	brokerCluster     = platform.Name + "-messaging"
	brokerServer      = brokerCluster + "-server"
	brokerClaimPrefix = "persistence-" + brokerServer + "-"
	brokerContainer   = "rabbitmq"
	brokerLabel       = "app.kubernetes.io/name"
	// brokerMember is the RabbitMQ node name of a member pod, after its pod name.
	brokerMember      = "." + brokerCluster + "-nodes." + platform.Namespace
	topologyNamespace = "rabbitmq-system"
	topologyOperator  = "messaging-topology-operator"
	// brokerAnnotation, on the topology operator's pod template, names the broker member it was restarted for.
	brokerAnnotation = "appliance.otilm.com/broker"
	// recreateAnnotation, on the Platform, is when the broker was deleted for the ILM operator to make it again.
	recreateAnnotation = "appliance.otilm.com/messaging-recreated"
	// recreatingAnnotation, on the Platform, holds the UID of the broker deleted to be made again until its data is
	// dropped.
	recreatingAnnotation = "appliance.otilm.com/messaging-recreating"
	// SelectedNodeAnnotation is the node the scheduler bound a volume claim to.
	SelectedNodeAnnotation = "volume.kubernetes.io/selected-node"
)

var brokerGVK = schema.GroupVersionKind{Group: "rabbitmq.com", Version: "v1beta1", Kind: "RabbitmqCluster"}

// ExecFunc runs cmd in the container c and returns what it wrote to standard output.
type ExecFunc func(ctx context.Context, c kube.Container, cmd []string) ([]byte, error)

// CopiesDeps is what Copies need. Left unset, Now, Poll and Timeout take time.Now and the defaults.
type CopiesDeps struct {
	// Client reads and writes the platform's pods, claims and operator objects, past the cache.
	Client  client.Client
	Exec    ExecFunc
	Log     *slog.Logger
	Now     func() time.Time
	Poll    time.Duration
	Timeout time.Duration
}

// Copies are the platform's copies of data on the voting nodes, rebuilt when a node goes by the procedure the
// platform's operators allow: a node's database instance and broker member are dropped for their operators to make
// again on the node that replaces it, and the broker of a cluster going below three voting nodes is recreated at one
// member, as the RabbitMQ cluster operator does not scale a broker down. Each step finds its work done when it runs
// again, as a resumed node action does.
type Copies struct {
	deps CopiesDeps
}

// NewCopies returns Copies on deps.
func NewCopies(deps CopiesDeps) *Copies {
	if deps.Now == nil {
		deps.Now = time.Now
	}
	if deps.Poll == 0 {
		deps.Poll = defaultPoll
	}
	if deps.Timeout == 0 {
		deps.Timeout = CopiesTimeout
	}
	return &Copies{deps: deps}
}

// nodeData is the platform data of a node: its database instances' and broker members' pods and claims.
type nodeData struct {
	pods    []string
	claims  []corev1.PersistentVolumeClaim
	members []string
}

// RemoveCopies drops the database instance and the broker member of the node with host name node, which may be
// gone: the member is forgotten from a running member, and their claims and pods are deleted without waiting for the
// node. It then waits until the remaining copies are healthy; the operators' new copies wait for a voting node that
// has none. A broker of a single member, which may have started anew on another node, has its topology declared
// again.
func (c *Copies) RemoveCopies(ctx context.Context, node string) error {
	use, err := c.managed(ctx)
	if err != nil {
		return err
	}
	names, err := c.kubeNames(ctx, node)
	if err != nil {
		return err
	}
	pods, claims, err := c.platformData(ctx)
	if err != nil {
		return err
	}
	data := dataOn(pods, claims, names)
	if err := c.dropData(ctx, use, pods, data); err != nil {
		return err
	}
	err = c.wait(ctx, "the remaining platform copies to be healthy", func(ctx context.Context) string { return c.healthy(ctx, use, names) })
	if err != nil {
		return err
	}
	c.deps.Log.Info("platform copies of the node removed", "node", node, "pods", data.pods)
	if !use.messaging {
		return nil
	}
	members, found, err := c.brokerMembers(ctx)
	if err != nil || !found || members > 1 {
		return err
	}
	return c.redeclare(ctx)
}

// dropData drops the database instances and broker members of data, among pods: once the primary failed over from
// them, the members are forgotten from a running member, and their claims and pods are deleted.
func (c *Copies) dropData(ctx context.Context, use managedData, pods []corev1.Pod, data nodeData) error {
	if use.database && slices.ContainsFunc(data.pods, func(p string) bool { return !strings.HasPrefix(p, brokerServer+"-") }) {
		if err := c.awaitFailover(ctx, data.pods); err != nil {
			return err
		}
	}
	if len(data.members) > 0 {
		if err := c.forget(ctx, data.members); err != nil {
			return err
		}
	}
	if err := c.deleteClaims(ctx, data.claims); err != nil {
		return err
	}
	return c.forceDelete(ctx, pods, data.pods)
}

// awaitFailover waits until the database primary is none of the instances named among pods: their claims are about
// to be deleted, and a primary that CloudNativePG did not fail over yet holds the only up-to-date data.
func (c *Copies) awaitFailover(ctx context.Context, pods []string) error {
	return c.wait(ctx, "the database primary to fail over to another node", func(ctx context.Context) string {
		primary, err := c.primary(ctx)
		switch {
		case err != nil:
			return err.Error()
		case primary == "" || slices.Contains(pods, primary):
			return fmt.Sprintf("the database primary %q is on the node; CloudNativePG has not failed over", primary)
		}
		return ""
	})
}

// managedData is the platform data the appliance runs itself rather than outside.
type managedData struct {
	database, messaging bool
}

// managed returns the platform data the appliance runs itself.
func (c *Copies) managed(ctx context.Context) (managedData, error) {
	a, err := appliance(ctx, c.deps.Client)
	if err != nil {
		return managedData{}, err
	}
	return managedOf(a), nil
}

// managedOf returns the platform data the appliance a runs itself.
func managedOf(a *v1alpha1.Appliance) managedData {
	p := a.Spec.Platform
	return managedData{database: p == nil || p.Database == nil, messaging: p == nil || p.Messaging == nil}
}

// kubeNames are the names the Kubernetes node of the host may have: that of its node, when it has one, the host name
// and its first label, as Talos registers the short host name.
func (c *Copies) kubeNames(ctx context.Context, host string) ([]string, error) {
	live, err := kubeNodes(ctx, c.deps.Client)
	if err != nil {
		return nil, err
	}
	names := []string{host, firstLabel(host)}
	if kn := peer.KubeNode(live, v1alpha1.ClusterNode{HostName: host}); kn != nil {
		names = append(names, kn.Name)
	}
	return names, nil
}

// platformData returns the pods and the volume claims of the platform namespace.
func (c *Copies) platformData(ctx context.Context) ([]corev1.Pod, []corev1.PersistentVolumeClaim, error) {
	pods := &corev1.PodList{}
	if err := c.deps.Client.List(ctx, pods, client.InNamespace(platform.Namespace)); err != nil {
		return nil, nil, fmt.Errorf("list the platform's pods: %w", err)
	}
	claims := &corev1.PersistentVolumeClaimList{}
	if err := c.deps.Client.List(ctx, claims, client.InNamespace(platform.Namespace)); err != nil {
		return nil, nil, fmt.Errorf("list the platform's volume claims: %w", err)
	}
	return pods.Items, claims.Items, nil
}

// PinnedPod reports whether p is a database instance or a messaging member, which stay with their node's volume.
func PinnedPod(p *corev1.Pod) bool {
	return isDatabasePod(p) || isBrokerPod(p)
}

// PinnedPodsSized tells whether pods hold as many database instances and messaging members as a is sized for, of the
// data the appliance runs itself.
func PinnedPodsSized(a *v1alpha1.Appliance, pods []corev1.Pod) bool {
	var database, messaging int32
	for i := range pods {
		switch {
		case isDatabasePod(&pods[i]):
			database++
		case isBrokerPod(&pods[i]):
			messaging++
		}
	}
	sized, use := SizingOf(a), managedOf(a)
	return (!use.database || database >= sized.Database) && (!use.messaging || messaging >= sized.Messaging)
}

// PinnedNode is the Kubernetes node the pinned pod p belongs to: the node it runs on, else, while it is not scheduled,
// the node the scheduler bound one of its volume claims, among claims, to; empty when neither is known.
func PinnedNode(p *corev1.Pod, claims []corev1.PersistentVolumeClaim) string {
	if p.Spec.NodeName != "" {
		return p.Spec.NodeName
	}
	for _, v := range p.Spec.Volumes {
		if v.PersistentVolumeClaim == nil {
			continue
		}
		for i := range claims {
			if claims[i].Name == v.PersistentVolumeClaim.ClaimName && claims[i].Annotations[SelectedNodeAnnotation] != "" {
				return claims[i].Annotations[SelectedNodeAnnotation]
			}
		}
	}
	return ""
}

func isDatabasePod(p *corev1.Pod) bool {
	return p.Labels["cnpg.io/cluster"] == platform.DatabaseCluster && p.Labels["cnpg.io/podRole"] == "instance"
}

func isBrokerPod(p *corev1.Pod) bool {
	return p.Labels[brokerLabel] == brokerCluster && strings.HasPrefix(p.Name, brokerServer+"-")
}

// dataOn returns the platform data on the Kubernetes node named one of names: the database instances and broker
// members whose pods run there or whose claims the scheduler bound there. A member evicted by a drain waits, unbound,
// for its claim on the node.
func dataOn(pods []corev1.Pod, claims []corev1.PersistentVolumeClaim, names []string) nodeData {
	var data nodeData
	claimed := map[string]bool{}
	for i := range pods {
		p := &pods[i]
		if !slices.Contains(names, p.Spec.NodeName) || !isDatabasePod(p) && !isBrokerPod(p) {
			continue
		}
		data.pods = append(data.pods, p.Name)
		addClaims(claimed, p)
	}
	for _, pvc := range claims {
		on := claimed[pvc.Name] || slices.Contains(names, pvc.Annotations[SelectedNodeAnnotation])
		if pod := claimPod(&pvc); on && pod != "" {
			data.pods = append(data.pods, pod)
			data.claims = append(data.claims, pvc)
		}
	}
	slices.Sort(data.pods)
	data.pods = slices.Compact(data.pods)
	for _, p := range data.pods {
		if strings.HasPrefix(p, brokerServer+"-") {
			data.members = append(data.members, brokerNode(p))
		}
	}
	return data
}

// database is the database part of d: its instances' pods and claims, without the broker's.
func (d nodeData) database() nodeData {
	return nodeData{
		pods: slices.DeleteFunc(slices.Clone(d.pods), func(p string) bool { return strings.HasPrefix(p, brokerServer+"-") }),
		claims: slices.DeleteFunc(slices.Clone(d.claims), func(pvc corev1.PersistentVolumeClaim) bool {
			return strings.HasPrefix(pvc.Name, brokerClaimPrefix)
		}),
	}
}

// addClaims adds the volume claims p mounts to claimed.
func addClaims(claimed map[string]bool, p *corev1.Pod) {
	for _, v := range p.Spec.Volumes {
		if v.PersistentVolumeClaim != nil {
			claimed[v.PersistentVolumeClaim.ClaimName] = true
		}
	}
}

// claimPod is the pod of the database instance or broker member whose data pvc holds; empty for another claim.
func claimPod(pvc *corev1.PersistentVolumeClaim) string {
	if instance := pvc.Labels["cnpg.io/instanceName"]; pvc.Labels["cnpg.io/cluster"] == platform.DatabaseCluster && instance != "" {
		return instance
	}
	if member, broker := strings.CutPrefix(pvc.Name, "persistence-"); broker && strings.HasPrefix(pvc.Name, brokerClaimPrefix) {
		return member
	}
	return ""
}

// brokerNode is the RabbitMQ node name of the broker member in pod.
func brokerNode(pod string) string {
	return "rabbit@" + pod + brokerMember
}

// memberStatus is what rabbitmqctl cluster_status reports of the broker's members.
type memberStatus struct {
	Disk    []string `json:"disk_nodes"`
	Running []string `json:"running_nodes"`
}

// forget forgets members from a running member of the broker, those it still knows. Members that are the whole broker
// have no member to be forgotten from; the broker starts anew. A member that still runs is refused: a forgotten member
// that comes back would not rejoin.
func (c *Copies) forget(ctx context.Context, members []string) error {
	runner, err := c.otherRunner(ctx, members)
	if err != nil {
		return err
	}
	if runner == "" {
		c.deps.Log.Warn("the node held the broker's only member; the broker starts anew", "members", members)
		return nil
	}
	status, err := c.clusterStatus(ctx, runner)
	if err != nil {
		return err
	}
	return c.forgetFrom(ctx, runner, status, members)
}

// otherRunner waits for a ready broker member other than members and returns its pod; empty when members are the
// whole broker.
func (c *Copies) otherRunner(ctx context.Context, members []string) (string, error) {
	runner := ""
	err := c.wait(ctx, "a running broker member", func(ctx context.Context) string {
		pods, _, err := c.platformData(ctx)
		if err != nil {
			return err.Error()
		}
		others := slices.DeleteFunc(pods, func(p corev1.Pod) bool {
			return !isBrokerPod(&p) || p.DeletionTimestamp != nil || slices.Contains(members, brokerNode(p.Name))
		})
		runner = ""
		if i := slices.IndexFunc(others, func(p corev1.Pod) bool { return podReady(&p) }); i >= 0 {
			runner = others[i].Name
		}
		if runner == "" && len(others) > 0 {
			return "no other broker member is ready"
		}
		return ""
	})
	return runner, err
}

// forgetFrom forgets members from the broker member in the pod runner, those its status lists; one that still runs is
// refused.
func (c *Copies) forgetFrom(ctx context.Context, runner string, status memberStatus, members []string) error {
	for _, m := range members {
		switch {
		case !slices.Contains(status.Disk, m):
			continue
		case slices.Contains(status.Running, m):
			return fmt.Errorf("broker member %s still runs", m)
		}
		if _, err := c.brokerCtl(ctx, runner, "forget_cluster_node", m); err != nil {
			return fmt.Errorf("forget broker member %s: %w", m, err)
		}
		c.deps.Log.Info("broker member forgotten", "member", m, "from", runner)
	}
	return nil
}

// clusterStatus returns the broker's members as the member in pod sees them.
func (c *Copies) clusterStatus(ctx context.Context, pod string) (memberStatus, error) {
	var status memberStatus
	out, err := c.brokerCtl(ctx, pod, "cluster_status")
	if err != nil {
		return status, err
	}
	if err := json.Unmarshal(out, &status); err != nil {
		return status, fmt.Errorf("read the broker's cluster status: %w", err)
	}
	return status, nil
}

// brokerCtl runs rabbitmqctl with args in the broker member pod, its output JSON.
func (c *Copies) brokerCtl(ctx context.Context, pod string, args ...string) ([]byte, error) {
	return c.brokerExec(ctx, pod, "rabbitmqctl "+args[0], append([]string{"rabbitmqctl", "--quiet", "--formatter", "json"}, args...))
}

// brokerExec runs cmd, described by what, in the broker member pod, for at most the timeout: a stalled exec stream
// must not hold the action.
func (c *Copies) brokerExec(ctx context.Context, pod, what string, cmd []string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, c.deps.Timeout)
	defer cancel()
	out, err := c.deps.Exec(ctx, kube.Container{Namespace: platform.Namespace, Pod: pod, Name: brokerContainer}, cmd)
	if err != nil {
		return nil, fmt.Errorf("%s in %s: %w", what, pod, err)
	}
	return out, nil
}

// deleteClaims deletes claims without waiting for them: their protection holds them until their pods are gone.
func (c *Copies) deleteClaims(ctx context.Context, claims []corev1.PersistentVolumeClaim) error {
	for i := range claims {
		if claims[i].DeletionTimestamp != nil {
			continue
		}
		err := c.deps.Client.Delete(ctx, &claims[i], client.Preconditions{UID: ptr.To(claims[i].UID)})
		if client.IgnoreNotFound(err) != nil && !apierrors.IsConflict(err) {
			return fmt.Errorf("delete volume claim %s: %w", claims[i].Name, err)
		}
		c.deps.Log.Info("volume claim deleted", "claim", claims[i].Name)
	}
	return nil
}

// forceDelete deletes the pods named names at once, without waiting for their node to confirm: it may be gone, and a
// broker member's pre-stop hook waits for the other members for days.
func (c *Copies) forceDelete(ctx context.Context, pods []corev1.Pod, names []string) error {
	for i := range pods {
		if !slices.Contains(names, pods[i].Name) {
			continue
		}
		if err := c.deps.Client.Delete(ctx, &pods[i], client.GracePeriodSeconds(0)); client.IgnoreNotFound(err) != nil {
			return fmt.Errorf("delete pod %s: %w", pods[i].Name, err)
		}
		c.deps.Log.Info("pod deleted", "pod", pods[i].Name)
	}
	return nil
}

// healthy returns why the platform copies are not healthy yet, "" once they are: none runs on the node named one of
// names, those on other nodes are ready, the database primary among them, and the broker has a ready member, of the
// data the appliance runs itself. The copies the operators make again wait, unscheduled, for a node.
func (c *Copies) healthy(ctx context.Context, use managedData, names []string) string {
	pods, _, err := c.platformData(ctx)
	if err != nil {
		return err.Error()
	}
	primary := ""
	if use.database {
		if primary, err = c.primary(ctx); err != nil {
			return err.Error()
		}
	}
	brokerReady, primaryReady := false, false
	for i := range pods {
		p := &pods[i]
		switch {
		case !isDatabasePod(p) && !isBrokerPod(p), p.Spec.NodeName == "", ended(p):
			continue
		case slices.Contains(names, p.Spec.NodeName):
			return fmt.Sprintf("pod %s is still on node %s", p.Name, p.Spec.NodeName)
		case !podReady(p):
			return fmt.Sprintf("pod %s is not ready", p.Name)
		}
		brokerReady = brokerReady || isBrokerPod(p)
		primaryReady = primaryReady || p.Name == primary
	}
	switch {
	case primary != "" && !primaryReady:
		return fmt.Sprintf("the database primary %s is not ready", primary)
	case use.messaging && !brokerReady:
		return "no broker member is ready"
	}
	return ""
}

// ended reports whether the pod p ran to its end.
func ended(p *corev1.Pod) bool {
	return p.Status.Phase == corev1.PodSucceeded || p.Status.Phase == corev1.PodFailed
}

// primary returns the current primary of the database cluster, "" when it reports none or there is no cluster.
func (c *Copies) primary(ctx context.Context) (string, error) {
	db := &unstructured.Unstructured{}
	db.SetGroupVersionKind(databaseGVK)
	err := c.deps.Client.Get(ctx, client.ObjectKey{Namespace: platform.Namespace, Name: platform.DatabaseCluster}, db)
	switch {
	case apierrors.IsNotFound(err):
		return "", nil
	case err != nil:
		return "", fmt.Errorf("read the database cluster: %w", err)
	}
	primary, _, _ := unstructured.NestedString(db.Object, "status", "currentPrimary")
	return primary, nil
}

// wait waits until why reports nothing, for at most the timeout, and fails with what it reported last before the
// deadline, not with the deadline cutting off a check.
func (c *Copies) wait(ctx context.Context, what string, why func(context.Context) string) error {
	last := ""
	err := poll(ctx, c.deps.Poll, c.deps.Timeout, func(ctx context.Context) bool {
		reason := why(ctx)
		if ctx.Err() == nil || last == "" {
			last = reason
		}
		return reason == ""
	})
	if err != nil {
		return fmt.Errorf("wait for %s: %s: %w", what, last, err)
	}
	return nil
}

// Shrink lowers the platform to the voting nodes with host names staying, fewer than three, as the voting node with
// host name node leaves: it switches the database primary over to a staying node, waits for the reconciler to lower
// the counts, which it does once the removal of the node reaches its copies step, drops the database instance of the
// node and recreates the broker at its new size. A database or broker outside the appliance is left.
func (c *Copies) Shrink(ctx context.Context, node string, staying []string) error {
	use, err := c.managed(ctx)
	if err != nil {
		return err
	}
	names, err := c.hostsNames(ctx, staying)
	if err != nil {
		return err
	}
	if use.database {
		if err := c.primaryOn(ctx, names); err != nil {
			return err
		}
	}
	want := Sizing(len(staying))
	if err := c.awaitSizing(ctx, want); err != nil {
		return err
	}
	c.deps.Log.Info("platform sized for the staying voting nodes", "staying", staying)
	if use.database {
		if err := c.lowerDatabase(ctx, node, names, want.Database); err != nil {
			return err
		}
	}
	if !use.messaging {
		return nil
	}
	if err := c.recreateBroker(ctx, want.Messaging); err != nil {
		return err
	}
	return c.redeclare(ctx)
}

// hostsNames are the names the Kubernetes nodes of hosts may have.
func (c *Copies) hostsNames(ctx context.Context, hosts []string) ([]string, error) {
	var names []string
	for _, host := range hosts {
		n, err := c.kubeNames(ctx, host)
		if err != nil {
			return nil, err
		}
		names = append(names, n...)
	}
	return names, nil
}

// awaitSizing waits until the Platform is applied at want.
func (c *Copies) awaitSizing(ctx context.Context, want platform.Sizing) error {
	return c.wait(ctx, "the Platform sized for the staying voting nodes", func(ctx context.Context) string {
		p := &otilm.Platform{}
		if err := c.deps.Client.Get(ctx, client.ObjectKey{Namespace: platform.Namespace, Name: platform.Name}, p); err != nil {
			return err.Error()
		}
		if !platform.Applied(p, want) {
			return "the Platform is not applied at the lower counts"
		}
		return ""
	})
}

// lowerDatabase drops the database instance of the voting node with host name node, which leaves, and waits until the
// database runs instances instances, each on the Kubernetes node named one of names. CloudNativePG does not scale down
// while an instance does not run, as that of a drained node does not, and would remove the newest instance rather than
// the one on the node that leaves.
func (c *Copies) lowerDatabase(ctx context.Context, node string, names []string, instances int32) error {
	leaving, err := c.kubeNames(ctx, node)
	if err != nil {
		return err
	}
	pods, claims, err := c.platformData(ctx)
	if err != nil {
		return err
	}
	data := dataOn(pods, claims, leaving).database()
	if err := c.dropData(ctx, managedData{database: true}, pods, data); err != nil {
		return err
	}
	err = c.wait(ctx, "the database to run on the staying voting nodes only", func(ctx context.Context) string {
		return c.databaseOn(ctx, names, instances)
	})
	if err != nil {
		return err
	}
	c.deps.Log.Info("database lowered to the staying voting nodes", "node", node, "dropped", data.pods, "instances", instances)
	return nil
}

// databaseOn returns why the database does not run instances ready instances, each on the Kubernetes node named one of
// names, "" once it does.
func (c *Copies) databaseOn(ctx context.Context, names []string, instances int32) string {
	pods, _, err := c.platformData(ctx)
	if err != nil {
		return err.Error()
	}
	var count int32
	for i := range pods {
		p := &pods[i]
		switch {
		case !isDatabasePod(p) || p.DeletionTimestamp != nil || ended(p):
			continue
		case !slices.Contains(names, p.Spec.NodeName):
			return fmt.Sprintf("database instance %s is not on a staying voting node", p.Name)
		case !podReady(p):
			return fmt.Sprintf("database instance %s is not ready", p.Name)
		}
		count++
	}
	if count != instances {
		return fmt.Sprintf("%d database instances run, want %d", count, instances)
	}
	return ""
}

// primaryOn switches the database primary over to a ready instance on the Kubernetes node named one of names, unless
// it runs there.
func (c *Copies) primaryOn(ctx context.Context, names []string) error {
	primary, err := c.primary(ctx)
	if err != nil {
		return err
	}
	pods, _, err := c.platformData(ctx)
	if err != nil {
		return err
	}
	target := ""
	for i := range pods {
		p := &pods[i]
		switch {
		case !isDatabasePod(p) || p.DeletionTimestamp != nil || !slices.Contains(names, p.Spec.NodeName):
		case p.Name == primary:
			return nil
		case target == "" && podReady(p):
			target = p.Name
		}
	}
	if target == "" {
		return fmt.Errorf("the database primary %s is not on a staying node and none of their instances is ready", primary)
	}
	c.deps.Log.Info("database switchover to a staying node", "instance", target)
	return switchPrimary(ctx, c.deps.Client, target, c.deps.Now(), c.deps.Poll, c.deps.Timeout)
}

// recreateBroker deletes the claims of a broker that has more members than replicas, then the broker, with its
// StatefulSet, force-deletes its members, so that the new broker does not start on the old one's data, and touches the
// Platform for the ILM operator to make it again. A broker deleted already is made again the same way; one at its size
// is left, without old members that hang in their pre-stop hook. The ILM operator may make the broker again as soon as
// the old one is gone, before the Platform is touched: the Platform is marked with the old broker's UID before the
// deletion, and while it is, the old data is dropped whatever the new broker's size.
func (c *Copies) recreateBroker(ctx context.Context, replicas int32) error {
	broker, err := c.broker(ctx)
	if err != nil {
		return err
	}
	mark, err := c.recreating(ctx)
	if err != nil {
		return err
	}
	switch {
	case broker != nil && broker.GetDeletionTimestamp() == nil:
		if mark, err = c.deleteBroker(ctx, broker, mark, replicas); err != nil || mark == "" {
			return err
		}
	case mark == "" && broker != nil:
		mark = string(broker.GetUID())
	}
	if err := c.wait(ctx, "the broker and its StatefulSet to be gone", c.brokerGone); err != nil {
		return err
	}
	if err := c.dropBrokerClaims(ctx, mark); err != nil {
		return err
	}
	return c.touchPlatform(ctx)
}

// deleteBroker deletes the live broker when it has more members than replicas or the Platform marks it, mark, and
// returns the UID of the broker whose data is to be dropped: the one deleted, the one marked when broker was made
// again at its size or while the marked broker's StatefulSet lingers, "" when there is none. Its claims are deleted first: being deleted, they are not mounted by a
// broker made again before the old members are gone.
func (c *Copies) deleteBroker(ctx context.Context, broker *unstructured.Unstructured, mark string, replicas int32) (string, error) {
	uid := string(broker.GetUID())
	if mark != uid {
		set, err := c.brokerSet(ctx)
		if err != nil {
			return "", err
		}
		sized := set == nil || setMembers(set) <= replicas
		switch {
		case mark != "" && (sized || !metav1.IsControlledBy(set, broker)):
			return mark, nil
		case sized:
			return "", c.forceDeleteMembers(ctx, false)
		}
		if err := c.patchPlatform(ctx, map[string]any{recreatingAnnotation: uid}); err != nil {
			return "", fmt.Errorf("mark the broker as being made again: %w", err)
		}
	}
	_, old, err := c.oldBrokerClaims(ctx, uid)
	if err != nil {
		return "", err
	}
	if err := c.deleteClaims(ctx, old); err != nil {
		return "", err
	}
	if err := c.deps.Client.Delete(ctx, broker, client.Preconditions{UID: ptr.To(broker.GetUID())}); client.IgnoreNotFound(err) != nil && !apierrors.IsConflict(err) {
		return "", fmt.Errorf("delete the broker: %w", err)
	}
	c.deps.Log.Info("broker deleted to be made again", "replicas", replicas)
	return uid, nil
}

// recreating returns the UID of the broker the Platform marks as being made again, "" when it marks none.
func (c *Copies) recreating(ctx context.Context) (string, error) {
	p := &otilm.Platform{}
	if err := c.deps.Client.Get(ctx, client.ObjectKey{Namespace: platform.Namespace, Name: platform.Name}, p); err != nil {
		return "", fmt.Errorf("read the Platform: %w", err)
	}
	return p.Annotations[recreatingAnnotation], nil
}

// brokerGone returns why the deleted broker or its StatefulSet is not gone yet, "" once both are. A broker that is not
// being deleted and the StatefulSet it controls are the ones made again.
func (c *Copies) brokerGone(ctx context.Context) string {
	broker, err := c.broker(ctx)
	switch {
	case err != nil:
		return err.Error()
	case broker != nil && broker.GetDeletionTimestamp() != nil:
		return "the broker is being deleted"
	}
	set, err := c.brokerSet(ctx)
	switch {
	case err != nil:
		return err.Error()
	case set != nil && (set.DeletionTimestamp != nil || broker == nil || !metav1.IsControlledBy(set, broker)):
		return "the broker's StatefulSet is not gone"
	}
	return ""
}

// forceDeleteMembers force-deletes the broker's member pods, all or those being deleted.
func (c *Copies) forceDeleteMembers(ctx context.Context, all bool) error {
	pods, _, err := c.platformData(ctx)
	if err != nil {
		return err
	}
	var members []string
	for i := range pods {
		if isBrokerPod(&pods[i]) && (all || pods[i].DeletionTimestamp != nil) {
			members = append(members, pods[i].Name)
		}
	}
	return c.forceDelete(ctx, pods, members)
}

// dropBrokerClaims deletes the old broker's volume claims, force-deletes the members that hold them and waits until
// those claims are gone. The claims go first: a StatefulSet does not make a member again on a claim being deleted. A
// member made before the deletion was seen still holds its claim, and is force-deleted again.
func (c *Copies) dropBrokerClaims(ctx context.Context, mark string) error {
	pods, old, err := c.oldBrokerClaims(ctx, mark)
	if err != nil {
		return err
	}
	if err := c.deleteClaims(ctx, old); err != nil {
		return err
	}
	for i := range old {
		if err := c.forceDeleteHolders(ctx, pods, old[i].Name); err != nil {
			return err
		}
	}
	return c.wait(ctx, "the old broker's volume claims to be gone", func(ctx context.Context) string {
		pods, now, err := c.platformData(ctx)
		if err != nil {
			return err.Error()
		}
		for i := range now {
			if !slices.ContainsFunc(old, func(pvc corev1.PersistentVolumeClaim) bool { return pvc.UID == now[i].UID }) {
				continue
			}
			if err := c.forceDeleteHolders(ctx, pods, now[i].Name); err != nil {
				return err.Error()
			}
			return fmt.Sprintf("volume claim %s is not gone", now[i].Name)
		}
		return ""
	})
}

// oldBrokerClaims returns the platform's pods and the volume claims of broker members that belong to the broker
// deleted, the one whose UID is mark: those it controls and those no broker controls.
func (c *Copies) oldBrokerClaims(ctx context.Context, mark string) ([]corev1.Pod, []corev1.PersistentVolumeClaim, error) {
	pods, all, err := c.platformData(ctx)
	return pods, slices.DeleteFunc(all, func(pvc corev1.PersistentVolumeClaim) bool {
		owner := metav1.GetControllerOf(&pvc)
		return !strings.HasPrefix(pvc.Name, brokerClaimPrefix) || owner != nil && string(owner.UID) != mark
	}), err
}

// forceDeleteHolders force-deletes the pods, among pods, that mount the volume claim named claim, each only while it
// is the pod listed: a member made again in its place is left.
func (c *Copies) forceDeleteHolders(ctx context.Context, pods []corev1.Pod, claim string) error {
	for i := range pods {
		if !slices.ContainsFunc(pods[i].Spec.Volumes, func(v corev1.Volume) bool {
			return v.PersistentVolumeClaim != nil && v.PersistentVolumeClaim.ClaimName == claim
		}) {
			continue
		}
		err := c.deps.Client.Delete(ctx, &pods[i], client.GracePeriodSeconds(0), client.Preconditions{UID: ptr.To(pods[i].UID)})
		if client.IgnoreNotFound(err) != nil && !apierrors.IsConflict(err) {
			return fmt.Errorf("delete pod %s: %w", pods[i].Name, err)
		}
		c.deps.Log.Info("pod deleted", "pod", pods[i].Name)
	}
	return nil
}

// touchPlatform changes the Platform, so that the ILM operator reconciles it and makes the broker again, and clears
// its mark of a broker being made again.
func (c *Copies) touchPlatform(ctx context.Context) error {
	if err := c.patchPlatform(ctx, map[string]any{
		recreateAnnotation: c.deps.Now().UTC().Format(time.RFC3339), recreatingAnnotation: nil,
	}); err != nil {
		return fmt.Errorf("touch the Platform for the broker to be made again: %w", err)
	}
	c.deps.Log.Info("Platform touched for the ILM operator to make the broker again")
	return nil
}

// patchPlatform merges annotations into the Platform's; a nil value removes one.
func (c *Copies) patchPlatform(ctx context.Context, annotations map[string]any) error {
	patch, err := json.Marshal(map[string]any{"metadata": map[string]any{"annotations": annotations}})
	if err != nil {
		return err
	}
	p := &otilm.Platform{}
	p.Namespace, p.Name = platform.Namespace, platform.Name
	return c.deps.Client.Patch(ctx, p, client.RawPatch(types.MergePatchType, patch), client.FieldOwner(kube.ManagerFieldManager))
}

// broker returns the RabbitmqCluster, nil when there is none.
func (c *Copies) broker(ctx context.Context) (*unstructured.Unstructured, error) {
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(brokerGVK)
	err := c.deps.Client.Get(ctx, client.ObjectKey{Namespace: platform.Namespace, Name: brokerCluster}, u)
	switch {
	case apierrors.IsNotFound(err):
		return nil, nil
	case err != nil:
		return nil, fmt.Errorf("read the broker: %w", err)
	}
	return u, nil
}

// brokerSet returns the broker's StatefulSet, nil when there is none.
func (c *Copies) brokerSet(ctx context.Context) (*appsv1.StatefulSet, error) {
	sts := &appsv1.StatefulSet{}
	err := c.deps.Client.Get(ctx, client.ObjectKey{Namespace: platform.Namespace, Name: brokerServer}, sts)
	switch {
	case apierrors.IsNotFound(err):
		return nil, nil
	case err != nil:
		return nil, fmt.Errorf("read the broker's StatefulSet: %w", err)
	}
	return sts, nil
}

// brokerMembers returns how many members the broker's StatefulSet has, and whether there is one.
func (c *Copies) brokerMembers(ctx context.Context) (int32, bool, error) {
	sts, err := c.brokerSet(ctx)
	if err != nil || sts == nil {
		return 0, false, err
	}
	return setMembers(sts), true, nil
}

// setMembers returns how many members a StatefulSet asks for.
func setMembers(sts *appsv1.StatefulSet) int32 {
	if sts.Spec.Replicas == nil {
		return 1
	}
	return *sts.Spec.Replicas
}

// queue is a queue as rabbitmqctl list_queues reports it.
type queue struct {
	Consumers int `json:"consumers"`
}

// redeclare waits until the broker is ready, restarts the topology operator once for its first member, as it
// declares ILM's users, permissions and queues on a new broker only when it starts, and waits until ILM's queues have
// consumers again.
func (c *Copies) redeclare(ctx context.Context) error {
	var first corev1.Pod
	err := c.wait(ctx, "the broker to be ready", func(ctx context.Context) string {
		why, pod := c.brokerReady(ctx)
		if pod != nil {
			first = *pod
		}
		return why
	})
	if err != nil {
		return err
	}
	if err := c.restartTopology(ctx, string(first.UID)); err != nil {
		return err
	}
	err = c.wait(ctx, "consumers on ILM's queues", func(ctx context.Context) string {
		out, err := c.brokerCtl(ctx, first.Name, "list_queues", "name", "consumers")
		if err != nil {
			return err.Error()
		}
		var queues []queue
		if err := json.Unmarshal(out, &queues); err != nil {
			return fmt.Sprintf("read the broker's queues: %v", err)
		}
		if !slices.ContainsFunc(queues, func(q queue) bool { return q.Consumers > 0 }) {
			return "no queue has a consumer"
		}
		return ""
	})
	if err != nil {
		return err
	}
	c.deps.Log.Info("the broker serves ILM's queues again", "member", first.Name)
	return nil
}

// brokerReady returns why the broker is not ready yet, "" once it reports all its members ready, and its first
// member once that runs ready.
func (c *Copies) brokerReady(ctx context.Context) (string, *corev1.Pod) {
	broker, err := c.broker(ctx)
	switch {
	case err != nil:
		return err.Error(), nil
	case broker == nil || broker.GetDeletionTimestamp() != nil:
		return "the broker is not made yet", nil
	}
	conditions, _, _ := unstructured.NestedSlice(broker.Object, "status", "conditions")
	ready := slices.ContainsFunc(conditions, func(c any) bool {
		m, _ := c.(map[string]any)
		return m["type"] == "AllReplicasReady" && m["status"] == "True"
	})
	if !ready {
		return "the broker does not report all its members ready", nil
	}
	pods, _, err := c.platformData(ctx)
	if err != nil {
		return err.Error(), nil
	}
	i := slices.IndexFunc(pods, func(p corev1.Pod) bool { return p.Name == brokerServer+"-0" })
	if i < 0 || pods[i].DeletionTimestamp != nil || !podReady(&pods[i]) {
		return "the broker's first member is not ready", nil
	}
	return "", &pods[i]
}

// restartTopology restarts the topology operator, unless it was restarted for the broker member member already.
func (c *Copies) restartTopology(ctx context.Context, member string) error {
	d := &appsv1.Deployment{}
	if err := c.deps.Client.Get(ctx, client.ObjectKey{Namespace: topologyNamespace, Name: topologyOperator}, d); err != nil {
		return fmt.Errorf("read the topology operator: %w", err)
	}
	if d.Spec.Template.Annotations[brokerAnnotation] == member {
		return nil
	}
	patch, err := json.Marshal(map[string]any{"spec": map[string]any{"template": map[string]any{
		"metadata": map[string]any{"annotations": map[string]string{brokerAnnotation: member}},
	}}})
	if err != nil {
		return err
	}
	if err := c.deps.Client.Patch(ctx, d, client.RawPatch(types.MergePatchType, patch), client.FieldOwner(kube.ManagerFieldManager)); err != nil {
		return fmt.Errorf("restart the topology operator: %w", err)
	}
	c.deps.Log.Info("topology operator restarted for the new broker")
	return nil
}

// queueMembers is a queue as rabbitmqctl list_queues name type members reports it; a classic queue has no members.
type queueMembers struct {
	Name    string          `json:"name"`
	Type    string          `json:"type"`
	Members json.RawMessage `json:"members"`
}

// lacks reports whether q is a quorum queue without the broker member member.
func (q queueMembers) lacks(member string) bool {
	var members []string
	if q.Type != "quorum" || json.Unmarshal(q.Members, &members) != nil {
		return false
	}
	return !slices.Contains(members, member)
}

// GrowQueues adds the broker members that ILM's quorum queues lack to them, once the member on the voting node with
// host name node is ready: a member that replaces a forgotten one joins the broker but none of its queues, and a
// broker growing to three members has queues on the first member only; either would have a replica too few to
// outlive the loss of a node. The node's member first joins the running broker if it runs outside it. Every ready
// member is grown from the node's member; one not ready is left, as are queues that have every member, a broker
// outside the appliance and one of fewer than three members.
func (c *Copies) GrowQueues(ctx context.Context, node string) error {
	grows, err := c.growsQueues(ctx)
	if err != nil || !grows {
		return err
	}
	names, err := c.kubeNames(ctx, node)
	if err != nil {
		return err
	}
	pods, runner, peer, err := c.awaitMembers(ctx, names)
	if err != nil {
		return err
	}
	if err := c.joinBroker(ctx, runner, peer); err != nil {
		return err
	}
	queues, err := c.queues(ctx, runner)
	if err != nil {
		return err
	}
	return c.growOnto(ctx, node, runner, pods, queues)
}

// growsQueues reports whether the appliance runs a broker of at least three members, whose queues are grown.
func (c *Copies) growsQueues(ctx context.Context) (bool, error) {
	use, err := c.managed(ctx)
	if err != nil || !use.messaging {
		return false, err
	}
	count, found, err := c.brokerMembers(ctx)
	if err != nil || !found {
		return false, err
	}
	return count >= votingNodes, nil
}

// awaitMembers waits until a broker member on the Kubernetes node named one of names runs in the broker or alone and
// another is ready, and returns the broker's pods by name with the pods of those two members. The member on the node
// need not be ready: one that formed a broker of its own never passes its startup probe, which waits for the broker's
// full size.
func (c *Copies) awaitMembers(ctx context.Context, names []string) (pods []corev1.Pod, runner, peer string, err error) {
	err = c.wait(ctx, "the broker member on the node to run and another to be ready", func(ctx context.Context) string {
		all, _, err := c.platformData(ctx)
		if err != nil {
			return err.Error()
		}
		pods = slices.DeleteFunc(all, func(p corev1.Pod) bool { return !isBrokerPod(&p) || p.DeletionTimestamp != nil })
		slices.SortFunc(pods, func(a, b corev1.Pod) int { return strings.Compare(a.Name, b.Name) })
		runner, peer = runningMembers(pods, names)
		switch {
		case runner == "":
			return "no broker member runs on the node"
		case peer == "":
			return "no other broker member is ready"
		}
		return c.memberRuns(ctx, runner, peer)
	})
	return pods, runner, peer, err
}

// memberRuns returns why the broker member in the pod runner is not yet known to run: empty once the member in the
// pod peer lists it running, or it runs alone, outside the broker. A member that answers while its broker still boots
// is neither, nor is one whose app a join cut off by the end of a leadership left stopped: its app is started, which
// does nothing to one that boots or runs.
func (c *Copies) memberRuns(ctx context.Context, runner, peer string) string {
	member := brokerNode(runner)
	own, err := c.clusterStatus(ctx, runner)
	switch {
	case err != nil:
		return "the broker member on the node does not answer: " + err.Error()
	case len(own.Running) == 1 && own.Running[0] == member:
		return ""
	}
	status, err := c.clusterStatus(ctx, peer)
	switch {
	case err != nil:
		return "the ready broker member does not answer: " + err.Error()
	case slices.Contains(status.Running, member):
		return ""
	}
	if !slices.Contains(own.Running, member) {
		if _, err := c.brokerCtl(ctx, runner, "start_app"); err != nil {
			c.deps.Log.Debug("could not start the broker member's app", "member", member, "error", err)
		}
	}
	return "broker member " + member + " neither runs alone nor does " + brokerNode(peer) + " list it running"
}

// runningMembers returns the first member among pods on the Kubernetes node named one of names whose broker runs, and
// the first other ready member; empty when there is none.
func runningMembers(pods []corev1.Pod, names []string) (runner, peer string) {
	for i := range pods {
		onNode := slices.Contains(names, pods[i].Spec.NodeName)
		switch {
		case runner == "" && onNode && brokerRuns(&pods[i]):
			runner = pods[i].Name
		case peer == "" && !onNode && podReady(&pods[i]):
			peer = pods[i].Name
		}
	}
	return runner, peer
}

// brokerRuns reports whether the broker container of p runs, ready or not.
func brokerRuns(p *corev1.Pod) bool {
	return podReady(p) || slices.ContainsFunc(p.Status.ContainerStatuses, func(s corev1.ContainerStatus) bool {
		return s.Name == brokerContainer && s.State.Running != nil
	})
}

// queues returns the queues the broker member in the pod runner lists, with their members.
func (c *Copies) queues(ctx context.Context, runner string) ([]queueMembers, error) {
	out, err := c.brokerCtl(ctx, runner, "list_queues", "name", "type", "members")
	if err != nil {
		return nil, err
	}
	var queues []queueMembers
	if err := json.Unmarshal(out, &queues); err != nil {
		return nil, fmt.Errorf("read the broker's queues: %w", err)
	}
	return queues, nil
}

// growOnto grows, from the broker member in the pod runner, the quorum queues onto each member among pods that some
// lack, the runner and those ready; another one not ready is left with a log line.
func (c *Copies) growOnto(ctx context.Context, node, runner string, pods []corev1.Pod, queues []queueMembers) error {
	for i := range pods {
		member := brokerNode(pods[i].Name)
		switch {
		case !slices.ContainsFunc(queues, func(q queueMembers) bool { return q.lacks(member) }):
			continue
		case pods[i].Name != runner && !podReady(&pods[i]):
			c.deps.Log.Warn("broker member not ready; ILM's quorum queues are not grown onto it", "member", member)
			continue
		}
		if _, err := c.brokerExec(ctx, runner, "rabbitmq-queues grow", []string{"rabbitmq-queues", "grow", member, "all"}); err != nil {
			return err
		}
		c.deps.Log.Info("quorum queues grown onto the broker member", "member", member, "node", node)
	}
	return nil
}

// joinBroker joins the broker member in the pod runner to the running broker of the member in the pod peer, unless
// the peer lists it running: a member that starts without data as the broker's first forms a broker of its own
// rather than join the others. A peer that still knows the member from before forgets it first. It then waits until
// the peer lists the member running, and fails, naming it, if it does not by the deadline. Only the member outside
// the broker is reset: one that runs with others is not joined to a peer that is outside.
func (c *Copies) joinBroker(ctx context.Context, runner, peer string) error {
	member, peerMember := brokerNode(runner), brokerNode(peer)
	status, err := c.clusterStatus(ctx, peer)
	switch {
	case err != nil:
		return err
	case slices.Contains(status.Running, member):
		return nil
	}
	own, err := c.clusterStatus(ctx, runner)
	switch {
	case err != nil:
		return err
	case len(own.Running) != 1 || own.Running[0] != member:
		return fmt.Errorf("broker member %s is not outside the broker, though %s does not list it running; it is not reset", member, peerMember)
	}
	c.deps.Log.Warn("broker member runs outside the broker; joining it", "member", member, "peer", peerMember)
	if slices.Contains(status.Disk, member) {
		if _, err := c.brokerCtl(ctx, peer, "forget_cluster_node", member); err != nil {
			return fmt.Errorf("forget broker member %s before it joins: %w", member, err)
		}
		c.deps.Log.Info("broker member forgotten", "member", member, "from", peer)
	}
	for _, args := range [][]string{{"stop_app"}, {"reset"}, {"join_cluster", peerMember}, {"start_app"}} {
		if _, err := c.brokerCtl(ctx, runner, args...); err != nil {
			if args[0] != "start_app" {
				// The member serves again on its own, for a later join to find it ready.
				_, _ = c.brokerCtl(context.WithoutCancel(ctx), runner, "start_app")
			}
			return fmt.Errorf("join broker member %s to %s: %w", member, peerMember, err)
		}
	}
	err = c.wait(ctx, "broker member "+member+" to run in the broker", func(ctx context.Context) string {
		status, err := c.clusterStatus(ctx, peer)
		switch {
		case err != nil:
			return err.Error()
		case !slices.Contains(status.Running, member):
			return peer + " does not list it running"
		}
		return ""
	})
	if err != nil {
		return err
	}
	c.deps.Log.Info("broker member joined the broker", "member", member, "peer", peerMember)
	return nil
}
