package manager

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"time"

	configdoc "github.com/siderolabs/talos/pkg/machinery/config/config"
	"github.com/siderolabs/talos/pkg/machinery/config/types/cri"
	"github.com/siderolabs/talos/pkg/machinery/config/types/k8s"
	"github.com/siderolabs/talos/pkg/machinery/config/types/network"
	"github.com/siderolabs/talos/pkg/machinery/config/types/runtime"
	"github.com/siderolabs/talos/pkg/machinery/config/types/security"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/events"
	"k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	"github.com/OmniTrustILM/appliance-ng/api/v1alpha1"
	"github.com/OmniTrustILM/appliance-ng/internal/addons"
	"github.com/OmniTrustILM/appliance-ng/internal/certs"
	"github.com/OmniTrustILM/appliance-ng/internal/hsm"
	"github.com/OmniTrustILM/appliance-ng/internal/kube"
	"github.com/OmniTrustILM/appliance-ng/internal/nodeconfig"
	"github.com/OmniTrustILM/appliance-ng/internal/peer"
	"github.com/OmniTrustILM/appliance-ng/internal/platform"
	"github.com/OmniTrustILM/appliance-ng/internal/talos"
)

// RebootBootIDAnnotation on the Appliance holds the boot IDs, separated by commas, of the nodes that run a change
// which takes effect only after a reboot. A node's reboot is pending until it runs another boot.
const RebootBootIDAnnotation = "appliance.otilm.com/reboot-pending-boot-id"

// Reasons and messages of the NodeConfigured condition. The messages are fixed texts; the error itself goes to the
// manager's log only.
const (
	reasonApplied        = "Applied"
	reasonInvalid        = "Invalid"
	reasonWaitingForNode = "WaitingForNode"
	reasonNodeNotInSpec  = "NodeNotInSpec"

	messageNodeApplied           = "the node runs the configured settings"
	messageNodeFailed            = "applying the node settings failed, retrying; the manager log has the details"
	messageNodeInvalid           = "the node settings do not fit the node; the manager log has the details"
	messageNodeNotInSpec         = "the node has no entry among the cluster nodes, so its node settings are not applied"
	messageWaitingForNode        = "waiting for the Kubernetes node"
	messageWaitingForTalosAccess = "waiting for access to the Talos API"
)

// nodeMessages are the messages of the reasons of the NodeConfigured condition.
var nodeMessages = map[string]string{
	reasonApplied:               messageNodeApplied,
	reasonFailed:                messageNodeFailed,
	reasonInvalid:               messageNodeInvalid,
	reasonNodeNotInSpec:         messageNodeNotInSpec,
	reasonWaitingForNode:        messageWaitingForNode,
	reasonWaitingForTalosAccess: messageWaitingForTalosAccess,
}

// TagLabelPrefix starts the label that marks a Kubernetes node with one of its tags.
const TagLabelPrefix = v1alpha1.TagLabelPrefix

// nodeTimeout bounds the reads and changes of one node, so that a node that is down does not hold up the others.
const nodeTimeout = time.Minute

// nodeRetry is how soon a node that could not be configured is tried again.
const nodeRetry = 30 * time.Second

// NodeReconciler keeps the node settings of the running machine configuration of every node in line with the
// Appliance: the host name and the gateway of the node's entry among the cluster nodes, the name and time servers,
// the proxy, the trusted CA certificates, the registry credentials, once zot is ready the registry mirrors that send
// every pull to zot first, and the node-loss detection timings. It also keeps the tag labels of each node in line
// with its tags.
// It replaces only the documents whose content changed and marks a reboot as required when the proxy environment or
// the trusted CA certificates changed in a way the node's services need, which takes effect only after a reboot. The
// timings restart a voting node's controller manager, one voting node at a time. Putting back a document changed on a
// node past the manager is recorded as an Event on the Appliance.
type NodeReconciler struct {
	Client   client.Client
	Recorder events.EventRecorder
	// Talos returns the Talos API of the manager's own node, or ErrNoTalosAccess while there is none yet; the status
	// shows the versions it reports.
	Talos func(context.Context) (talos.Node, error)
	// Nodes returns the Talos API of every node, or ErrNoTalosAccess while there is none yet; each node's settings
	// are applied through its own node of it.
	Nodes func(context.Context) (talos.Cluster, error)
	// Cluster and Steps tell whether the registry step of the add-ons passed; Upstreams are the registries the nodes
	// pull through zot once it did.
	Cluster   kube.Cluster
	Steps     []kube.Step
	Upstreams []string
	// Pods reads the platform and HSM connector pods, which the cache does not hold, to move those a tag placed.
	Pods client.Reader

	// applied holds, by Kubernetes node name, the canonical encoding of each document by ID as last applied to that
	// node or found in line there; a node has none before the first such pass of this process.
	mu      sync.Mutex
	applied map[string]map[string][]byte
}

// SetupWithManager watches the Appliance's spec, the Secrets of the system namespace, which hold the trusted CA
// certificates and the registry credentials, and the nodes' boot IDs and addresses.
func (r *NodeReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		Named("node").
		For(&v1alpha1.Appliance{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Watches(&corev1.Secret{}, handler.EnqueueRequestsFromMapFunc(applianceRequest), builder.WithPredicates(inSystemNamespace)).
		Watches(&corev1.Node{}, handler.EnqueueRequestsFromMapFunc(applianceRequest), builder.WithPredicates(nodeChanged{})).
		Complete(r)
}

// nodeChanged lets through the node updates that change what the reconciler reads of a node.
type nodeChanged struct{ predicate.Funcs }

func (nodeChanged) Update(e event.UpdateEvent) bool {
	before, ok1 := e.ObjectOld.(*corev1.Node)
	after, ok2 := e.ObjectNew.(*corev1.Node)
	return !ok1 || !ok2 || before.Status.NodeInfo.BootID != after.Status.NodeInfo.BootID ||
		!equality.Semantic.DeepEqual(before.Status.Addresses, after.Status.Addresses)
}

// Reconcile applies the node settings that differ from the running ones on every node and records the outcome in
// the status.
func (r *NodeReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	a := &v1alpha1.Appliance{}
	if err := r.Client.Get(ctx, req.NamespacedName, a); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	own, err := kube.OwnNode(ctx, r.Client)
	if err != nil {
		return ctrl.Result{}, err
	}
	if own == nil {
		return ctrl.Result{RequeueAfter: talosAccessRequeue},
			r.writeStatus(ctx, a, reasonWaitingForNode, nodeObservation{}, nil)
	}
	nodes := &corev1.NodeList{}
	if err := r.Client.List(ctx, nodes); err != nil {
		return ctrl.Result{}, fmt.Errorf("list the nodes: %w", err)
	}
	if err := r.clearReboot(ctx, a, nodes.Items); err != nil {
		return ctrl.Result{}, err
	}
	ownEntry := peer.NodeEntry(a, own)
	observed := nodeObservation{address: nodeIP(ownEntry, own)}
	observed.talos, observed.kubernetes = talosVersions(ctx, r.Talos)
	labelsErr := r.setTagLabels(ctx, a, nodes.Items)
	o := r.configureNodes(ctx, a, nodes.Items)
	if ownEntry == nil && o.reason == reasonApplied {
		// Nothing changes until the Appliance does, which the watch reports.
		log.FromContext(ctx).Info("the node has no entry among the cluster nodes; its node settings are not applied", "node", own.Name)
		o.reason = reasonNodeNotInSpec
	}
	if err := r.writeStatus(ctx, a, o.reason, observed, o.pending); err != nil {
		return ctrl.Result{}, err
	}
	switch err := errors.Join(o.err, labelsErr); {
	case err != nil:
		return ctrl.Result{}, err
	case o.nodeErr != nil:
		// A node that failed is tried again after a fixed delay, as one back from a partition reports no change; the
		// others are already in line.
		log.FromContext(ctx).Info("a node could not be configured; it is tried again", "after", nodeRetry, "error", o.nodeErr)
		return ctrl.Result{RequeueAfter: nodeRetry}, nil
	case o.reason == reasonWaitingForTalosAccess:
		return ctrl.Result{RequeueAfter: talosAccessRequeue}, nil
	case o.waitingForZot:
		// zot's DaemonSet is not watched, so the mirrors would otherwise wait for the periodic pass.
		return ctrl.Result{RequeueAfter: registryRequeue}, nil
	}
	// The periodic pass puts back a node setting changed past the manager.
	return ctrl.Result{RequeueAfter: resync}, nil
}

// nodesOutcome is the outcome of a pass over the nodes.
type nodesOutcome struct {
	// reason is the reason of the NodeConfigured condition: the worst of the nodes.
	reason        string
	waitingForZot bool
	// pending tells by host name whether each node with a Kubernetes node does not run its settings.
	pending map[string]bool
	// err is a failure of the whole pass, nodeErr the failures of single nodes.
	err, nodeErr error
}

// add records the outcome of the node with the host name host.
func (o *nodesOutcome) add(host, reason string, waitingForZot bool, err error) {
	o.pending[host] = reason != reasonApplied
	o.waitingForZot = o.waitingForZot || waitingForZot
	o.nodeErr = errors.Join(o.nodeErr, err)
	if reason == reasonFailed || (reason == reasonInvalid && o.reason == reasonApplied) {
		o.reason = reason
	}
}

// clusterInputs is what the settings of every node are rendered from besides the Appliance, and the control planes of
// the voting nodes, whose controller manager a change of its timings restarts.
type clusterInputs struct {
	secrets nodeconfig.Secrets
	// voting are the addresses of the voting nodes, whose zot a worker pulls through.
	voting        []netip.Addr
	controlPlanes controlPlanes
}

// configureNodes applies the settings of a to the node of each entry of its cluster nodes that has a Kubernetes node
// among nodes; an entry without one joins later. A node that cannot be configured is pending and tried again on the
// next pass, while the others are configured all the same.
func (r *NodeReconciler) configureNodes(ctx context.Context, a *v1alpha1.Appliance, nodes []corev1.Node) nodesOutcome {
	logger := log.FromContext(ctx)
	cluster, err := r.Nodes(ctx)
	if err != nil {
		logger.Info("waiting for access to the Talos API", "error", err)
		return nodesOutcome{reason: reasonWaitingForTalosAccess}
	}
	in, err := r.clusterInputs(ctx, a)
	if err != nil {
		return nodesOutcome{reason: reasonFailed, err: err}
	}
	in.controlPlanes = controlPlanes{pods: r.Pods, cluster: cluster}
	for _, entry := range a.Spec.Cluster.Nodes {
		if kn := peer.KubeNode(nodes, entry); kn != nil && entry.Voting() {
			in.controlPlanes.nodes = append(in.controlPlanes.nodes, controlPlane{host: entry.HostName, node: kn.Name})
		}
	}
	o := nodesOutcome{reason: reasonApplied, pending: map[string]bool{}}
	for i := range a.Spec.Cluster.Nodes {
		entry := &a.Spec.Cluster.Nodes[i]
		kn := peer.KubeNode(nodes, *entry)
		if kn == nil {
			continue
		}
		reason, waitingForZot, err := r.configure(ctx, a, cluster.Node(kn.Name), kn, entry, in)
		o.add(entry.HostName, reason, waitingForZot, err)
	}
	return o
}

// clusterInputs reads what the settings of every node are rendered from besides the Appliance a.
func (r *NodeReconciler) clusterInputs(ctx context.Context, a *v1alpha1.Appliance) (clusterInputs, error) {
	logger := log.FromContext(ctx)
	secrets, err := NodeSecrets(ctx, r.Client, a)
	if err != nil {
		// A Secret written a moment ago may not be in the cache yet; the error names Secrets and keys, never values.
		logger.Error(err, "could not read the trusted certificates or the registry credentials")
		return clusterInputs{}, err
	}
	voters, err := peer.VotingNodes(ctx, r.Client, a)
	if err != nil {
		logger.Error(err, "could not read the voting nodes")
		return clusterInputs{}, err
	}
	in := clusterInputs{secrets: secrets}
	for _, v := range voters {
		in.voting = append(in.voting, v.Address)
	}
	return in, nil
}

// configure brings tn, the node of entry with the Kubernetes node kn, in line with the Appliance: it replaces the
// documents of its running machine configuration that differ, forwards its service logs to the log collector while
// logs are shipped and sets the node-loss detection timings it lacks. It returns the reason of the NodeConfigured
// condition for the node and whether its mirrors wait for zot.
func (r *NodeReconciler) configure(ctx context.Context, a *v1alpha1.Appliance, tn talos.Node, kn *corev1.Node, entry *v1alpha1.ClusterNode, in clusterInputs) (string, bool, error) {
	ctx, cancel := context.WithTimeout(ctx, nodeTimeout)
	defer cancel()
	logger := log.FromContext(ctx).WithValues("node", kn.Name)
	ctx = log.IntoContext(ctx, logger)
	all, err := tn.Documents(ctx, slices.Concat(nodeconfig.Kinds, nodeconfig.NodeDetectionKinds, nodeconfig.LogForwardingKinds)...)
	if err != nil {
		logger.Error(err, "could not read the running node settings")
		return reasonFailed, false, err
	}
	running := slices.DeleteFunc(slices.Clone(all), func(d configdoc.Document) bool {
		return !slices.Contains(nodeconfig.Kinds, d.Kind())
	})
	voting := entry.Voting()
	zot, err := r.registry(ctx, running)
	if err != nil {
		logger.Error(err, "could not tell whether zot is ready")
		return reasonFailed, false, err
	}
	if zot != nil && !voting {
		if len(in.voting) == 0 {
			// The node's own loopback has no zot: a worker pulls through the voting nodes only.
			err := errors.New("no voting node address is known for the registry mirrors")
			logger.Error(err, "the worker's mirrors wait for a voting node")
			return reasonFailed, false, err
		}
		zot.Voting = in.voting
	}
	waiting := zot == nil && slices.ContainsFunc(r.Steps, isRegistryStep)
	rendered, err := nodeconfig.Render(a, nodeconfig.Node{Entry: entry, IP: nodeIP(entry, kn), Link: nodeconfig.StaticLink(running), Registry: zot, Voting: in.voting}, in.secrets)
	if err != nil {
		// Nothing changes until the Appliance does, which the watch reports.
		logger.Error(err, "the node settings do not fit the node")
		return reasonInvalid, false, nil
	}
	if err := r.replace(ctx, a, tn, kn, running, rendered); err != nil {
		return reasonFailed, false, err
	}
	if err := setLogForwarding(ctx, tn, all, a.Spec.ShipsLogs()); err != nil {
		return reasonFailed, false, err
	}
	if err := setNodeDetection(ctx, tn, kn.Name, all, voting, in.controlPlanes); err != nil {
		return reasonFailed, false, err
	}
	return reasonApplied, waiting, nil
}

// replace puts the rendered documents in place of the running documents of tn, the node with the Kubernetes node kn,
// that differ, and drops the running ones the rendering has no counterpart for. A change that takes effect only
// after a reboot is recorded first; putting back a change made past the manager is reported.
func (r *NodeReconciler) replace(ctx context.Context, a *v1alpha1.Appliance, tn talos.Node, kn *corev1.Node, running, rendered []configdoc.Document) error {
	logger := log.FromContext(ctx)
	replace, remove, err := changes(running, rendered)
	if err != nil {
		logger.Error(err, "could not compare the node settings")
		return err
	}
	if len(replace) == 0 && len(remove) == 0 {
		r.remember(kn.Name, rendered)
		return nil
	}
	drifted := r.drifted(kn.Name, running, replace, remove)
	reboot := needsReboot(running, replace, remove)
	if reboot {
		// Recorded before the change, so that a crash after it still leaves the reboot required.
		if err := r.recordReboot(ctx, a, kn.Status.NodeInfo.BootID); err != nil {
			return err
		}
	}
	if err := tn.ReplaceDocuments(ctx, replace, remove); err != nil {
		logger.Error(err, "could not apply the node settings")
		return err
	}
	logger.Info("node settings applied", "documents", documentIDs(replace), "removed", remove, "rebootRequired", reboot)
	r.remember(kn.Name, rendered)
	r.reportDrift(ctx, a, kn.Name, drifted)
	return nil
}

// setLogForwarding makes tn, whose running documents are running, forward its service logs to the log collector on
// the node itself with forward, and stop forwarding them without. Nothing is applied when it already does so; the
// change needs no reboot.
func setLogForwarding(ctx context.Context, tn talos.Node, running []configdoc.Document, forward bool) error {
	patch := nodeconfig.LogForwardingPatch(running, forward)
	if patch == nil {
		return nil
	}
	if err := tn.PatchConfig(ctx, patch); err != nil {
		log.FromContext(ctx).Error(err, "could not change the forwarding of the node's service logs", "forward", forward)
		return err
	}
	log.FromContext(ctx).Info("forwarding of the node's service logs changed", "forward", forward)
	return nil
}

// setNodeDetection patches the node-loss detection timings into the documents of running, those of tn, the node with
// the Kubernetes node node, that lack them; on a worker only the kubelet's, as only a voting node runs the controller
// manager. A patch that restarts the controller manager waits for planes, so that one voting node restarts at a time.
func setNodeDetection(ctx context.Context, tn talos.Node, node string, running []configdoc.Document, voting bool, planes controlPlanes) error {
	patch := nodeconfig.NodeDetectionPatch(running, voting)
	if patch == nil {
		return nil
	}
	apply := func() error {
		if err := tn.PatchConfig(ctx, patch); err != nil {
			log.FromContext(ctx).Error(err, "could not set the node-loss detection timings")
			return err
		}
		log.FromContext(ctx).Info("node-loss detection timings set")
		return nil
	}
	managers := slices.DeleteFunc(slices.Clone(running), func(d configdoc.Document) bool { return d.Kind() != k8s.KubeControllerManagerConfig })
	if voting && nodeconfig.NodeDetectionPatch(managers, true) != nil {
		return planes.restart(ctx, node, apply)
	}
	return apply()
}

// setTagLabels keeps the tag labels of each Kubernetes node among nodes in line with the tags of its entry of a's
// cluster nodes, none for a node without an entry, then moves the pods a tag placed off the nodes that lost the tag.
// Labels without TagLabelPrefix are never touched.
func (r *NodeReconciler) setTagLabels(ctx context.Context, a *v1alpha1.Appliance, nodes []corev1.Node) error {
	var errs []error
	for i := range nodes {
		var tags []string
		if entry := peer.NodeEntry(a, &nodes[i]); entry != nil {
			tags = entry.Tags
		}
		errs = append(errs, r.setNodeTags(ctx, &nodes[i], tags))
	}
	if err := errors.Join(errs...); err != nil {
		return err
	}
	return r.evictMisplaced(ctx, nodes)
}

// evictMisplaced evicts the platform and HSM connector pods that run on a node among nodes without a tag label their
// node selector asks for, so that their Deployment starts them again on a node with the tag.
func (r *NodeReconciler) evictMisplaced(ctx context.Context, nodes []corev1.Node) error {
	pods := &corev1.PodList{}
	for _, namespace := range []string{platform.Namespace, hsm.Namespace} {
		list := &corev1.PodList{}
		if err := r.Pods.List(ctx, list, client.InNamespace(namespace)); err != nil {
			return fmt.Errorf("list the pods of %s: %w", namespace, err)
		}
		pods.Items = append(pods.Items, list.Items...)
	}
	var errs []error
	for i := range pods.Items {
		p := &pods.Items[i]
		if p.DeletionTimestamp != nil || !misplaced(p, nodes) {
			continue
		}
		eviction := &policyv1.Eviction{ObjectMeta: metav1.ObjectMeta{Namespace: p.Namespace, Name: p.Name}}
		if err := r.Client.SubResource("eviction").Create(ctx, p, eviction); client.IgnoreNotFound(err) != nil {
			errs = append(errs, fmt.Errorf("evict pod %s from node %s, which lost its tag: %w", p.Name, p.Spec.NodeName, err))
			continue
		}
		log.FromContext(ctx).Info("pod evicted from a node that lost its tag", "pod", p.Name, "node", p.Spec.NodeName)
	}
	return errors.Join(errs...)
}

// misplaced reports whether p runs on a node among nodes that lacks a tag label p's node selector asks for.
func misplaced(p *corev1.Pod, nodes []corev1.Node) bool {
	i := slices.IndexFunc(nodes, func(n corev1.Node) bool { return n.Name == p.Spec.NodeName })
	if i < 0 {
		return false
	}
	for key, value := range p.Spec.NodeSelector {
		if strings.HasPrefix(key, TagLabelPrefix) && nodes[i].Labels[key] != value {
			return true
		}
	}
	return false
}

// setNodeTags sets the label of each of tags on kn and removes the tag labels of the tags it lacks.
func (r *NodeReconciler) setNodeTags(ctx context.Context, kn *corev1.Node, tags []string) error {
	before := kn.DeepCopy()
	for label := range kn.Labels {
		if strings.HasPrefix(label, TagLabelPrefix) && !slices.Contains(tags, strings.TrimPrefix(label, TagLabelPrefix)) {
			delete(kn.Labels, label)
		}
	}
	for _, tag := range tags {
		if kn.Labels == nil {
			kn.Labels = map[string]string{}
		}
		kn.Labels[TagLabelPrefix+tag] = "true"
	}
	if equality.Semantic.DeepEqual(before.Labels, kn.Labels) {
		return nil
	}
	if err := r.Client.Patch(ctx, kn, client.MergeFrom(before), client.FieldOwner(fieldManager)); err != nil {
		return fmt.Errorf("label node %s with its tags: %w", kn.Name, err)
	}
	log.FromContext(ctx).Info("node tag labels set", "node", kn.Name, "tags", tags)
	return nil
}

// ClusterAccess returns access to the Talos API of every node through the node access returns, which must be a node
// connected with talos.DialAPI, not a fenced one; resolve gives the address of a node by its name.
func ClusterAccess(access func(context.Context) (talos.Node, error), resolve talos.Resolver) func(context.Context) (talos.Cluster, error) {
	return func(ctx context.Context) (talos.Cluster, error) {
		local, err := access(ctx)
		if err != nil {
			return nil, err
		}
		return talos.NewCluster(local, resolve)
	}
}

// reportDrift records an Event on a naming node and the kinds of its documents put back after a change past the
// manager; the Event carries no document content.
func (r *NodeReconciler) reportDrift(ctx context.Context, a *v1alpha1.Appliance, node string, kinds []string) {
	if len(kinds) == 0 {
		return
	}
	log.FromContext(ctx).Info("corrected drift", "kinds", kinds)
	r.Recorder.Eventf(a, nil, corev1.EventTypeNormal, "DriftCorrected", "Apply", "restored the %s of node %s", strings.Join(kinds, ", "), node)
}

// remember records the canonical encodings of docs, the documents node runs now. A document that cannot be encoded
// was compared before, so it cannot occur here; it is left out.
func (r *NodeReconciler) remember(node string, docs []configdoc.Document) {
	applied := make(map[string][]byte, len(docs))
	for _, doc := range docs {
		if encoded, err := talos.EncodeDocument(doc); err == nil {
			applied[talos.DocumentID(doc)] = encoded
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.applied == nil {
		r.applied = map[string]map[string][]byte{}
	}
	r.applied[node] = applied
}

// drifted returns the sorted kinds of the documents to replace or remove whose running form differs from the one
// last applied to node: changed, added or removed on the node past the manager. It is empty before anything was
// applied to node.
func (r *NodeReconciler) drifted(node string, running, replace []configdoc.Document, remove []string) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	last, ok := r.applied[node]
	if !ok {
		return nil
	}
	current := map[string][]byte{}
	for _, doc := range running {
		if encoded, err := talos.EncodeDocument(doc); err == nil {
			current[talos.DocumentID(doc)] = encoded
		}
	}
	var kinds []string
	for _, id := range append(documentIDs(replace), remove...) {
		was, applied := last[id]
		now, runs := current[id]
		if applied != runs || !bytes.Equal(was, now) {
			kind, _, _ := strings.Cut(id, "/")
			kinds = append(kinds, kind)
		}
	}
	slices.Sort(kinds)
	return slices.Compact(kinds)
}

// registryStep is the add-on step that runs zot.
const registryStep = "registry"

// registryRequeue is how soon the node settings are looked at again while the mirrors wait for zot.
const registryRequeue = 30 * time.Second

func isRegistryStep(s kube.Step) bool { return s.Name == registryStep }

// registry returns zot for the node's documents once the registry step passed and the built-in CA that zot's
// certificate is issued by is known, and nil before. A node that runs the mirrors keeps them while zot restarts,
// with the CA they trust when the built-in one cannot be read.
func (r *NodeReconciler) registry(ctx context.Context, running []configdoc.Document) (*nodeconfig.Registry, error) {
	runningCA, runs := mirrorCA(running)
	if !runs {
		if ready, err := r.zotReady(ctx); err != nil || !ready {
			return nil, err
		}
	}
	ca, err := certs.RootCA(ctx, r.Client)
	switch {
	case errors.Is(err, certs.ErrNotIssued) && runs:
		ca = runningCA
	case errors.Is(err, certs.ErrNotIssued):
		return nil, nil
	case err != nil:
		return nil, err
	}
	return &nodeconfig.Registry{CA: ca, Upstreams: r.Upstreams}, nil
}

// zotReady reports whether the waits of the registry step pass; without that step zot is never ready.
func (r *NodeReconciler) zotReady(ctx context.Context) (bool, error) {
	i := slices.IndexFunc(r.Steps, isRegistryStep)
	if i < 0 {
		return false, nil
	}
	progress, err := addons.Check(ctx, r.Cluster, r.Steps[i:i+1])
	return progress.Done, err
}

// mirrorCA returns the CA of zot's TLS document among running, and whether the node runs it. The node settings hold
// a TLS document for zot only, its own on a voting node and each voting node's on a worker.
func mirrorCA(running []configdoc.Document) ([]byte, bool) {
	for _, doc := range running {
		if tls, ok := doc.(*cri.RegistryTLSConfigV1Alpha1); ok {
			return []byte(tls.TLSCA), true
		}
	}
	return nil, false
}

// nodeIP returns the static address of entry, the node's entry of the Appliance's cluster nodes, or with DHCP or
// without an entry the node's internal address, or "" when neither is known.
func nodeIP(entry *v1alpha1.ClusterNode, node *corev1.Node) string {
	if entry != nil {
		if addr, ok := certs.ParseAddress(entry.Address); ok {
			return addr.String()
		}
	}
	if addr, ok := certs.InternalAddress(node); ok {
		return addr.String()
	}
	return ""
}

// changes returns the rendered documents whose canonical encoding differs from the running document with their ID,
// and the IDs of the running documents the rendering has no counterpart for, sorted. Links other than the static
// one are not the appliance's, so they are never removed.
func changes(running, rendered []configdoc.Document) ([]configdoc.Document, []string, error) {
	current := map[string][]byte{}
	for _, doc := range running {
		encoded, err := talos.EncodeDocument(doc)
		if err != nil {
			return nil, nil, err
		}
		current[talos.DocumentID(doc)] = encoded
	}
	var replace []configdoc.Document
	for _, doc := range rendered {
		id := talos.DocumentID(doc)
		encoded, err := talos.EncodeDocument(doc)
		if err != nil {
			return nil, nil, err
		}
		if prev, ok := current[id]; !ok || !bytes.Equal(prev, encoded) {
			replace = append(replace, doc)
		}
		delete(current, id)
	}
	var remove []string
	for id := range current {
		if !strings.HasPrefix(id, network.LinkKind+"/") {
			remove = append(remove, id)
		}
	}
	slices.Sort(remove)
	return replace, remove, nil
}

// rebootKinds are the kinds of the documents whose change takes effect only after a reboot: Talos passes the proxy
// environment to its services when they start, and containerd, which Talos restarts only when its own
// configuration changes, reads the trusted CA certificates once when it starts.
var rebootKinds = []string{runtime.EnvironmentConfigKind, security.TrustedRootsConfig}

// needsReboot reports whether the change of running touches a document of the rebootKinds in a way the node's services
// need.
func needsReboot(running, replace []configdoc.Document, remove []string) bool {
	return slices.ContainsFunc(remove, func(id string) bool {
		kind, _, _ := strings.Cut(id, "/")
		return slices.Contains(rebootKinds, kind)
	}) || slices.ContainsFunc(replace, func(d configdoc.Document) bool {
		if now, ok := d.(*runtime.EnvironmentV1Alpha1); ok {
			return environmentNeedsReboot(runningEnvironment(running), now)
		}
		return slices.Contains(rebootKinds, d.Kind())
	})
}

// runningEnvironment returns the environment document among running, nil without one.
func runningEnvironment(running []configdoc.Document) *runtime.EnvironmentV1Alpha1 {
	for _, doc := range running {
		if env, ok := doc.(*runtime.EnvironmentV1Alpha1); ok {
			return env
		}
	}
	return nil
}

// noProxyVar is the environment variable of the addresses and names the node's services reach past the proxy.
const noProxyVar = "NO_PROXY"

// environmentNeedsReboot reports whether the node must reboot for its services to get the new environment, as they
// keep the one they started with.
// They do not when now only drops addresses from NO_PROXY or reorders it, as when a voting node leaves: the services
// then reach an address no longer listed past the proxy, which is harmless, until the node reboots anyway. A dropped
// name or network, which only the administrator lists, takes a reboot.
func environmentNeedsReboot(was, now *runtime.EnvironmentV1Alpha1) bool {
	if was == nil {
		return true
	}
	wasVars, nowVars := maps.Clone(was.EnvironmentVariables), maps.Clone(now.EnvironmentVariables)
	delete(wasVars, noProxyVar)
	delete(nowVars, noProxyVar)
	if !maps.Equal(wasVars, nowVars) {
		return true
	}
	before, after := strings.Split(was.EnvironmentVariables[noProxyVar], ","), strings.Split(now.EnvironmentVariables[noProxyVar], ",")
	return slices.ContainsFunc(after, func(e string) bool {
		return e != "" && !slices.Contains(before, e)
	}) || slices.ContainsFunc(before, func(e string) bool {
		_, err := netip.ParseAddr(e)
		return e != "" && err != nil && !slices.Contains(after, e)
	})
}

func documentIDs(docs []configdoc.Document) []string {
	ids := make([]string, len(docs))
	for i, doc := range docs {
		ids[i] = talos.DocumentID(doc)
	}
	return ids
}

// rebootBootIDs returns the boot IDs RebootBootIDAnnotation on a holds, sorted.
func rebootBootIDs(a *v1alpha1.Appliance) []string {
	if a.Annotations[RebootBootIDAnnotation] == "" {
		return nil
	}
	return strings.Split(a.Annotations[RebootBootIDAnnotation], ",")
}

// setRebootBootIDs records ids in RebootBootIDAnnotation on a, or removes it when ids is empty.
func (r *NodeReconciler) setRebootBootIDs(ctx context.Context, a *v1alpha1.Appliance, ids []string) error {
	slices.Sort(ids)
	return r.patchAnnotation(ctx, a, func(annotations map[string]string) {
		if len(ids) == 0 {
			delete(annotations, RebootBootIDAnnotation)
		} else {
			annotations[RebootBootIDAnnotation] = strings.Join(ids, ",")
		}
	})
}

// recordReboot records that a node must reboot to leave the boot bootID. A node that reports no boot ID yet is not
// recorded, as no boot of it could ever clear the record.
func (r *NodeReconciler) recordReboot(ctx context.Context, a *v1alpha1.Appliance, bootID string) error {
	ids := rebootBootIDs(a)
	if bootID == "" || slices.Contains(ids, bootID) {
		return nil
	}
	return r.setRebootBootIDs(ctx, a, append(ids, bootID))
}

// clearReboot forgets the required reboot of each node that runs another boot than the one it was recorded for: a
// recorded boot ID that none of nodes runs any more.
func (r *NodeReconciler) clearReboot(ctx context.Context, a *v1alpha1.Appliance, nodes []corev1.Node) error {
	ids := rebootBootIDs(a)
	pending := slices.DeleteFunc(slices.Clone(ids), func(id string) bool {
		return !slices.ContainsFunc(nodes, func(n corev1.Node) bool { return n.Status.NodeInfo.BootID == id })
	})
	if len(pending) == len(ids) {
		return nil
	}
	if err := r.setRebootBootIDs(ctx, a, pending); err != nil {
		return err
	}
	log.FromContext(ctx).Info("a node rebooted, its reboot is not required any more", "rebootRequired", len(pending) > 0)
	return nil
}

// patchAnnotation edits the annotations of a with a merge patch, which touches no other field.
func (r *NodeReconciler) patchAnnotation(ctx context.Context, a *v1alpha1.Appliance, edit func(map[string]string)) error {
	before := a.DeepCopy()
	if a.Annotations == nil {
		a.Annotations = map[string]string{}
	}
	edit(a.Annotations)
	if err := r.Client.Patch(ctx, a, client.MergeFrom(before), client.FieldOwner(fieldManager)); err != nil {
		return fmt.Errorf("annotate the Appliance: %w", err)
	}
	return nil
}

// writeStatus sets the NodeConfigured condition for the generation of a, whether a reboot is required, the versions
// and address the manager's node reports and, by host name, whether each node's settings are pending. Only these
// fields are written, on the latest Appliance, as the Appliance reconciler and the copies write its status too.
func (r *NodeReconciler) writeStatus(ctx context.Context, a *v1alpha1.Appliance, reason string, observed nodeObservation, pending map[string]bool) error {
	status := metav1.ConditionFalse
	if reason == reasonApplied {
		status = metav1.ConditionTrue
	}
	_, rebootRequired := a.Annotations[RebootBootIDAnnotation]
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		current := &v1alpha1.Appliance{}
		if err := r.Client.Get(ctx, client.ObjectKeyFromObject(a), current); err != nil {
			return fmt.Errorf("read the Appliance: %w", err)
		}
		before := current.Status.DeepCopy()
		meta.SetStatusCondition(&current.Status.Conditions, metav1.Condition{
			Type: v1alpha1.ConditionNodeConfigured, Status: status, Reason: reason, Message: nodeMessages[reason], ObservedGeneration: a.Generation,
		})
		current.Status.RebootRequired = rebootRequired
		observed.apply(&current.Status)
		setConfigPending(&current.Status, pending)
		if equality.Semantic.DeepEqual(before, &current.Status) {
			return nil
		}
		return r.Client.Status().Update(ctx, current, client.FieldOwner(fieldManager))
	})
}
