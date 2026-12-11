package hsm

import (
	"context"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"sigs.k8s.io/controller-runtime/pkg/event"

	v1alpha1 "github.com/OmniTrustILM/appliance-ng/api/v1alpha1"
)

func withDevices(n int64, ready bool) *corev1.Node {
	status := corev1.ConditionFalse
	if ready {
		status = corev1.ConditionTrue
	}
	return &corev1.Node{Status: corev1.NodeStatus{
		Allocatable: corev1.ResourceList{yubiHSMResource: *resource.NewQuantity(n, resource.DecimalSI)},
		Conditions:  []corev1.NodeCondition{{Type: corev1.NodeReady, Status: status}},
	}}
}

// withSerialDevice is n advertising the device of the YubiHSM with serial too.
func withSerialDevice(n *corev1.Node, serial string) *corev1.Node {
	n.Status.Allocatable[corev1.ResourceName(deviceDomain+serialDevice(serial))] = *resource.NewQuantity(1, resource.DecimalSI)
	return n
}

// TestNodeUpdatesThatChangeTheDevicesReconcile lets through the node updates that plug or unplug a YubiHSM, and maps
// them to the Appliance; other node updates wait for the next poll.
func TestNodeUpdatesThatChangeTheDevicesReconcile(t *testing.T) {
	for _, tc := range []struct {
		name          string
		before, after *corev1.Node
		want          bool
	}{
		{"unplugged", withDevices(1, true), withDevices(0, true), true},
		{"plugged in", withDevices(0, true), withDevices(1, true), true},
		{"readiness alone", withDevices(1, true), withDevices(1, false), false},
		{"serial device plugged in", withDevices(1, true), withSerialDevice(withDevices(1, true), "0012345678"), true},
		{"serial device unplugged", withSerialDevice(withDevices(1, true), "0012345678"), withDevices(1, true), true},
		{"serial device readiness alone", withSerialDevice(withDevices(1, true), "0012345678"), withSerialDevice(withDevices(1, false), "0012345678"), false},
	} {
		if got := (deviceChanged{}).Update(event.UpdateEvent{ObjectOld: tc.before, ObjectNew: tc.after}); got != tc.want {
			t.Errorf("%s: let through %v, want %v", tc.name, got, tc.want)
		}
	}
	if !(deviceChanged{}).Update(event.UpdateEvent{ObjectOld: &corev1.Pod{}, ObjectNew: withDevices(1, true)}) {
		t.Error("an update of another kind was held back")
	}
	if reqs := applianceRequest(context.Background(), withDevices(1, true)); len(reqs) != 1 || reqs[0].Name != v1alpha1.ApplianceName {
		t.Errorf("requests %v, want the Appliance", reqs)
	}
}
