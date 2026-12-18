package diagnostics

import (
	"cmp"
	"slices"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/OmniTrustILM/appliance-ng/internal/support"
)

// Names of the steps a component goes through.
const (
	StepScheduled   = "scheduled"
	StepImagePulled = "imagePulled"
	StepRunning     = "running"
	StepReady       = "ready"
	StepRegistered  = "registered"
	StepApproved    = "approved"
)

// Results of a step.
const (
	ResultDone       = "done"
	ResultFailed     = "failed"
	ResultNotReached = "notReached"
)

// Step is one step a component goes through, with the time it was done or failed when known.
type Step struct {
	Name   string     `json:"name"`
	Result string     `json:"result"`
	Time   *time.Time `json:"time,omitempty"`
}

// ConnectorFacts is what is known of a connector's registration in ILM.
type ConnectorFacts struct {
	RegisteredAt *time.Time
	RefusedAt    *time.Time
	ApprovedAt   *time.Time
	Refused      bool
	Approved     bool
}

// Steps returns the steps of the worst of pods: scheduled, image pulled, running and ready, then registered and
// approved for a connector (conn is nil for any other component). A step after one that is not done is not reached.
func Steps(pods []corev1.Pod, events []corev1.Event, conn *ConnectorFacts) []Step {
	var worst []Step
	for i := range pods {
		steps := podSteps(&pods[i], events)
		if worst == nil || progress(steps) < progress(worst) {
			worst = steps
		}
	}
	if worst == nil {
		worst = podSteps(&corev1.Pod{}, nil)
	}
	if conn != nil {
		worst = append(worst, connectorSteps(conn)...)
	}
	for i := 1; i < len(worst); i++ {
		if worst[i-1].Result != ResultDone {
			worst[i] = Step{Name: worst[i].Name, Result: ResultNotReached}
		}
	}
	return worst
}

// progress ranks steps by how far they got: steps with a failure rank below any without, and either by the number
// of steps done.
func progress(steps []Step) int {
	for i, s := range steps {
		switch s.Result {
		case ResultFailed:
			return i
		case ResultNotReached:
			return len(steps) + i
		}
	}
	return 2 * len(steps)
}

func podSteps(pod *corev1.Pod, events []corev1.Event) []Step {
	return []Step{
		conditionStep(StepScheduled, pod, corev1.PodScheduled, true),
		imagePulledStep(pod, events),
		runningStep(pod),
		conditionStep(StepReady, pod, corev1.PodReady, false),
	}
}

// conditionStep is done when the pod's condition is true, and failed when it is false and failing counts.
func conditionStep(name string, pod *corev1.Pod, condition corev1.PodConditionType, canFail bool) Step {
	for _, c := range pod.Status.Conditions {
		if c.Type != condition {
			continue
		}
		switch {
		case c.Status == corev1.ConditionTrue:
			return Step{Name: name, Result: ResultDone, Time: timeOf(c.LastTransitionTime)}
		case c.Status == corev1.ConditionFalse && canFail:
			return Step{Name: name, Result: ResultFailed, Time: timeOf(c.LastTransitionTime)}
		}
	}
	return Step{Name: name, Result: ResultNotReached}
}

func imagePulledStep(pod *corev1.Pod, events []corev1.Event) Step {
	if waitsIn(pod, "ErrImagePull", "ImagePullBackOff") {
		return Step{Name: StepImagePulled, Result: ResultFailed}
	}
	var pulled *time.Time
	for _, e := range events {
		if t := support.EventTime(e); e.InvolvedObject.UID == pod.UID && e.Reason == "Pulled" && (pulled == nil || t.After(*pulled)) {
			pulled = &t
		}
	}
	if pulled != nil {
		return Step{Name: StepImagePulled, Result: ResultDone, Time: pulled}
	}
	statuses := slices.Concat(pod.Status.InitContainerStatuses, pod.Status.ContainerStatuses)
	if !slices.ContainsFunc(statuses, func(s corev1.ContainerStatus) bool { return s.ImageID != "" }) {
		return Step{Name: StepImagePulled, Result: ResultNotReached}
	}
	return Step{Name: StepImagePulled, Result: ResultDone, Time: firstStart(pod)}
}

// firstStart is when a container of pod, init containers included, first started that is still known, or nil.
func firstStart(pod *corev1.Pod) *time.Time {
	var first *time.Time
	for _, s := range slices.Concat(pod.Status.InitContainerStatuses, pod.Status.ContainerStatuses) {
		var started metav1.Time
		switch {
		case s.State.Running != nil:
			started = s.State.Running.StartedAt
		case s.State.Terminated != nil:
			started = s.State.Terminated.StartedAt
		case s.LastTerminationState.Terminated != nil:
			started = s.LastTerminationState.Terminated.StartedAt
		}
		if t := timeOf(started); t != nil && (first == nil || t.Before(*first)) {
			first = t
		}
	}
	return first
}

// runningStep is done when every container runs, at the start of the last of them.
func runningStep(pod *corev1.Pod) Step {
	if waitsIn(pod, "CrashLoopBackOff", "CreateContainerConfigError") {
		return Step{Name: StepRunning, Result: ResultFailed}
	}
	statuses := pod.Status.ContainerStatuses
	if len(statuses) == 0 || slices.ContainsFunc(statuses, func(s corev1.ContainerStatus) bool { return s.State.Running == nil }) {
		return Step{Name: StepRunning, Result: ResultNotReached}
	}
	last := slices.MaxFunc(statuses, func(a, b corev1.ContainerStatus) int {
		return a.State.Running.StartedAt.Compare(b.State.Running.StartedAt.Time)
	})
	return Step{Name: StepRunning, Result: ResultDone, Time: timeOf(last.State.Running.StartedAt)}
}

func waitsIn(pod *corev1.Pod, reasons ...string) bool {
	return anyContainer([]corev1.Pod{*pod}, func(s *corev1.ContainerStatus) bool {
		return s.State.Waiting != nil && slices.Contains(reasons, s.State.Waiting.Reason)
	})
}

func connectorSteps(conn *ConnectorFacts) []Step {
	registered := Step{Name: StepRegistered, Result: ResultNotReached}
	switch {
	case conn.Refused:
		registered = Step{Name: StepRegistered, Result: ResultFailed, Time: conn.RefusedAt}
	case conn.RegisteredAt != nil:
		registered = Step{Name: StepRegistered, Result: ResultDone, Time: conn.RegisteredAt}
	}
	approved := Step{Name: StepApproved, Result: ResultNotReached}
	if conn.Approved {
		approved = Step{Name: StepApproved, Result: ResultDone, Time: conn.ApprovedAt}
	}
	return []Step{registered, approved}
}

func timeOf(t metav1.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	v := t.Time
	return &v
}

// Pod is what the details of a component show of one of its pods.
type Pod struct {
	Name       string      `json:"name"`
	Node       string      `json:"node"`
	Phase      string      `json:"phase"`
	Restarts   int32       `json:"restarts"`
	Containers []Container `json:"containers"`
}

// Container is what the details of a component show of a container, init containers included.
type Container struct {
	Name            string       `json:"name"`
	Ready           bool         `json:"ready"`
	Restarts        int32        `json:"restarts"`
	LastTermination *Termination `json:"lastTermination,omitempty"`
}

// Termination is how a container last stopped.
type Termination struct {
	Reason   string    `json:"reason"`
	ExitCode int32     `json:"exitCode"`
	Time     time.Time `json:"time"`
}

// Pods returns the first MaxPods of pods with their status only, and whether any was left out.
func Pods(pods []corev1.Pod) ([]Pod, bool) {
	out := make([]Pod, 0, min(len(pods), MaxPods))
	for _, p := range pods[:min(len(pods), MaxPods)] {
		pod := Pod{Name: p.Name, Node: p.Spec.NodeName, Phase: string(p.Status.Phase), Containers: []Container{}}
		for _, s := range slices.Concat(p.Status.InitContainerStatuses, p.Status.ContainerStatuses) {
			pod.Restarts += s.RestartCount
			pod.Containers = append(pod.Containers, Container{
				Name: s.Name, Ready: s.Ready, Restarts: s.RestartCount, LastTermination: lastTermination(s),
			})
		}
		out = append(out, pod)
	}
	return out, len(pods) > MaxPods
}

func lastTermination(s corev1.ContainerStatus) *Termination {
	t := s.State.Terminated
	if t == nil {
		t = s.LastTerminationState.Terminated
	}
	if t == nil {
		return nil
	}
	at := t.FinishedAt.Time
	if at.IsZero() {
		at = t.StartedAt.Time
	}
	return &Termination{Reason: t.Reason, ExitCode: t.ExitCode, Time: at}
}

// EventGroup is the events of one reason and message, with the time and type of the newest of them.
type EventGroup struct {
	Time    time.Time `json:"time"`
	Type    string    `json:"type"`
	Reason  string    `json:"reason"`
	Message string    `json:"message"`
	Count   int32     `json:"count"`
}

// Events returns the events of the involved objects within EventWindow before now, grouped by reason and message,
// newest first: at most MaxEventGroups groups, and whether any was left out. Messages are scrubbed and cut at
// MaxEventMessage, reasons and types at MaxLabel.
func Events(events []corev1.Event, involved map[types.UID]bool, now time.Time, s *support.Scrubber) ([]EventGroup, bool) {
	type key struct{ reason, message string }
	groups := map[key]*EventGroup{}
	for _, e := range events {
		at := support.EventTime(e)
		if !involved[e.InvolvedObject.UID] || at.Before(now.Add(-EventWindow)) {
			continue
		}
		k := key{e.Reason, e.Message}
		g, ok := groups[k]
		if !ok {
			g = &EventGroup{Reason: e.Reason, Message: e.Message}
			groups[k] = g
		}
		g.Count += eventCount(e)
		if !ok || at.After(g.Time) {
			g.Time, g.Type = at, e.Type
		}
	}
	out := make([]EventGroup, 0, len(groups))
	for _, g := range groups {
		out = append(out, *g)
	}
	slices.SortFunc(out, func(a, b EventGroup) int {
		return cmp.Or(b.Time.Compare(a.Time), cmp.Compare(a.Reason, b.Reason), cmp.Compare(a.Message, b.Message))
	})
	truncated := len(out) > MaxEventGroups
	out = out[:min(len(out), MaxEventGroups)]
	for i := range out {
		out[i].Message = ScrubText(s, out[i].Message, MaxEventMessage)
		out[i].Reason = ScrubText(s, out[i].Reason, MaxLabel)
		out[i].Type = ScrubText(s, out[i].Type, MaxLabel)
	}
	return out, truncated
}

// eventCount is how often e happened: the count of its series when it has one, else its own, at least once.
func eventCount(e corev1.Event) int32 {
	if e.Series != nil && e.Series.Count > 0 {
		return e.Series.Count
	}
	return max(e.Count, 1)
}
