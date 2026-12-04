package cluster

import (
	"fmt"
	"slices"

	"github.com/OmniTrustILM/appliance-ng/internal/talos"
)

// ReasonMajority is a change that would leave fewer healthy voting etcd members than a majority of them.
const ReasonMajority = "majorityAtRisk"

// NodeChange is a node taken out of service by an action, for a while or for good.
type NodeChange struct {
	// Node is the host name of the node.
	Node string
	// Leaves marks a change that removes the node's etcd member: a removal or a replacement.
	Leaves bool
	// Out are the host names of the other nodes out of service, drained for maintenance; their members count as down.
	Out []string
	// Voting are the host names of the voting nodes of the spec; a member of none, which the cluster does not manage,
	// counts as down.
	Voting []string
}

// managed reports whether member is the etcd member of a voting node of the spec.
func (c NodeChange) managed(member string) bool {
	return slices.ContainsFunc(c.Voting, func(host string) bool { return sameHost(member, host) })
}

// stays reports whether member stays in service through the change.
func (c NodeChange) stays(member string) bool {
	return !sameHost(member, c.Node) && !slices.ContainsFunc(c.Out, func(out string) bool { return sameHost(member, out) })
}

// Majority refuses change unless the voting etcd members, learners aside, have a healthy majority now and keep one
// with the node and the nodes out of service down, among the members left once a leaving node's member is removed.
// Only the members of the spec's voting nodes count as healthy.
func Majority(members []talos.EtcdMember, change NodeChange) error {
	voters, healthy, healthyAfter, leaving := 0, 0, 0, 0
	for _, m := range members {
		if m.Learner {
			continue
		}
		voters++
		if change.Leaves && sameHost(m.HostName, change.Node) {
			leaving++
		}
		if !m.Healthy || !change.managed(m.HostName) {
			continue
		}
		healthy++
		if change.stays(m.HostName) {
			healthyAfter++
		}
	}
	after := voters - leaving
	if voters == 0 || healthy < quorum(voters) || healthyAfter < quorum(after) {
		return &Error{Reason: ReasonMajority, Node: change.Node, err: fmt.Errorf(
			"%d of %d voting members healthy, %d of %d after the change", healthy, voters, healthyAfter, after)}
	}
	return nil
}

// quorum is the majority of voters.
func quorum(voters int) int {
	return voters/2 + 1
}

// sameHost reports whether member, an etcd member's name as Talos gives it, is the node with host name host.
func sameHost(member, host string) bool {
	return member == host || member == firstLabel(host)
}
