package v1alpha1_test

import (
	"testing"

	v1alpha1 "github.com/OmniTrustILM/appliance-ng/api/v1alpha1"
)

func TestClusterAddressHost(t *testing.T) {
	tests := []struct {
		name    string
		address v1alpha1.ClusterAddress
		want    string
	}{
		{"neither", v1alpha1.ClusterAddress{}, ""},
		{"virtual", v1alpha1.ClusterAddress{Virtual: "10.0.0.9"}, "10.0.0.9"},
		{"external", v1alpha1.ClusterAddress{External: "ilm.example.com"}, "ilm.example.com"},
		{"virtual wins", v1alpha1.ClusterAddress{Virtual: "10.0.0.9", External: "ilm.example.com"}, "10.0.0.9"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.address.Host(); got != tt.want {
				t.Errorf("Host() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestClusterNodeVoting(t *testing.T) {
	tests := []struct {
		role v1alpha1.NodeRole
		want bool
	}{
		{"", true},
		{v1alpha1.NodeRoleVoting, true},
		{v1alpha1.NodeRoleWorker, false},
	}
	for _, tt := range tests {
		if got := (v1alpha1.ClusterNode{Role: tt.role}).Voting(); got != tt.want {
			t.Errorf("role %q: Voting() = %v, want %v", tt.role, got, tt.want)
		}
	}
}

func TestAddressChangeRunning(t *testing.T) {
	tests := []struct {
		name   string
		change *v1alpha1.AddressChange
		want   bool
	}{
		{"unset", nil, false},
		{"in a step", &v1alpha1.AddressChange{Step: v1alpha1.AddressStepEndpoint}, true},
		{"done", &v1alpha1.AddressChange{Step: v1alpha1.AddressStepDone}, false},
		{"failed", &v1alpha1.AddressChange{Step: v1alpha1.AddressStepReady, Failure: "timeout"}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.change.Running(); got != tt.want {
				t.Errorf("Running() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestClusterStatusAddressInUse(t *testing.T) {
	address := v1alpha1.ClusterAddress{Virtual: "10.0.0.9"}
	tests := []struct {
		name   string
		status *v1alpha1.ClusterStatus
		want   string
	}{
		{"nil status", nil, ""},
		{"no change", &v1alpha1.ClusterStatus{}, ""},
		{"first change running", &v1alpha1.ClusterStatus{AddressChange: &v1alpha1.AddressChange{Address: address, Step: v1alpha1.AddressStepEndpoint}}, ""},
		{"change done", &v1alpha1.ClusterStatus{AddressChange: &v1alpha1.AddressChange{Address: address, Step: v1alpha1.AddressStepDone}}, "10.0.0.9"},
		{"later change running", &v1alpha1.ClusterStatus{AddressChange: &v1alpha1.AddressChange{Address: address, Step: v1alpha1.AddressStepEndpoint, InUse: "10.0.0.8"}}, "10.0.0.8"},
		{"later change failed", &v1alpha1.ClusterStatus{AddressChange: &v1alpha1.AddressChange{Address: address, Step: v1alpha1.AddressStepReady, Failure: "notReady", InUse: "10.0.0.8"}}, "10.0.0.8"},
		{"change away from the virtual address in use", &v1alpha1.ClusterStatus{AddressChange: &v1alpha1.AddressChange{Address: address, Previous: v1alpha1.ClusterAddress{Virtual: "10.0.0.8"}, Step: v1alpha1.AddressStepEndpoint, InUse: "10.0.0.8"}}, ""},
		{"failed change away from the virtual address in use", &v1alpha1.ClusterStatus{AddressChange: &v1alpha1.AddressChange{Address: v1alpha1.ClusterAddress{External: "ilm.example.com"}, Previous: v1alpha1.ClusterAddress{Virtual: "10.0.0.8"}, Step: v1alpha1.AddressStepReady, Failure: "notReady", InUse: "10.0.0.8"}}, ""},
		{"change that keeps the virtual address in use", &v1alpha1.ClusterStatus{AddressChange: &v1alpha1.AddressChange{Address: v1alpha1.ClusterAddress{Virtual: "10.0.0.8", Console: "10.0.0.7"}, Previous: v1alpha1.ClusterAddress{Virtual: "10.0.0.8"}, Step: v1alpha1.AddressStepEndpoint, InUse: "10.0.0.8"}}, "10.0.0.8"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.status.AddressInUse(); got != tt.want {
				t.Errorf("AddressInUse() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestNodeJoinRunning(t *testing.T) {
	node := func(step, failure string) v1alpha1.JoiningNode {
		return v1alpha1.JoiningNode{HostName: "n", Step: step, Failure: failure}
	}
	tests := []struct {
		name string
		join *v1alpha1.NodeJoin
		want bool
	}{
		{"unset", nil, false},
		{"all done", &v1alpha1.NodeJoin{Nodes: []v1alpha1.JoiningNode{node(v1alpha1.JoinStepDone, ""), node(v1alpha1.JoinStepDone, "")}}, false},
		{"one waiting", &v1alpha1.NodeJoin{Nodes: []v1alpha1.JoiningNode{node(v1alpha1.JoinStepDone, ""), node("", "")}}, true},
		{"one failed", &v1alpha1.NodeJoin{Nodes: []v1alpha1.JoiningNode{node(v1alpha1.JoinStepEtcd, "timeout"), node("", "")}}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.join.Running(); got != tt.want {
				t.Errorf("Running() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestUpdatePending(t *testing.T) {
	const version, node = "1.1.0", "ilm2.example.com"
	system := func(to, step, message string, nodes ...v1alpha1.NodeUpdate) *v1alpha1.UpdateStatus {
		return &v1alpha1.UpdateStatus{Kind: v1alpha1.UpdateKindSystem, To: to, Step: step, Message: message, Nodes: nodes}
	}
	for name, tc := range map[string]struct {
		update *v1alpha1.UpdateStatus
		want   bool
	}{
		"no update":                     {nil, false},
		"rollback":                      {&v1alpha1.UpdateStatus{Kind: v1alpha1.UpdateKindRollback, To: version}, false},
		"to another version":            {system("1.2.0", v1alpha1.UpdateStepTalos, ""), false},
		"done":                          {system(version, v1alpha1.UpdateStepDone, ""), false},
		"unfinished":                    {system(version, v1alpha1.UpdateStepTalos, ""), true},
		"failed":                        {system(version, v1alpha1.UpdateStepDone, "unsignedImage"), true},
		"node done, update failed":      {system(version, v1alpha1.UpdateStepTalos, "clusterNotReady", v1alpha1.NodeUpdate{Name: node, Done: true}), false},
		"node not done":                 {system(version, v1alpha1.UpdateStepTalos, "", v1alpha1.NodeUpdate{Name: node, Step: "install"}), true},
		"other node done, node unknown": {system(version, v1alpha1.UpdateStepTalos, "", v1alpha1.NodeUpdate{Name: "ilm3.example.com", Done: true}), true},
	} {
		if got := tc.update.Pending(node, version); got != tc.want {
			t.Errorf("%s: pending %v, want %v", name, got, tc.want)
		}
	}
}
