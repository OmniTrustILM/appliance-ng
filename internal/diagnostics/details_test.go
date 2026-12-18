package diagnostics

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/OmniTrustILM/appliance-ng/internal/support"
)

var t0 = time.Date(2026, 12, 17, 14, 0, 0, 0, time.UTC)

func at(minutes int) metav1.Time { return metav1.NewTime(t0.Add(time.Duration(minutes) * time.Minute)) }

// readyPod is a pod that went through every step, one minute apart.
func readyPod(name string) corev1.Pod {
	return corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, UID: types.UID(name)},
		Spec:       corev1.PodSpec{NodeName: "node-1"},
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
			Conditions: []corev1.PodCondition{
				{Type: corev1.PodScheduled, Status: corev1.ConditionTrue, LastTransitionTime: at(1)},
				{Type: corev1.PodReady, Status: corev1.ConditionTrue, LastTransitionTime: at(4)},
			},
			ContainerStatuses: []corev1.ContainerStatus{{
				Name: "app", Ready: true, ImageID: "sha256:1",
				State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{StartedAt: at(3)}},
			}},
		},
	}
}

func crashLoopPod(name string) corev1.Pod {
	p := readyPod(name)
	p.Status.Conditions[1].Status = corev1.ConditionFalse
	p.Status.ContainerStatuses[0] = corev1.ContainerStatus{
		Name: "app", ImageID: "sha256:1", RestartCount: 5,
		State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}},
		LastTerminationState: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{
			Reason: "Error", ExitCode: 1, StartedAt: at(5), FinishedAt: at(6),
		}},
	}
	return p
}

func results(steps []Step) string {
	var parts []string
	for _, s := range steps {
		parts = append(parts, s.Name+"="+s.Result)
	}
	return strings.Join(parts, " ")
}

func TestStepsCrashLoop(t *testing.T) {
	pulled := corev1.Event{InvolvedObject: corev1.ObjectReference{UID: "p"}, Reason: "Pulled", LastTimestamp: at(2)}
	steps := Steps([]corev1.Pod{crashLoopPod("p")}, []corev1.Event{pulled}, &ConnectorFacts{})
	want := "scheduled=done imagePulled=done running=failed ready=notReached registered=notReached approved=notReached"
	if got := results(steps); got != want {
		t.Fatalf("steps = %s, want %s", got, want)
	}
	if !steps[0].Time.Equal(t0.Add(time.Minute)) || !steps[1].Time.Equal(t0.Add(2*time.Minute)) {
		t.Errorf("times = %v %v", steps[0].Time, steps[1].Time)
	}
	if steps[2].Time != nil || steps[3].Time != nil {
		t.Error("a step not done has a time")
	}
}

// initCrashLoopPod is a pod whose init container keeps failing, whose image pulls are no longer in the events.
func initCrashLoopPod(name string) corev1.Pod {
	p := crashLoopPod(name)
	p.Status.InitContainerStatuses = []corev1.ContainerStatus{p.Status.ContainerStatuses[0]}
	p.Status.InitContainerStatuses[0].Name = "init"
	p.Status.ContainerStatuses[0] = corev1.ContainerStatus{
		Name:  "app",
		State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "PodInitializing"}},
	}
	return p
}

func TestStepsInitContainerCrashLoop(t *testing.T) {
	pods := []corev1.Pod{initCrashLoopPod("p")}
	want := "scheduled=done imagePulled=done running=failed ready=notReached"
	if got := results(Steps(pods, nil, nil)); got != want {
		t.Errorf("steps = %s, want %s", got, want)
	}
	if got := PodProblem(pods, "service"); got != "the service keeps restarting; see its log" {
		t.Errorf("problem = %q", got)
	}
}

func TestStepsImagePullFailed(t *testing.T) {
	p := readyPod("p")
	p.Status.Conditions = p.Status.Conditions[:1]
	p.Status.ContainerStatuses[0] = corev1.ContainerStatus{
		Name:  "app",
		State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ImagePullBackOff"}},
	}
	want := "scheduled=done imagePulled=failed running=notReached ready=notReached"
	if got := results(Steps([]corev1.Pod{p}, nil, nil)); got != want {
		t.Errorf("steps = %s, want %s", got, want)
	}
}

func TestStepsWorstPod(t *testing.T) {
	steps := Steps([]corev1.Pod{readyPod("a"), crashLoopPod("b"), readyPod("c")}, nil, nil)
	want := "scheduled=done imagePulled=done running=failed ready=notReached"
	if got := results(steps); got != want {
		t.Errorf("steps = %s, want %s", got, want)
	}
	// The image was pulled without a Pulled event: the time is the container's start.
	if !steps[1].Time.Equal(t0.Add(5 * time.Minute)) {
		t.Errorf("image pulled at %v", steps[1].Time)
	}
}

// A pod with a failed step is worse than one that has not reached a step: a crash loop beats a pending pod.
func TestStepsFailedPodBeatsPendingPod(t *testing.T) {
	pending := corev1.Pod{ObjectMeta: metav1.ObjectMeta{UID: "pending"}, Status: corev1.PodStatus{Phase: corev1.PodPending}}
	for _, pods := range [][]corev1.Pod{{pending, crashLoopPod("b")}, {crashLoopPod("b"), pending}} {
		want := "scheduled=done imagePulled=done running=failed ready=notReached"
		if got := results(Steps(pods, nil, nil)); got != want {
			t.Errorf("steps = %s, want %s", got, want)
		}
	}
}

// Of several Pulled events of a pod, the newest gives the time the image was pulled.
func TestStepsImagePulledAtTheNewestPull(t *testing.T) {
	pulled := func(minute int) corev1.Event {
		return corev1.Event{InvolvedObject: corev1.ObjectReference{UID: "p"}, Reason: "Pulled", LastTimestamp: at(minute)}
	}
	steps := Steps([]corev1.Pod{crashLoopPod("p")}, []corev1.Event{pulled(1), pulled(7), pulled(2)}, nil)
	if steps[1].Time == nil || !steps[1].Time.Equal(t0.Add(7*time.Minute)) {
		t.Errorf("image pulled at %v, want the newest Pulled event", steps[1].Time)
	}
}

func TestStepsReadyConnector(t *testing.T) {
	registered, approved := t0.Add(5*time.Minute), t0.Add(6*time.Minute)
	tests := []struct {
		name string
		conn *ConnectorFacts
		want string
	}{
		{"platform node", nil, "scheduled=done imagePulled=done running=done ready=done"},
		{"approved", &ConnectorFacts{RegisteredAt: &registered, Approved: true, ApprovedAt: &approved},
			"scheduled=done imagePulled=done running=done ready=done registered=done approved=done"},
		{"no uuid yet", &ConnectorFacts{RegisteredAt: &registered},
			"scheduled=done imagePulled=done running=done ready=done registered=done approved=notReached"},
		{"refused", &ConnectorFacts{Refused: true, RefusedAt: &registered},
			"scheduled=done imagePulled=done running=done ready=done registered=failed approved=notReached"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			steps := Steps([]corev1.Pod{readyPod("p")}, nil, tt.conn)
			if got := results(steps); got != tt.want {
				t.Errorf("steps = %s, want %s", got, tt.want)
			}
			if !steps[2].Time.Equal(t0.Add(3*time.Minute)) || !steps[3].Time.Equal(t0.Add(4*time.Minute)) {
				t.Errorf("running at %v, ready at %v", steps[2].Time, steps[3].Time)
			}
			if tt.conn != nil && !steps[4].Time.Equal(registered) {
				t.Errorf("registered at %v", steps[4].Time)
			}
		})
	}
}

func TestStepsUnscheduledAndNoPods(t *testing.T) {
	unscheduled := corev1.Pod{Status: corev1.PodStatus{Conditions: []corev1.PodCondition{
		{Type: corev1.PodScheduled, Status: corev1.ConditionFalse, LastTransitionTime: at(1)},
	}}}
	if got, want := results(Steps([]corev1.Pod{unscheduled}, nil, nil)),
		"scheduled=failed imagePulled=notReached running=notReached ready=notReached"; got != want {
		t.Errorf("unscheduled: %s", got)
	}
	if got, want := results(Steps(nil, nil, nil)),
		"scheduled=notReached imagePulled=notReached running=notReached ready=notReached"; got != want {
		t.Errorf("no pods: %s", got)
	}
}

func TestPodsOmitsSpec(t *testing.T) {
	p := crashLoopPod("p")
	p.Spec.Containers = []corev1.Container{{Name: "app", Env: []corev1.EnvVar{{Name: "PASSWORD", Value: "hunter2"}}}}
	p.Spec.Volumes = []corev1.Volume{{Name: "secret-volume"}}
	p.Status.InitContainerStatuses = []corev1.ContainerStatus{{Name: "init", Ready: true}}
	pods, truncated := Pods([]corev1.Pod{p})
	if truncated || len(pods) != 1 {
		t.Fatalf("pods = %+v, truncated %v", pods, truncated)
	}
	out, err := json.Marshal(pods)
	if err != nil {
		t.Fatal(err)
	}
	for _, leak := range []string{"env", "volumes", "hunter2", "PASSWORD", "secret-volume", "spec"} {
		if strings.Contains(string(out), leak) {
			t.Errorf("output holds %q: %s", leak, out)
		}
	}
	want := `[{"name":"p","node":"node-1","phase":"Running","restarts":5,"containers":[` +
		`{"name":"init","ready":true,"restarts":0},` +
		`{"name":"app","ready":false,"restarts":5,"lastTermination":{"reason":"Error","exitCode":1,"time":"2026-12-17T14:06:00Z"}}]}]`
	if string(out) != want {
		t.Errorf("json = %s\nwant   %s", out, want)
	}
}

// A termination without a finish time is dated by its start.
func TestPodsTerminationWithoutFinishTime(t *testing.T) {
	p := crashLoopPod("p")
	p.Status.ContainerStatuses[0].LastTerminationState.Terminated.FinishedAt = metav1.Time{}
	pods, _ := Pods([]corev1.Pod{p})
	if got := pods[0].Containers[0].LastTermination; got == nil || !got.Time.Equal(t0.Add(5*time.Minute)) {
		t.Errorf("termination = %+v, want dated at the start", got)
	}
}

func TestPodsTruncatesAtTen(t *testing.T) {
	var in []corev1.Pod
	for i := range MaxPods + 2 {
		in = append(in, readyPod(fmt.Sprintf("p-%02d", i)))
	}
	pods, truncated := Pods(in)
	if !truncated || len(pods) != MaxPods {
		t.Errorf("%d pods, truncated %v", len(pods), truncated)
	}
	if _, truncated := Pods(in[:MaxPods]); truncated {
		t.Error("ten pods are truncated")
	}
}

func event(uid, reason, message string, minutesAgo int, count int32) corev1.Event {
	return corev1.Event{
		InvolvedObject: corev1.ObjectReference{UID: types.UID(uid)},
		Type:           corev1.EventTypeWarning, Reason: reason, Message: message, Count: count,
		LastTimestamp: metav1.NewTime(t0.Add(-time.Duration(minutesAgo) * time.Minute)),
	}
}

func TestEventsGroupsAndCuts(t *testing.T) {
	involved := map[types.UID]bool{"pod": true, "rs": true}
	var in []corev1.Event
	for i := range MaxEventGroups + 1 {
		in = append(in, event("pod", "Unhealthy", fmt.Sprintf("probe %d failed", i), i+1, 1))
	}
	in = append(in,
		event("rs", "Unhealthy", "probe 0 failed", 30, 2),           // same group as the newest
		event("pod", "Long", strings.Repeat("m", 600), 0, 0),        // cut
		event("pod", "Old", "an hour ago", 61, 1),                   // too old
		event("other", "Foreign", "another component", 0, 1),        // not involved
		event("pod", "Secret", "password=hunter2 in the log", 0, 1), // scrubbed
	)
	groups, truncated := Events(in, involved, t0, support.NewScrubber(nil))
	if !truncated || len(groups) != MaxEventGroups {
		t.Fatalf("%d groups, truncated %v", len(groups), truncated)
	}
	byReason := map[string]EventGroup{}
	for i, g := range groups {
		if i > 0 && g.Time.After(groups[i-1].Time) {
			t.Errorf("groups are not newest first at %d", i)
		}
		if g.Reason != "Unhealthy" {
			byReason[g.Reason] = g
		}
		if g.Reason == "Unhealthy" && g.Message == "probe 0 failed" && (g.Count != 3 || !g.Time.Equal(t0.Add(-time.Minute))) {
			t.Errorf("group of probe 0 = %+v, want count 3 at its newest time", g)
		}
	}
	for _, gone := range []string{"Old", "Foreign"} {
		if _, ok := byReason[gone]; ok {
			t.Errorf("event %s is listed", gone)
		}
	}
	long := byReason["Long"]
	if long.Message != strings.Repeat("m", MaxEventMessage)+"…" || long.Count != 1 {
		t.Errorf("long message = %d bytes, count %d", len(long.Message), long.Count)
	}
	if msg := byReason["Secret"].Message; strings.Contains(msg, "hunter2") || msg == "" {
		t.Errorf("message not scrubbed: %q", msg)
	}
}

func TestEventsFitWithoutTruncation(t *testing.T) {
	ev := event("pod", "Pulled", "pulled", 0, 1)
	ev.LastTimestamp = metav1.Time{}
	ev.EventTime = metav1.NewMicroTime(t0)
	groups, truncated := Events([]corev1.Event{ev}, map[types.UID]bool{"pod": true}, t0, support.NewScrubber(nil))
	if truncated || len(groups) != 1 || !groups[0].Time.Equal(t0) || groups[0].Type != corev1.EventTypeWarning {
		t.Errorf("groups = %+v, truncated %v", groups, truncated)
	}
}

// A recurring event counts and dates by its series: its last observation, past the window of its first one.
func TestEventsScrubReasonsAndTypes(t *testing.T) {
	ev := event("pod", "Failed planted-secret-1", "pulled", 0, 1)
	ev.Type = "Warning planted-secret-1"
	s := support.NewScrubber([][]byte{[]byte("planted-secret-1")})
	groups, _ := Events([]corev1.Event{ev}, map[types.UID]bool{"pod": true}, t0, s)
	if len(groups) != 1 || groups[0].Reason != "Failed <redacted>" || groups[0].Type != "Warning <redacted>" {
		t.Errorf("groups = %+v, want the reason and type scrubbed", groups)
	}
}

func TestEventsOfASeries(t *testing.T) {
	ev := event("pod", "BackOff", "Back-off restarting", 90, 1)
	ev.LastTimestamp = metav1.Time{}
	ev.EventTime = metav1.NewMicroTime(t0.Add(-90 * time.Minute))
	ev.Series = &corev1.EventSeries{Count: 42, LastObservedTime: metav1.NewMicroTime(t0.Add(-2 * time.Minute))}
	groups, _ := Events([]corev1.Event{ev}, map[types.UID]bool{"pod": true}, t0, support.NewScrubber(nil))
	if len(groups) != 1 || groups[0].Count != 42 || !groups[0].Time.Equal(t0.Add(-2*time.Minute)) {
		t.Errorf("groups = %+v, want the series' count at its last observation", groups)
	}
}

func TestCut(t *testing.T) {
	tests := []struct {
		in   string
		max  int
		want string
	}{
		{"short", 10, "short"},
		{"exactly", 7, "exactly"},
		{"abcdef", 3, "abc…"},
		{"ééé", 3, "é…"}, // never splits a rune
	}
	for _, tt := range tests {
		if got := Cut(tt.in, tt.max); got != tt.want {
			t.Errorf("Cut(%q, %d) = %q, want %q", tt.in, tt.max, got, tt.want)
		}
	}
}
