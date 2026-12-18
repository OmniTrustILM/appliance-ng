package diagnostics

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	otilm "github.com/OmniTrustILM/operator/api/v1alpha1"

	"github.com/OmniTrustILM/appliance-ng/api/v1alpha1"
	"github.com/OmniTrustILM/appliance-ng/internal/hsm"
)

// State is the state of a node of the map, with the fixed problem of a failed one, the failed node a waiting one
// needs, the time of its last change when known, and the ready and desired replicas of a node that runs in the cluster.
type State struct {
	Node
	State, Problem, BlockedBy string
	Since                     *time.Time
	Ready, Desired            int32
}

// ExternalProbe tells the state of the external service of the node id as checked with the saved settings: ready,
// failed with the dependency probe's fixed reason, or waiting while it was not checked yet.
type ExternalProbe func(ctx context.Context, id string) (state, reason string)

// cnpgCluster is the kind of the CNPG Cluster that runs PostgreSQL.
var cnpgCluster = schema.GroupVersionKind{Group: "postgresql.cnpg.io", Version: "v1", Kind: "Cluster"}

// externalProblems are the texts that follow the service's name for each reason of the dependency probe.
var externalProblems = map[string]string{
	"unreachable": "cannot be reached",
	"untrusted":   "its certificate is not trusted",
	"authFailed":  "refused the saved credentials",
	"notFound":    "the database, virtual host or realm does not exist",
	"timeout":     "did not answer in time",
	"invalid":     "answered something unexpected",
	"failed":      "the check failed",
}

// hsmProblems are the texts of the reasons an HSM profile is not available that need no look at its pods.
var hsmProblems = map[string]string{
	hsm.ReasonTokenNotPresent:  "the token is not present in the HSM",
	hsm.ReasonNodeNotInSpec:    "the HSM profile names a node that is not in the appliance",
	hsm.ReasonNodeNotInCluster: "the HSM profile names a node that is not in the cluster",
	hsm.ReasonNotRendered:      "the HSM connector could not be configured",
}

// severity ranks the states from best to worst.
var severity = map[string]int{StateReady: 0, StateDegraded: 1, StateWaiting: 2, StateFailed: 3}

// States returns the state of every node of g, in its order: the ilm box takes the worst state of its rows, and a
// waiting node names the first node it needs that failed.
func States(ctx context.Context, r client.Reader, a *v1alpha1.Appliance, g Graph, probe ExternalProbe,
	now time.Time) ([]State, error) {
	states := make([]State, len(g.Nodes))
	byID := make(map[string]*State, len(g.Nodes))
	box := -1
	for i, n := range g.Nodes {
		states[i].Node = n
		byID[n.ID] = &states[i]
		if n.ID == NodeILM {
			box = i
			continue
		}
		if err := fill(ctx, r, a, probe, now, &states[i]); err != nil {
			return nil, fmt.Errorf("state of %s: %w", n.ID, err)
		}
	}
	if box >= 0 {
		states[box].State = worstRow(states)
	}
	for i := range states {
		if states[i].State == StateWaiting {
			states[i].BlockedBy = firstFailed(g.Needs(states[i].ID), byID)
		}
	}
	return states, nil
}

// worstRow is the worst state of the rows of the ilm box among states; ready when there are none.
func worstRow(states []State) string {
	worst := StateReady
	for _, s := range states {
		if s.Group == GroupILM && severity[s.State] > severity[worst] {
			worst = s.State
		}
	}
	return worst
}

// firstFailed is the first of needs whose state in byID failed, or "".
func firstFailed(needs []string, byID map[string]*State) string {
	if j := slices.IndexFunc(needs, func(id string) bool { return byID[id] != nil && byID[id].State == StateFailed }); j >= 0 {
		return needs[j]
	}
	return ""
}

// fill sets the state of s from where its node's state comes from.
func fill(ctx context.Context, r client.Reader, a *v1alpha1.Appliance, probe ExternalProbe, now time.Time,
	s *State) error {
	switch {
	case s.External:
		var reason string
		s.State, reason = probe(ctx, s.ID)
		if s.State == StateFailed {
			s.Problem = externalProblem(s.DisplayName, reason)
		}
		return nil
	case s.Kind == KindConnector:
		if p := hsmProfile(a, s.ID); p != nil {
			return fillHSM(ctx, r, a, p, s)
		}
		s.State = StateWaiting
		if i := slices.IndexFunc(a.Status.Connectors, func(c v1alpha1.ConnectorState) bool { return c.Name == s.ID }); i >= 0 {
			s.State, s.Problem = a.Status.Connectors[i].State, a.Status.Connectors[i].Problem
		}
		return nil
	}
	return fillWorkload(ctx, r, now, s)
}

// externalProblem is the fixed text of reason for the external service named name.
func externalProblem(name, reason string) string {
	text, ok := externalProblems[reason]
	if !ok {
		text = externalProblems["failed"]
	}
	return name + " " + text
}

// hsmProfile returns the HSM profile whose connector is the node id, or nil.
func hsmProfile(a *v1alpha1.Appliance, id string) *v1alpha1.HsmProfile {
	name, ok := strings.CutPrefix(id, hsmNodePrefix)
	if !ok {
		return nil
	}
	if i := slices.IndexFunc(a.Spec.Hsm, func(p v1alpha1.HsmProfile) bool { return p.Name == name }); i >= 0 {
		return &a.Spec.Hsm[i]
	}
	return nil
}

// Problems of a connector's registration in ILM, as the operator records it.
const (
	ProblemRegistration = "ILM refused the registration"
	ProblemUnreachable  = "ILM cannot reach the connector"
)

// fillHSM sets the state of the connector of the HSM profile p from the profile's status and its registration in
// ILM: waiting until there is a status, and for a connector that is not ready without a known problem in its pods.
func fillHSM(ctx context.Context, r client.Reader, a *v1alpha1.Appliance, p *v1alpha1.HsmProfile, s *State) error {
	s.State = StateWaiting
	i := slices.IndexFunc(a.Status.Hsm, func(st v1alpha1.HsmProfileStatus) bool { return st.Name == p.Name })
	if i < 0 {
		return nil
	}
	switch status := a.Status.Hsm[i]; {
	case status.Available:
		return fillHSMRegistration(ctx, r, s)
	case status.Reason == hsm.ReasonDeviceAbsent:
		s.State, s.Problem = StateFailed, "the HSM device is not plugged into "+p.Node
	case hsmProblems[status.Reason] != "":
		s.State, s.Problem = StateFailed, hsmProblems[status.Reason]
	case status.Reason == hsm.ReasonConnectorNotReady:
		pods, err := listPods(ctx, r, WorkloadsOf(s.ID)[0])
		if err != nil {
			return err
		}
		if problem := PodProblem(pods, "connector"); problem != "" {
			s.State, s.Problem = StateFailed, problem
		}
	}
	return nil
}

// fillHSMRegistration sets the state of the available HSM connector s from its Connector's registration: failed when
// ILM refused it or cannot reach the connector, ready otherwise.
func fillHSMRegistration(ctx context.Context, r client.Reader, s *State) error {
	s.State = StateReady
	c := &otilm.Connector{}
	err := r.Get(ctx, client.ObjectKey{Namespace: hsm.Namespace, Name: s.ID}, c)
	if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read the Connector %s/%s: %w", hsm.Namespace, s.ID, err)
	}
	if reg := c.Status.Registration; reg != nil {
		switch reg.Status {
		case otilm.RegistrationStatusFailed:
			s.State, s.Problem = StateFailed, ProblemRegistration
		case otilm.RegistrationStatusOffline:
			s.State, s.Problem = StateFailed, ProblemUnreachable
		}
	}
	return nil
}

// fillWorkload sets the state of an in-cluster node from its workload and pods, and its time from the latest
// change of its pods' readiness.
func fillWorkload(ctx context.Context, r client.Reader, now time.Time, s *State) error {
	w := WorkloadsOf(s.ID)[0]
	ready, desired, rolledOut, err := replicas(ctx, r, w)
	if err != nil {
		return err
	}
	pods, err := listPods(ctx, r, w)
	if err != nil {
		return err
	}
	s.Ready, s.Desired = ready, desired
	s.State, s.Problem = workloadState(ready, desired, rolledOut, pods, now)
	s.Since = lastReadyChange(pods)
	return nil
}

// workloadState is, once the workload has rolled out its newest spec, ready when every desired replica is ready and
// degraded, with the problem its pods show if any, while some are; the ready pods of an older spec must not hide a new
// one that fails. Otherwise it is failed with the problem its pods show, or when its newest pod is older than
// NotReadyAfter, and waiting until then.
func workloadState(ready, desired int32, rolledOut bool, pods []corev1.Pod, now time.Time) (state, problem string) {
	if rolledOut && desired > 0 && ready >= desired {
		return StateReady, ""
	}
	if rolledOut && ready > 0 {
		return StateDegraded, PodProblem(pods, "service")
	}
	if problem := PodProblem(pods, "service"); problem != "" {
		return StateFailed, problem
	}
	var newest time.Time
	for i := range pods {
		if t := pods[i].CreationTimestamp.Time; t.After(newest) {
			newest = t
		}
	}
	if !newest.IsZero() && now.Sub(newest) > NotReadyAfter {
		return StateFailed, ProblemNotReady
	}
	return StateWaiting, ""
}

// replicas returns the ready and desired replicas of w and whether its controller has seen its newest spec and every
// pod it has is of that spec, however many are missing; none of either when it or its kind does not exist.
func replicas(ctx context.Context, r client.Reader, w Workload) (ready, desired int32, rolledOut bool, err error) {
	key := client.ObjectKey{Namespace: w.Namespace, Name: w.Name}
	switch w.Resource {
	case ResourceDaemonSets:
		ds := &appsv1.DaemonSet{}
		err = r.Get(ctx, key, ds)
		ready, desired = ds.Status.NumberReady, ds.Status.DesiredNumberScheduled
		rolledOut = ds.Status.ObservedGeneration >= ds.Generation &&
			ds.Status.UpdatedNumberScheduled == ds.Status.CurrentNumberScheduled
	case ResourceStatefulSets:
		sts := &appsv1.StatefulSet{}
		err = r.Get(ctx, key, sts)
		ready, desired = sts.Status.ReadyReplicas, replicasOrOne(sts.Spec.Replicas)
		rolledOut = sts.Status.ObservedGeneration >= sts.Generation && sts.Status.UpdatedReplicas == sts.Status.Replicas
	case ResourceCNPGClusters:
		u := &unstructured.Unstructured{}
		u.SetGroupVersionKind(cnpgCluster)
		err = r.Get(ctx, key, u)
		instances, _, _ := unstructured.NestedInt64(u.Object, "spec", "instances")
		readyInstances, _, _ := unstructured.NestedInt64(u.Object, "status", "readyInstances")
		phase, _, _ := unstructured.NestedString(u.Object, "status", "phase")
		// CloudNativePG names its phase while it replaces instances with a newer image or spec "Upgrading …".
		ready, desired, rolledOut = int32(readyInstances), int32(instances), !strings.HasPrefix(phase, "Upgrading")
	default:
		d := &appsv1.Deployment{}
		err = r.Get(ctx, key, d)
		ready, desired = d.Status.ReadyReplicas, replicasOrOne(d.Spec.Replicas)
		rolledOut = d.Status.ObservedGeneration >= d.Generation && d.Status.UpdatedReplicas == d.Status.Replicas &&
			d.Status.Replicas <= desired
	}
	// A kind whose CRD is not installed yet is as absent as a missing object.
	if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
		return 0, 0, false, nil
	}
	if err != nil {
		return 0, 0, false, fmt.Errorf("read %s %s/%s: %w", w.Resource, w.Namespace, w.Name, err)
	}
	return ready, desired, rolledOut, nil
}

// replicasOrOne is the desired replicas of a Deployment or StatefulSet, which default to one.
func replicasOrOne(n *int32) int32 {
	if n == nil {
		return 1
	}
	return *n
}

func listPods(ctx context.Context, r client.Reader, w Workload) ([]corev1.Pod, error) {
	var list corev1.PodList
	if err := r.List(ctx, &list, client.InNamespace(w.Namespace), client.MatchingLabels(w.Selector)); err != nil {
		return nil, fmt.Errorf("list the pods of %s/%s: %w", w.Namespace, w.Name, err)
	}
	return list.Items, nil
}

// lastReadyChange returns the latest time a pod of pods became ready or not ready, or nil when none is known.
func lastReadyChange(pods []corev1.Pod) *time.Time {
	var last *time.Time
	for i := range pods {
		for _, c := range pods[i].Status.Conditions {
			if t := timeOf(c.LastTransitionTime); c.Type == corev1.PodReady && t != nil && (last == nil || t.After(*last)) {
				last = t
			}
		}
	}
	return last
}
