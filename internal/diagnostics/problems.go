// Package diagnostics explains why a component of the platform is not working.
package diagnostics

import (
	"slices"

	corev1 "k8s.io/api/core/v1"
)

// States of a component.
const (
	StateReady = "ready"
	// StateDegraded is a component that serves with some of its replicas ready and others missing, as while a node
	// is down or in maintenance.
	StateDegraded = "degraded"
	StateWaiting  = "waiting"
	StateFailed   = "failed"
)

// ProblemNotReady is the problem of a component that is not ready for longer than expected and shows no other cause.
const ProblemNotReady = "the service is not ready"

// PodProblem returns the first problem of a fixed list that any container of the pods shows, init containers
// included, or "" when none does. subject names the component in the text: "connector" or "service". The texts
// are fixed: the pods' own messages stay out.
func PodProblem(pods []corev1.Pod, subject string) string {
	waiting := func(reasons ...string) bool {
		return anyContainer(pods, func(s *corev1.ContainerStatus) bool {
			return s.State.Waiting != nil && slices.Contains(reasons, s.State.Waiting.Reason)
		})
	}
	switch {
	case waiting("ErrImagePull", "ImagePullBackOff"):
		return "the image cannot be pulled; check the registry credentials and the proxy"
	case waiting("CrashLoopBackOff"):
		return "the " + subject + " keeps restarting; see its log"
	case anyContainer(pods, func(s *corev1.ContainerStatus) bool {
		t := s.LastTerminationState.Terminated
		return t != nil && t.Reason == "OOMKilled"
	}):
		return "the " + subject + " ran out of memory"
	case anyPod(pods, func(p *corev1.Pod) bool {
		for _, cond := range p.Status.Conditions {
			if cond.Type == corev1.PodScheduled && cond.Status == corev1.ConditionFalse {
				return true
			}
		}
		return false
	}):
		return "the " + subject + " cannot be scheduled"
	case waiting("CreateContainerConfigError"):
		return "a Secret or setting the " + subject + " needs is missing"
	}
	return ""
}

func anyPod(pods []corev1.Pod, match func(*corev1.Pod) bool) bool {
	for i := range pods {
		if match(&pods[i]) {
			return true
		}
	}
	return false
}

func anyContainer(pods []corev1.Pod, match func(*corev1.ContainerStatus) bool) bool {
	return anyPod(pods, func(p *corev1.Pod) bool {
		for _, statuses := range [][]corev1.ContainerStatus{p.Status.InitContainerStatuses, p.Status.ContainerStatuses} {
			for i := range statuses {
				if match(&statuses[i]) {
					return true
				}
			}
		}
		return false
	})
}
