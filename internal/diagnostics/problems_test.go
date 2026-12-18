package diagnostics

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
)

func waitingPod(reason string) corev1.Pod {
	return corev1.Pod{Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{
		{State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: reason}}},
	}}}
}

func TestPodProblemWordsTheSubject(t *testing.T) {
	oom := corev1.Pod{Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{
		{LastTerminationState: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{Reason: "OOMKilled"}}},
	}}}
	unscheduled := corev1.Pod{Status: corev1.PodStatus{Conditions: []corev1.PodCondition{
		{Type: corev1.PodScheduled, Status: corev1.ConditionFalse},
	}}}
	tests := []struct {
		name    string
		pods    []corev1.Pod
		subject string
		want    string
	}{
		{"crash loop of a service", []corev1.Pod{waitingPod("CrashLoopBackOff")}, "service", "the service keeps restarting; see its log"},
		{"crash loop of a connector", []corev1.Pod{waitingPod("CrashLoopBackOff")}, "connector", "the connector keeps restarting; see its log"},
		{"out of memory", []corev1.Pod{oom}, "service", "the service ran out of memory"},
		{"not scheduled", []corev1.Pod{unscheduled}, "service", "the service cannot be scheduled"},
		{"missing config", []corev1.Pod{waitingPod("CreateContainerConfigError")}, "service", "a Secret or setting the service needs is missing"},
		{"image pull", []corev1.Pod{waitingPod("ErrImagePull")}, "service", "the image cannot be pulled; check the registry credentials and the proxy"},
		{"no pods", nil, "service", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := PodProblem(tt.pods, tt.subject); got != tt.want {
				t.Errorf("PodProblem = %q, want %q", got, tt.want)
			}
		})
	}
}
