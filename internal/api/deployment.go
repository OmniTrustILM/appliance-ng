package api

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"time"

	otilm "github.com/OmniTrustILM/operator/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"

	"github.com/OmniTrustILM/appliance-ng/api/v1alpha1"
	"github.com/OmniTrustILM/appliance-ng/internal/auth"
	"github.com/OmniTrustILM/appliance-ng/internal/diagnostics"
	"github.com/OmniTrustILM/appliance-ng/internal/platform"
	"github.com/OmniTrustILM/appliance-ng/internal/support"
)

const (
	deploymentPath = auth.APIBase + "/deployment"
	componentPath  = deploymentPath + "/components/{id}"
	// logReadTimeout bounds the read of a container's log.
	logReadTimeout = 30 * time.Second
)

// errNoSupportKube is a component's details or log asked for while the manager has no view-only identity to read
// them with.
var errNoSupportKube = errors.New("component details are not available")

// workloadResources are the resources of the workloads of the map's nodes.
var workloadResources = map[string]schema.GroupVersionResource{
	diagnostics.ResourceDeployments:  {Group: "apps", Version: "v1", Resource: "deployments"},
	diagnostics.ResourceStatefulSets: {Group: "apps", Version: "v1", Resource: "statefulsets"},
	diagnostics.ResourceDaemonSets:   {Group: "apps", Version: "v1", Resource: "daemonsets"},
	diagnostics.ResourceCNPGClusters: {Group: "postgresql.cnpg.io", Version: "v1", Resource: "clusters"},
}

var (
	connectorResource  = otilm.GroupVersion.WithResource("connectors")
	replicaSetResource = schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "replicasets"}
)

// ilmNotListed is the ILM status of a connector ILM does not list.
const ilmNotListed = "notListed"

var componentNotFound = NotFoundJSONResponse{Code: codeNotFound, Message: "There is no component of that id on the map."}

// GetDeployment returns the map of the platform's components with the state of each.
func (s *Server) GetDeployment(ctx context.Context, _ GetDeploymentRequestObject) (GetDeploymentResponseObject, error) {
	a, g, err := s.deploymentGraph(ctx)
	if err != nil {
		return nil, err
	}
	states, err := diagnostics.States(ctx, s.deps.Reader, a, g, s.cachedProbe(), s.deps.Now())
	if err != nil {
		return nil, err
	}
	out := Deployment{Nodes: make([]DeploymentNode, len(states)), Edges: make([]DeploymentEdge, len(g.Edges))}
	for i, st := range states {
		out.Nodes[i] = deploymentNode(st)
	}
	for i, e := range g.Edges {
		out.Edges[i] = DeploymentEdge{From: e.From, To: e.To}
	}
	return GetDeployment200JSONResponse(out), nil
}

// GetComponent returns the details of a component of the map: the check of an external service, or the steps, pods
// and events of a component that runs in the cluster, and ILM's view of a connector. Free text is scrubbed.
func (s *Server) GetComponent(ctx context.Context, req GetComponentRequestObject) (GetComponentResponseObject, error) {
	recordDetails(ctx, map[string]string{"component": req.Id})
	a, g, err := s.deploymentGraph(ctx)
	if err != nil {
		return nil, err
	}
	node, ok := g.Node(req.Id)
	if !ok {
		return GetComponent404JSONResponse{componentNotFound}, nil
	}
	var probe probeResult
	if node.External {
		// Opening the panel checks the service again; the map then shows that check too.
		if probe, err = s.probe(ctx, node.ID); err != nil {
			return nil, err
		}
	}
	states, err := diagnostics.States(ctx, s.deps.Reader, a, g, s.cachedProbe(), s.deps.Now())
	if err != nil {
		return nil, err
	}
	out := ComponentDetails{
		Node:  deploymentNode(states[slices.IndexFunc(states, func(st diagnostics.State) bool { return st.ID == node.ID })]),
		Steps: []ComponentStep{}, Pods: []ComponentPod{}, Events: []ComponentEvent{},
	}
	if node.External {
		if !probe.time.IsZero() {
			out.Probe = componentProbe(probe)
		}
		return GetComponent200JSONResponse(out), nil
	}
	if err := s.fillDetails(ctx, node, &out); err != nil {
		return nil, err
	}
	return GetComponent200JSONResponse(out), nil
}

// fillDetails reads the pods, events and, for a connector, the Connector resource and ILM's view of node through the
// view-only identity, and fills out with them.
func (s *Server) fillDetails(ctx context.Context, node diagnostics.Node, out *ComponentDetails) error {
	scrubber, kube, err := s.diagnosticsAccess(ctx)
	if err != nil {
		return err
	}
	c, err := readComponent(ctx, kube, node.ID)
	if err != nil {
		return err
	}
	var facts *diagnostics.ConnectorFacts
	if node.Kind == diagnostics.KindConnector {
		conn, err := readConnector(ctx, kube, c.namespace, node.ID)
		if err != nil {
			return err
		}
		if conn != nil {
			c.involved[conn.UID] = true
		}
		out.Ilm, facts = s.componentILM(node.ID, conn, scrubber)
	}
	for _, st := range diagnostics.Steps(c.pods, c.events, facts) {
		out.Steps = append(out.Steps, ComponentStep{Name: ComponentStepName(st.Name), Result: ComponentStepResult(st.Result), Time: st.Time})
	}
	pods, podsTruncated := diagnostics.Pods(c.pods)
	for _, p := range pods {
		out.Pods = append(out.Pods, componentPod(p, scrubber))
	}
	events, eventsTruncated := diagnostics.Events(c.events, c.involved, s.deps.Now(), scrubber)
	for _, e := range events {
		out.Events = append(out.Events, ComponentEvent{Time: e.Time, Type: e.Type, Reason: e.Reason, Message: e.Message, Count: e.Count})
	}
	out.PodsTruncated, out.EventsTruncated = podsTruncated, eventsTruncated
	return nil
}

// GetComponentLog returns the newest lines of the log of a container of one of a component's pods, scrubbed. The pod
// and the container are looked up among the component's own before the log is read.
func (s *Server) GetComponentLog(ctx context.Context, req GetComponentLogRequestObject) (GetComponentLogResponseObject, error) {
	p := req.Params
	lines, previous := diagnostics.DefaultLogLines, p.Previous != nil && *p.Previous
	if p.Lines != nil {
		lines = *p.Lines
	}
	recordDetails(ctx, map[string]string{
		"component": req.Id, "pod": p.Pod, "container": p.Container,
		"previous": strconv.FormatBool(previous), "lines": strconv.Itoa(lines),
	})
	if lines < diagnostics.MinLogLines || lines > diagnostics.MaxLogLines {
		return GetComponentLog400JSONResponse{badRequestField("lines",
			fmt.Sprintf("The lines must be between %d and %d.", diagnostics.MinLogLines, diagnostics.MaxLogLines))}, nil
	}
	_, g, err := s.deploymentGraph(ctx)
	if err != nil {
		return nil, err
	}
	node, ok := g.Node(req.Id)
	if !ok || node.External {
		return GetComponentLog404JSONResponse{componentNotFound}, nil
	}
	scrubber, kube, err := s.diagnosticsAccess(ctx)
	if err != nil {
		return nil, err
	}
	pods, err := componentPods(ctx, kube, node.ID)
	if err != nil {
		return nil, err
	}
	pod := findContainer(pods, p.Pod, p.Container)
	if pod == nil {
		return GetComponentLog404JSONResponse{NotFoundJSONResponse{Code: codeNotFound,
			Message: "The component has no pod and container of those names."}}, nil
	}
	ctx, cancel := context.WithTimeout(ctx, logReadTimeout)
	defer cancel()
	log, err := s.readLog(ctx, kube.Kube, diagnostics.LogRequest{
		Namespace: pod.Namespace, Pod: pod.Name, Container: p.Container, Previous: previous, Lines: lines,
	}, scrubber)
	if apierrors.IsNotFound(err) || apierrors.IsBadRequest(err) {
		// The container has not started yet, or has no previous run.
		return GetComponentLog404JSONResponse{NotFoundJSONResponse{Code: codeNotFound, Message: "The container has no such log."}}, nil
	}
	if err != nil {
		return nil, err
	}
	return GetComponentLog200JSONResponse(ComponentLog{
		Pod: log.Pod, Container: log.Container, Previous: log.Previous, Lines: log.Lines, Truncated: log.Truncated, Since: log.Since,
	}), nil
}

// deploymentGraph reads the Appliance and returns it with the map of the components it installs.
func (s *Server) deploymentGraph(ctx context.Context) (*v1alpha1.Appliance, diagnostics.Graph, error) {
	a, err := s.appliance(ctx)
	if err != nil {
		return nil, diagnostics.Graph{}, err
	}
	return a, diagnostics.Build(a, s.deps.Release), nil
}

// diagnosticsAccess returns the scrubber of the appliance's secrets and the view-only identity that a component's
// details and logs are read with. Without the scrubber nothing is read.
func (s *Server) diagnosticsAccess(ctx context.Context) (*support.Scrubber, support.KubeSource, error) {
	if s.deps.SupportKube == nil || s.deps.Known == nil {
		return nil, support.KubeSource{}, errNoSupportKube
	}
	scrubber, err := diagnostics.NewScrubber(ctx, s.deps.Known)
	if err != nil {
		return nil, support.KubeSource{}, err
	}
	kube, err := s.deps.SupportKube(ctx)
	if err != nil {
		return nil, support.KubeSource{}, err
	}
	return scrubber, kube, nil
}

// deploymentNode is the state of a node of the map as the API answers it.
func deploymentNode(st diagnostics.State) DeploymentNode {
	n := DeploymentNode{
		Id: st.ID, DisplayName: st.DisplayName, Kind: DeploymentNodeKind(st.Kind), State: ComponentState(st.State),
		Problem: optional(st.Problem), BlockedBy: optional(st.BlockedBy), Since: st.Since, External: st.External,
	}
	if st.Group != "" {
		group := DeploymentNodeGroup(st.Group)
		n.Group = &group
	}
	if st.Desired > 0 {
		n.Ready, n.Desired = &st.Ready, &st.Desired
	}
	return n
}

// component is what is read of a component that runs in the cluster: the namespace of its workload, its pods, the
// events of their namespaces and the objects whose events are its own.
type component struct {
	namespace string
	pods      []corev1.Pod
	events    []corev1.Event
	involved  map[types.UID]bool
}

// readComponent reads the pods of the workloads of the node id, the workloads, and the events of their namespaces;
// the pods, their owners, the workloads and the ReplicaSets of a Deployment are the objects whose events belong to it.
func readComponent(ctx context.Context, kube support.KubeSource, id string) (component, error) {
	c := component{involved: map[types.UID]bool{}}
	for _, w := range diagnostics.WorkloadsOf(id) {
		c.namespace = w.Namespace
		pods, err := listPods(ctx, kube, w)
		if err != nil {
			return component{}, err
		}
		for _, p := range pods {
			c.involved[p.UID] = true
			for _, owner := range p.OwnerReferences {
				c.involved[owner.UID] = true
			}
		}
		c.pods = append(c.pods, pods...)
		if err := c.involveWorkload(ctx, kube, w); err != nil {
			return component{}, err
		}
		events, err := kube.Kube.CoreV1().Events(w.Namespace).List(ctx, metav1.ListOptions{})
		if err != nil {
			return component{}, fmt.Errorf("list the events in %s: %w", w.Namespace, err)
		}
		c.events = append(c.events, events.Items...)
	}
	return c, nil
}

// involveWorkload adds the workload w and, of a Deployment, its ReplicaSets to the objects whose events are c's, so
// that the events of a ReplicaSet that cannot create pods are shown too.
func (c *component) involveWorkload(ctx context.Context, kube support.KubeSource, w diagnostics.Workload) error {
	meta, err := kube.Metadata.Resource(workloadResources[w.Resource]).Namespace(w.Namespace).Get(ctx, w.Name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read %s %s/%s: %w", w.Resource, w.Namespace, w.Name, err)
	}
	c.involved[meta.UID] = true
	if w.Resource != diagnostics.ResourceDeployments {
		return nil
	}
	sets, err := kube.Metadata.Resource(replicaSetResource).Namespace(w.Namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return fmt.Errorf("list the ReplicaSets in %s: %w", w.Namespace, err)
	}
	for _, rs := range sets.Items {
		if slices.ContainsFunc(rs.OwnerReferences, func(o metav1.OwnerReference) bool { return o.UID == meta.UID }) {
			c.involved[rs.UID] = true
		}
	}
	return nil
}

// componentPods returns the pods of the workloads of the node id.
func componentPods(ctx context.Context, kube support.KubeSource, id string) ([]corev1.Pod, error) {
	var out []corev1.Pod
	for _, w := range diagnostics.WorkloadsOf(id) {
		pods, err := listPods(ctx, kube, w)
		if err != nil {
			return nil, err
		}
		out = append(out, pods...)
	}
	return out, nil
}

// listPods lists the pods of w by its fixed namespace and labels.
func listPods(ctx context.Context, kube support.KubeSource, w diagnostics.Workload) ([]corev1.Pod, error) {
	l, err := kube.Kube.CoreV1().Pods(w.Namespace).List(ctx, metav1.ListOptions{LabelSelector: labels.SelectorFromSet(w.Selector).String()})
	if err != nil {
		return nil, fmt.Errorf("list the pods of %s/%s: %w", w.Namespace, w.Name, err)
	}
	return l.Items, nil
}

// findContainer returns the pod of pods called pod when it has a container or init container called container.
func findContainer(pods []corev1.Pod, pod, container string) *corev1.Pod {
	for i := range pods {
		if pods[i].Name != pod {
			continue
		}
		for _, c := range slices.Concat(pods[i].Spec.InitContainers, pods[i].Spec.Containers) {
			if c.Name == container {
				return &pods[i]
			}
		}
	}
	return nil
}

// readConnector reads the Connector resource name in namespace; nil when there is none.
func readConnector(ctx context.Context, kube support.KubeSource, namespace, name string) (*otilm.Connector, error) {
	u, err := kube.Dynamic.Resource(connectorResource).Namespace(namespace).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read the Connector %s/%s: %w", namespace, name, err)
	}
	conn := &otilm.Connector{}
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(u.Object, conn); err != nil {
		return nil, fmt.Errorf("read the Connector %s/%s: %w", namespace, name, err)
	}
	return conn, nil
}

// componentILM returns ILM's view of the connector id with the conditions of conn. A v1 catalogue connector is found
// in ILM's list by its URL, any other by its registered UUID.
func (s *Server) componentILM(id string, conn *otilm.Connector, scrubber *support.Scrubber) (*ComponentILM, *diagnostics.ConnectorFacts) {
	store := s.deps.Registrations
	listing, facts := s.ilmListing(id, conn)
	out := &ComponentILM{Status: ilmNotListed, Conditions: componentConditions(conn, scrubber)}
	if listing != nil {
		out.Status, out.StatusTime = diagnostics.ScrubText(scrubber, listing.Status, diagnostics.MaxLabel), listing.StatusSince
		// Approval is a past fact: it stays shown whatever the status is now.
		if listing.FirstConnected != nil {
			facts.Approved, facts.ApprovedAt = true, listing.FirstConnected
		}
	}
	refusal := store.RefusalOf(id)
	if refusal != nil {
		answer, truncated := diagnostics.ExtractAnswer(refusal.Answer, scrubber)
		out.Refusal = &ComponentRefusal{Time: refusal.Time, HttpStatus: refusal.HTTPStatus, Reason: refusal.Reason,
			Answer: optional(answer), AnswerTruncated: truncated}
		facts.Refused, facts.RefusedAt = true, &refusal.Time
	}
	if listing == nil && refusal == nil {
		started := store.Started()
		out.NoAnswerSince = &started
	}
	return out, facts
}

// ilmListing returns ILM's listing of the connector id as the registration passes recorded it, and what is known of
// its registration: when it was registered, and whether the operator recorded that its registration failed.
func (s *Server) ilmListing(id string, conn *otilm.Connector) (*diagnostics.Listing, *diagnostics.ConnectorFacts) {
	store := s.deps.Registrations
	facts := &diagnostics.ConnectorFacts{}
	if entry, ok := catalogueEntry(s.deps.Release, id); ok && entry.V1Only() {
		listing := store.ByURL(platform.ConnectorURL(entry))
		if listing != nil {
			facts.RegisteredAt = listing.FirstListed
		}
		return listing, facts
	}
	if conn == nil || conn.Status.Registration == nil {
		return nil, facts
	}
	reg := conn.Status.Registration
	if reg.RegisteredAt != nil {
		facts.RegisteredAt = &reg.RegisteredAt.Time
	} else if reg.Status == otilm.RegistrationStatusFailed {
		facts.Refused = true
	}
	if reg.UUID == "" {
		return nil, facts
	}
	return store.ByUUID(reg.UUID), facts
}

// componentConditions are the conditions of conn with their types, reasons and messages scrubbed and cut; nil when
// there are none.
func componentConditions(conn *otilm.Connector, scrubber *support.Scrubber) *[]ComponentCondition {
	if conn == nil || len(conn.Status.Conditions) == 0 {
		return nil
	}
	conditions := make([]ComponentCondition, len(conn.Status.Conditions))
	for i, c := range conn.Status.Conditions {
		conditions[i] = ComponentCondition{Type: diagnostics.ScrubText(scrubber, c.Type, diagnostics.MaxLabel),
			Status: ComponentConditionStatus(c.Status), Reason: optional(diagnostics.ScrubText(scrubber, c.Reason, diagnostics.MaxLabel)),
			Message: optional(diagnostics.ScrubText(scrubber, c.Message, diagnostics.MaxEventMessage))}
	}
	return &conditions
}

// componentPod is a pod of a component as the API answers it, with the reasons of its containers' terminations
// scrubbed.
func componentPod(p diagnostics.Pod, scrubber *support.Scrubber) ComponentPod {
	out := ComponentPod{Name: p.Name, Node: p.Node, Phase: p.Phase, Restarts: p.Restarts, Containers: make([]ComponentContainer, len(p.Containers))}
	for i, c := range p.Containers {
		out.Containers[i] = ComponentContainer{Name: c.Name, Ready: c.Ready, Restarts: c.Restarts}
		if t := c.LastTermination; t != nil {
			out.Containers[i].LastTermination = &ComponentTermination{Reason: diagnostics.ScrubText(scrubber, t.Reason, diagnostics.MaxLabel), ExitCode: t.ExitCode, Time: t.Time}
		}
	}
	return out
}
