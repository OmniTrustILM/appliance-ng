package cluster

import (
	"testing"

	"github.com/OmniTrustILM/appliance-ng/internal/talos"
)

func members(healthy ...bool) []talos.EtcdMember {
	names := []string{"ilm", "ilm2", "ilm3"}
	out := make([]talos.EtcdMember, 0, len(healthy))
	for i, h := range healthy {
		out = append(out, talos.EtcdMember{ID: uint64(i + 1), HostName: names[i], Healthy: h})
	}
	return out
}

func TestMajority(t *testing.T) {
	learner := append(members(true, true), talos.EtcdMember{ID: 9, HostName: "ilm3", Learner: true, Healthy: true})
	for _, tc := range []struct {
		name    string
		members []talos.EtcdMember
		change  NodeChange
		ok      bool
	}{
		{"drain one of three", members(true, true, true), NodeChange{Node: "ilm2.example.com"}, true},
		{"drain one of three while another is down", members(true, true, false), NodeChange{Node: "ilm2.example.com"}, false},
		{"drain one of three while another is drained", members(true, true, true), NodeChange{Node: "ilm2.example.com", Out: []string{"ilm3.example.com"}}, false},
		{"drain the one that is down", members(true, true, false), NodeChange{Node: "ilm3.example.com"}, true},
		{"drain one of two", members(true, true), NodeChange{Node: "ilm2.example.com"}, false},
		{"reboot the only node", members(true), NodeChange{Node: "ilm.example.com"}, false},
		{"worker while all are healthy", members(true, true, true), NodeChange{Node: "ilm4.example.com"}, true},
		{"worker while the majority is lost", members(true, false, false), NodeChange{Node: "ilm4.example.com"}, false},
		{"remove one of three", members(true, true, true), NodeChange{Node: "ilm3.example.com", Leaves: true}, true},
		{"remove one of three while another is down", members(true, true, false), NodeChange{Node: "ilm2.example.com", Leaves: true}, false},
		{"remove one of two", members(true, true), NodeChange{Node: "ilm2.example.com", Leaves: true}, true},
		{"remove the last", members(true), NodeChange{Node: "ilm.example.com", Leaves: true}, false},
		{"replace a dead one of three", members(true, true, false), NodeChange{Node: "ilm3.example.com", Leaves: true}, true},
		{"replace a dead one of three while another is drained", members(true, true, false), NodeChange{Node: "ilm3.example.com", Leaves: true, Out: []string{"ilm2.example.com"}}, false},
		{"replace a dead one of two", members(true, false), NodeChange{Node: "ilm2.example.com", Leaves: true}, false},
		{"learners do not vote", learner, NodeChange{Node: "ilm2.example.com"}, false},
		{"no members", nil, NodeChange{Node: "ilm.example.com"}, false},
		{"remove the last managed voter beside an unrecorded one", members(true, true), NodeChange{Node: "ilm.example.com", Leaves: true, Voting: []string{"ilm.example.com"}}, false},
		{"remove an unrecorded voter", members(true, true, false), NodeChange{Node: "ilm3", Leaves: true}, true},
	} {
		if tc.change.Voting == nil {
			tc.change.Voting = []string{"ilm.example.com", "ilm2.example.com", "ilm3.example.com"}
		}
		err := Majority(tc.members, tc.change)
		if tc.ok && err != nil {
			t.Errorf("%s: refused: %v", tc.name, err)
		}
		if !tc.ok && Reason(err) != ReasonMajority {
			t.Errorf("%s: %v, want %s", tc.name, err, ReasonMajority)
		}
	}
}

func TestMemberOf(t *testing.T) {
	ms := []talos.EtcdMember{{ID: 1, HostName: "ilm"}, {ID: 2, HostName: "ilm2.example.com"}}
	for _, tc := range []struct {
		host string
		want uint64
	}{
		{"ilm.example.com", 1}, {"ilm", 1}, {"ilm2.example.com", 2}, {"ilm3.example.com", 0},
	} {
		got := MemberOf(ms, tc.host)
		if (got == nil) != (tc.want == 0) || (got != nil && got.ID != tc.want) {
			t.Errorf("MemberOf(%q) = %+v, want member %d", tc.host, got, tc.want)
		}
	}
}
