package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"regexp"
	"slices"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"

	"github.com/OmniTrustILM/appliance-ng/api/v1alpha1"
	"github.com/OmniTrustILM/appliance-ng/internal/api/setupapi"
	"github.com/OmniTrustILM/appliance-ng/internal/cluster"
	"github.com/OmniTrustILM/appliance-ng/internal/nodeconfig"
)

// AddressChanger changes the cluster address in the background.
type AddressChanger interface {
	// Start sets the cluster address to address, started by user; it refuses with a *cluster.Error.
	Start(ctx context.Context, address v1alpha1.ClusterAddress, user string) error
}

// externalName is a DNS name of at least two labels, as the Appliance takes it.
var externalName = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?(\.[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?)+$`)

// addressRefusals are the answers to the refusals of an address change.
var addressRefusals = map[string]struct {
	conflict      bool
	code, message string
}{
	cluster.ReasonNotBootstrapped:  {true, "not_bootstrapped", "The cluster address can be set once setup is complete."},
	cluster.ReasonBusy:             {true, "busy", msgBusy},
	cluster.ReasonAddressChanging:  {true, "address_changing", msgAddressChanging},
	cluster.ReasonJoining:          {true, "joining", msgJoining},
	cluster.ReasonActing:           {true, "node_action", msgActing},
	cluster.ReasonAddressTaken:     {false, "address_taken", "The address is a node's own address; choose a free one."},
	cluster.ReasonNotInSegment:     {false, "not_in_segment", "Choose a free address in the network of the voting nodes."},
	cluster.ReasonNoConsoleAddress: {false, "no_console_address", "Enter the console address, a second free address in the network of the voting nodes."},
	cluster.ReasonClusterUnhealthy: {true, "cluster_unhealthy", "The cluster address can be changed while every voting node is ready and its etcd member healthy."},
}

// GetClusterAddress returns the cluster address, the nodes that announce a virtual one and its console address, and
// the latest change.
func (s *Server) GetClusterAddress(ctx context.Context, _ GetClusterAddressRequestObject) (GetClusterAddressResponseObject, error) {
	a, err := s.appliance(ctx)
	if apierrors.IsNotFound(err) {
		return GetClusterAddress200JSONResponse{}, nil
	}
	if err != nil {
		return nil, err
	}
	out := ClusterAddressState{Address: clusterAddress(a.Spec.Cluster.Address)}
	if st := a.Status.Cluster; st != nil {
		out.Holder, out.ConsoleHolder = optional(st.AddressHolder), optional(st.ConsoleAddressHolder)
		out.Change = addressChange(st.AddressChange)
	}
	return GetClusterAddress200JSONResponse(out), nil
}

// addressChange is ch as the API shows it, nil without one.
func addressChange(ch *v1alpha1.AddressChange) *ClusterAddressChange {
	if ch == nil {
		return nil
	}
	out := &ClusterAddressChange{
		Address: *clusterAddress(ch.Address), Step: ClusterAddressChangeStep(ch.Step), StartedAt: ch.StartedAt.Time,
		StartedBy: optional(ch.StartedBy),
	}
	if ch.Failure != "" {
		failure := ClusterAddressChangeFailure(ch.Failure)
		out.Failure = &failure
	}
	return out
}

// GetCluster returns the cluster address, the nodes of the spec with what the leader observed of them, the shared
// roles, the latest addition of nodes, ClusterHealthy and whether the recovery kit should be issued again.
func (s *Server) GetCluster(ctx context.Context, _ GetClusterRequestObject) (GetClusterResponseObject, error) {
	a, err := s.appliance(ctx)
	if err != nil {
		return nil, err
	}
	st := a.Status.Cluster
	if st == nil {
		st = &v1alpha1.ClusterStatus{}
	}
	out := ClusterState{
		Address: clusterAddress(a.Spec.Cluster.Address), Holder: optional(st.AddressHolder),
		ConsoleHolder: optional(st.ConsoleAddressHolder), AddressChange: addressChange(st.AddressChange),
		Leader: optional(st.Leader), DatabasePrimary: optional(st.DatabasePrimary), Join: nodeJoin(st.Join), Action: nodeAction(st.Action),
		Replacing: optional(st.Replacing), Release: optional(a.Status.Versions.Appliance), Nodes: make([]ClusterNodeState, 0, len(a.Spec.Cluster.Nodes)),
	}
	for _, entry := range a.Spec.Cluster.Nodes {
		out.Nodes = append(out.Nodes, clusterNodeState(entry, st))
	}
	if c := meta.FindStatusCondition(a.Status.Conditions, v1alpha1.ConditionClusterHealthy); c != nil {
		health := condition(*c)
		out.Health = &health
	}
	// Without the kit the rest of the cluster still helps.
	kit, err := s.recoveryKitInfo(ctx, a.Status.RecoveryKit)
	if err != nil {
		s.deps.Log.Warn("recovery kit not read for the cluster", "error", err)
	} else {
		out.KitReissueRecommended = kit.ReissueRecommended
	}
	return GetCluster200JSONResponse(out), nil
}

// clusterNodeState is the node of entry as the API shows it, with what st records of it.
func clusterNodeState(entry v1alpha1.ClusterNode, st *v1alpha1.ClusterStatus) ClusterNodeState {
	out := ClusterNodeState{HostName: entry.HostName, Role: ClusterNodeStateRoleWorker, Tags: entry.Tags}
	if entry.Voting() {
		out.Role = ClusterNodeStateRoleVoting
	}
	if out.Tags == nil {
		out.Tags = []string{}
	}
	if entry.Maintenance {
		out.Maintenance = &entry.Maintenance
	}
	i := slices.IndexFunc(st.Nodes, func(n v1alpha1.NodeStatus) bool { return n.HostName == entry.HostName })
	if i < 0 {
		return out
	}
	n := st.Nodes[i]
	out.Address, out.Ready, out.EtcdHealthy = optional(n.Address), n.Ready, n.EtcdHealthy
	out.Talos, out.Kubernetes = optional(n.Talos), optional(n.Kubernetes)
	out.CopyBehind, out.ConfigPending = n.CopyBehind, n.ConfigPending
	out.SecureBoot = optional(n.SecureBoot)
	out.Encryption = optional(n.Encryption)
	out.SigningKeyFingerprint, out.PcrKeyFingerprint = optional(n.SigningKeyFingerprint), optional(n.PCRKeyFingerprint)
	if n.CPUs > 0 {
		cpus := int(n.CPUs)
		out.Cpus = &cpus
	}
	if n.MemoryBytes > 0 {
		out.MemoryBytes = &n.MemoryBytes
	}
	if v := n.DataVolume; v != nil {
		out.DataVolume = &DataVolume{SizeBytes: v.SizeBytes, FreeBytes: v.FreeBytes, LowSpace: v.LowSpace}
	}
	return out
}

// nodeJoin is j as the API shows it, without the confirmed fingerprints; nil without one.
func nodeJoin(j *v1alpha1.NodeJoin) *NodeJoin {
	if j == nil {
		return nil
	}
	out := &NodeJoin{StartedAt: j.StartedAt.Time, StartedBy: optional(j.StartedBy), Nodes: make([]JoiningNode, 0, len(j.Nodes))}
	for _, n := range j.Nodes {
		jn := JoiningNode{HostName: n.HostName, SetupAddress: n.SetupAddress, Address: optional(n.Address), Failure: optional(n.Failure)}
		if n.Role != "" {
			role := JoiningNodeRole(n.Role)
			jn.Role = &role
		}
		if n.Step != "" {
			step := JoiningNodeStep(n.Step)
			jn.Step = &step
		}
		out.Nodes = append(out.Nodes, jn)
	}
	return out
}

// clusterAddress is c as the API shows it, nil when neither kind is set.
func clusterAddress(c v1alpha1.ClusterAddress) *ClusterAddress {
	if c.Host() == "" {
		return nil
	}
	return &ClusterAddress{
		Virtual: optional(c.Virtual), Console: optional(c.Console), External: optional(c.External), ExternalAddress: optional(c.ExternalAddress),
	}
}

// PutClusterAddress starts the change of the cluster address.
func (s *Server) PutClusterAddress(ctx context.Context, req PutClusterAddressRequestObject) (PutClusterAddressResponseObject, error) {
	if req.Body == nil {
		return PutClusterAddress400JSONResponse{BadRequestJSONResponse: badRequestField("virtual", "Enter a virtual address or an external name.")}, nil
	}
	address, ferr := parseClusterAddress(*req.Body)
	if ferr != nil {
		return PutClusterAddress400JSONResponse{BadRequestJSONResponse: badRequestField(ferr.field, ferr.message)}, nil
	}
	if s.deps.Address == nil {
		return PutClusterAddress503JSONResponse{ServiceUnavailableJSONResponse: ServiceUnavailableJSONResponse{Code: codeUnavailable, Message: messageUnavailable}}, nil
	}
	recordPaths(ctx, []string{"spec.cluster.address"})
	err := s.deps.Address.Start(ctx, address, requestFrom(ctx).user)
	if answer := addressRefusal(err); answer != nil {
		return answer, nil
	}
	if err != nil {
		return nil, err
	}
	s.deps.Log.Info("cluster address change requested", "virtual", address.Virtual, "console", address.Console, "external", address.External)
	return PutClusterAddress202Response{}, nil
}

// addressRefusal is the answer to err, a refusal of an address change; nil for another error.
func addressRefusal(err error) PutClusterAddressResponseObject {
	var refused *cluster.Error
	if !errors.As(err, &refused) {
		return nil
	}
	r, ok := addressRefusals[refused.Reason]
	if !ok {
		return nil
	}
	if refused.Node != "" {
		r.message = "Node " + refused.Node + ": " + r.message
	}
	if r.conflict {
		return PutClusterAddress409JSONResponse{ConflictJSONResponse: ConflictJSONResponse{Code: r.code, Message: r.message}}
	}
	field := "virtual"
	if refused.Console {
		field = "console"
	}
	return PutClusterAddress400JSONResponse{BadRequestJSONResponse: BadRequestJSONResponse{Code: r.code, Message: r.message, Field: &field}}
}

// parseClusterAddress validates body: a virtual IPv4 address with a console address, or an external DNS name with an
// optional IPv4 address the nodes resolve it to.
func parseClusterAddress(body ClusterAddress) (v1alpha1.ClusterAddress, *fieldError) {
	out := v1alpha1.ClusterAddress{
		Virtual:         strings.TrimSpace(deref(body.Virtual)),
		Console:         strings.TrimSpace(deref(body.Console)),
		External:        nodeconfig.ASCIILower(strings.TrimSpace(deref(body.External))),
		ExternalAddress: strings.TrimSpace(deref(body.ExternalAddress)),
	}
	switch {
	case (out.Virtual == "") == (out.External == ""):
		return out, &fieldError{"virtual", "Enter a virtual address or an external name."}
	case out.Virtual != "" && !globalIPv4(out.Virtual):
		return out, &fieldError{"virtual", "Enter the virtual address as an IPv4 address."}
	case out.External != "" && (len(out.External) > 253 || !externalName.MatchString(out.External)):
		return out, &fieldError{"external", "Enter the external name as a DNS name such as cluster.example.com."}
	case out.External != "" && isIPAddress(out.External):
		return out, &fieldError{"external", "Enter the external name as a DNS name such as cluster.example.com, not an IP address."}
	case out.ExternalAddress != "" && out.External == "":
		return out, &fieldError{"externalAddress", "An address goes with an external name only."}
	case out.ExternalAddress != "" && !globalIPv4(out.ExternalAddress):
		return out, &fieldError{"externalAddress", "Enter the address of the external name as an IPv4 address."}
	}
	return out, checkConsoleAddress(out)
}

// checkConsoleAddress refuses a virtual address without a console address, an invalid one, one equal to the virtual
// address and one with an external name.
func checkConsoleAddress(a v1alpha1.ClusterAddress) *fieldError {
	switch {
	case a.External != "" && a.Console != "":
		return &fieldError{"console", "A console address goes with a virtual address only."}
	case a.Virtual != "" && a.Console == "":
		return &fieldError{"console", "Enter the console address, a second free address in the network of the voting nodes."}
	case a.Console != "" && !globalIPv4(a.Console):
		return &fieldError{"console", "Enter the console address as an IPv4 address."}
	case a.Console != "" && a.Console == a.Virtual:
		return &fieldError{"console", "Choose a console address other than the virtual address."}
	}
	return nil
}

// globalIPv4 reports whether s is a global unicast IPv4 address.
func globalIPv4(s string) bool {
	addr, err := netip.ParseAddr(s)
	return err == nil && addr.Is4() && addr.IsGlobalUnicast()
}

// isIPAddress reports whether s is an IP address.
func isIPAddress(s string) bool {
	_, err := netip.ParseAddr(s)
	return err == nil
}

// Write timeouts of a fingerprint read and a probe, two requests to the node, and of an addition, which reaches
// every new node.
const (
	probeWriteTimeout = time.Minute + answerMargin
	joinWriteTimeout  = 5*time.Minute + answerMargin
)

// NodeJoiner adds nodes to the cluster in the background.
type NodeJoiner interface {
	// Fingerprint returns the fingerprint the first-boot service at address presents, sending no setup code; it
	// refuses with a *cluster.Error.
	Fingerprint(ctx context.Context, address string) (string, error)
	// Probe signs in at the first-boot service at address with code, pinned to the confirmed fingerprint; it refuses
	// with a *cluster.Error.
	Probe(ctx context.Context, address, code, fingerprint string) (cluster.Probe, error)
	// Start adds nodes, started by user; it refuses with a *cluster.Error.
	Start(ctx context.Context, nodes []cluster.NewNode, user string) error
}

// Messages for a node's setup address and certificate fingerprint, shared by the join endpoints and the node validation.
const (
	msgSetupAddressHint = "Enter the setup address the node's console shows."
	msgFingerprintHint  = "Confirm the node's certificate fingerprint."
)

// joinRefusals are the answers to the refusals of a probe or an addition of nodes.
var joinRefusals = map[string]struct {
	conflict      bool
	code, message string
}{
	cluster.ReasonNotBootstrapped:        {true, "not_bootstrapped", "Nodes can be added once setup is complete."},
	cluster.ReasonBusy:                   {true, "busy", msgBusy},
	cluster.ReasonAddressChanging:        {true, "address_changing", msgAddressChanging},
	cluster.ReasonNoClusterAddress:       {true, "no_cluster_address", "Set the cluster address before adding nodes."},
	cluster.ReasonJoining:                {true, "joining", msgJoining},
	cluster.ReasonActing:                 {true, "node_action", msgActing},
	cluster.ReasonTooManyNodes:           {true, "too_many_nodes", "A cluster has at most 7 nodes."},
	cluster.ReasonClusterUnhealthy:       {true, "cluster_unhealthy", "Nodes can be added while every voting node is ready and every etcd member is a healthy voting node of the cluster."},
	cluster.ReasonInvalidCode:            {false, "invalid_code", "The setup code is not valid; take it from the node's console."},
	cluster.ReasonFingerprintUnconfirmed: {false, "fingerprint_unconfirmed", msgFingerprintHint},
	cluster.ReasonFingerprintChanged:     {true, "fingerprint_changed", "The node presents another certificate than the confirmed one; check its console and probe it again."},
	cluster.ReasonNodeTooOld:             {true, "node_too_old", "The appliance cannot join a cluster; boot it from an appliance image of the cluster's release."},
	cluster.ReasonNodeNotFresh:           {true, "node_not_fresh", "The node is not waiting in setup; reset or reinstall it, then try again."},
	cluster.ReasonNodeBusy:               {true, "node_busy", "The node's setup is open elsewhere; close it there or wait until its session ends."},
	cluster.ReasonNodeUnreachable:        {true, "unreachable", "The node does not answer at its setup address."},
	cluster.ReasonReleaseMismatch:        {true, "release_mismatch", "The node runs another release; boot it from the ISO of the cluster's release."},
	cluster.ReasonArchMismatch:           {true, "arch_mismatch", "The node runs on another CPU architecture than the cluster; add a node of the cluster's architecture."},
	cluster.ReasonAddressTaken:           {false, "address_taken", "The address is in use; choose a free one."},
	cluster.ReasonHostNameTaken:          {false, "host_name_taken", "A node of the cluster has this name; choose another one."},
}

// joinRefusal returns the answer to err, a refusal of a probe or an addition of nodes, naming its node; ok is false
// for another error.
func joinRefusal(err error, field string) (conflict bool, out Error, ok bool) {
	var refused *cluster.Error
	if !errors.As(err, &refused) {
		return false, Error{}, false
	}
	r, known := joinRefusals[refused.Reason]
	if !known {
		return false, Error{}, false
	}
	out = Error{Code: r.code, Message: r.message}
	if refused.Release != "" {
		out.Message = "The node runs another release; boot it from the ISO of release " + refused.Release + "."
	}
	if refused.Arch != "" {
		out.Message = "The node runs on another CPU architecture than the cluster; add a node of architecture " + refused.Arch + "."
	}
	if refused.Node != "" {
		out.Message = "Node " + refused.Node + ": " + out.Message
	}
	if !r.conflict {
		out.Field = &field
	}
	return r.conflict, out, true
}

// PostClusterNodesFingerprint reaches a fresh appliance and returns the fingerprint of the certificate it presents.
func (s *Server) PostClusterNodesFingerprint(ctx context.Context, req PostClusterNodesFingerprintRequestObject) (PostClusterNodesFingerprintResponseObject, error) {
	if req.Body == nil || !setupAddress(req.Body.Address) {
		return PostClusterNodesFingerprint400JSONResponse{BadRequestJSONResponse: badRequestField("address", msgSetupAddressHint)}, nil
	}
	if s.deps.Joins == nil {
		return PostClusterNodesFingerprint503JSONResponse{ServiceUnavailableJSONResponse: ServiceUnavailableJSONResponse{Code: codeUnavailable, Message: messageUnavailable}}, nil
	}
	fingerprint, err := s.deps.Joins.Fingerprint(ctx, strings.TrimSpace(req.Body.Address))
	if conflict, refusal, ok := joinRefusal(err, "address"); ok {
		if conflict {
			return PostClusterNodesFingerprint409JSONResponse{ConflictJSONResponse: ConflictJSONResponse(refusal)}, nil
		}
		return PostClusterNodesFingerprint400JSONResponse{BadRequestJSONResponse: BadRequestJSONResponse(refusal)}, nil
	}
	if err != nil {
		return nil, err
	}
	return PostClusterNodesFingerprint200JSONResponse{Fingerprint: fingerprint}, nil
}

// PostClusterNodesProbe signs in at a fresh appliance pinned to its confirmed fingerprint and returns what it reports.
func (s *Server) PostClusterNodesProbe(ctx context.Context, req PostClusterNodesProbeRequestObject) (PostClusterNodesProbeResponseObject, error) {
	if req.Body == nil || !setupAddress(req.Body.Address) {
		return PostClusterNodesProbe400JSONResponse{BadRequestJSONResponse: badRequestField("address", msgSetupAddressHint)}, nil
	}
	code := strings.TrimSpace(deref(req.Body.Code))
	if code == "" {
		return PostClusterNodesProbe400JSONResponse{BadRequestJSONResponse: badRequestField("code", "Enter the setup code the node's console shows.")}, nil
	}
	fingerprint := strings.TrimSpace(req.Body.Fingerprint)
	if fingerprint == "" {
		return PostClusterNodesProbe400JSONResponse{BadRequestJSONResponse: badRequestField("fingerprint", msgFingerprintHint)}, nil
	}
	if s.deps.Joins == nil {
		return PostClusterNodesProbe503JSONResponse{ServiceUnavailableJSONResponse: ServiceUnavailableJSONResponse{Code: codeUnavailable, Message: messageUnavailable}}, nil
	}
	p, err := s.deps.Joins.Probe(ctx, strings.TrimSpace(req.Body.Address), code, fingerprint)
	if conflict, refusal, ok := joinRefusal(err, "code"); ok {
		if conflict {
			return PostClusterNodesProbe409JSONResponse{ConflictJSONResponse: ConflictJSONResponse(refusal)}, nil
		}
		return PostClusterNodesProbe400JSONResponse{BadRequestJSONResponse: BadRequestJSONResponse(refusal)}, nil
	}
	if err != nil {
		return nil, err
	}
	return PostClusterNodesProbe200JSONResponse{Fingerprint: p.Fingerprint, Info: joinInfo(p.Info)}, nil
}

// joinInfo is info as the API shows it.
func joinInfo(info setupapi.JoinInfo) JoinInfo {
	out := JoinInfo{
		Release: info.Release, Arch: info.Arch, Installed: info.Installed, EncryptsVolumes: info.EncryptsVolumes, Cpus: info.Cpus, MemoryBytes: info.MemoryBytes, Link: info.Link,
		PcrKeyFingerprint: info.PcrKeyFingerprint, Network: DhcpSettings(info.Network), Disks: make([]JoinDisk, 0, len(info.Disks)),
	}
	for _, d := range info.Disks {
		out.Disks = append(out.Disks, JoinDisk(d))
	}
	return out
}

// PostClusterNodes starts the addition of nodes.
func (s *Server) PostClusterNodes(ctx context.Context, req PostClusterNodesRequestObject) (PostClusterNodesResponseObject, error) {
	if req.Body == nil || len(req.Body.Nodes) == 0 {
		return PostClusterNodes400JSONResponse{BadRequestJSONResponse: badRequestField("nodes", "Add at least one node.")}, nil
	}
	nodes := make([]cluster.NewNode, 0, len(req.Body.Nodes))
	for i, n := range req.Body.Nodes {
		node, ferr := parseNewNode(n)
		if ferr != nil {
			return PostClusterNodes400JSONResponse{BadRequestJSONResponse: badRequestField(fmt.Sprintf("nodes[%d].%s", i, ferr.field), ferr.message)}, nil
		}
		nodes = append(nodes, node)
	}
	if s.deps.Joins == nil {
		return PostClusterNodes503JSONResponse{ServiceUnavailableJSONResponse: ServiceUnavailableJSONResponse{Code: codeUnavailable, Message: messageUnavailable}}, nil
	}
	recordPaths(ctx, []string{specClusterNodes})
	err := s.deps.Joins.Start(ctx, nodes, requestFrom(ctx).user)
	if conflict, refusal, ok := joinRefusal(err, "nodes"); ok {
		if conflict {
			return PostClusterNodes409JSONResponse{ConflictJSONResponse: ConflictJSONResponse(refusal)}, nil
		}
		return PostClusterNodes400JSONResponse{BadRequestJSONResponse: BadRequestJSONResponse(refusal)}, nil
	}
	if err != nil {
		return nil, err
	}
	s.deps.Log.Info("nodes added", "nodes", len(nodes))
	return PostClusterNodes202Response{}, nil
}

// nodeTag is a tag as the Appliance takes it.
var nodeTag = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,29}[a-z0-9])?$`)

// maxNodeTags is the most tags a node has.
const maxNodeTags = 8

// parseNewNode validates n: its setup address, code and confirmed fingerprint, a fully qualified host name, a
// static IPv4 address with a gateway in its subnet, and its tags.
func parseNewNode(n NodeAdd) (cluster.NewNode, *fieldError) {
	out := cluster.NewNode{
		SetupAddress: strings.TrimSpace(n.Address), Code: strings.TrimSpace(deref(n.Code)),
		Fingerprint: strings.TrimSpace(n.Fingerprint), HostName: nodeconfig.ASCIILower(strings.TrimSpace(n.HostName)),
		Address: strings.TrimSpace(deref(n.StaticAddress)), Gateway: strings.TrimSpace(deref(n.Gateway)),
	}
	if n.Tags != nil {
		out.Tags = *n.Tags
	}
	switch {
	case !setupAddress(out.SetupAddress):
		return out, &fieldError{"address", msgSetupAddressHint}
	case out.Code == "":
		return out, &fieldError{"code", "Enter the setup code the node's console shows."}
	case out.Fingerprint == "":
		return out, &fieldError{"fingerprint", msgFingerprintHint}
	case len(out.HostName) > 253 || !externalName.MatchString(out.HostName):
		return out, &fieldError{"hostName", "Enter a fully qualified host name such as ilm2.example.com."}
	case invalidTags(out.Tags):
		return out, &fieldError{"tags", msgInvalidTags}
	}
	return out, parseStaticAddress(out.Address, out.Gateway)
}

// parseStaticAddress validates a static IPv4 address in CIDR notation with a gateway in its subnet; empty is DHCP,
// which takes no gateway.
func parseStaticAddress(address, gateway string) *fieldError {
	if address == "" {
		if gateway != "" {
			return &fieldError{"gateway", "A gateway goes with a static address only."}
		}
		return nil
	}
	prefix, err := netip.ParsePrefix(address)
	if err != nil || !prefix.Addr().Is4() || !prefix.Addr().IsGlobalUnicast() || prefix.Bits() < 8 || prefix.Bits() > 30 {
		return &fieldError{"staticAddress", "Enter the static address in CIDR notation, such as 192.0.2.12/24."}
	}
	if _, problem := nodeconfig.ParseGateway(prefix, gateway); problem != "" {
		return &fieldError{"gateway", problem}
	}
	return nil
}

// setupAddress reports whether s is an IPv4 address, as a node's console shows its setup address.
func setupAddress(s string) bool {
	addr, err := netip.ParseAddr(strings.TrimSpace(s))
	return err == nil && addr.Is4() && !addr.IsUnspecified()
}

// msgActing answers a request refused while a node action runs.
const msgActing = "A node action is running; wait until it ends."

// The answers to a long operation that holds the admission.
const (
	msgBusy            = "Another operation is running; try again once it ends."
	msgAddressChanging = "The cluster address is being changed; wait until the change ends."
	msgJoining         = "Nodes are being added; wait until they joined."
)

// NodeActor runs the actions on nodes and on the whole cluster in the background.
type NodeActor interface {
	// Start runs action on the node with host name node, "" for the whole cluster, started by user; it refuses with a
	// *cluster.Error.
	Start(ctx context.Context, action, node, user string) error
}

// msgStrayUp answers the removal of a running node that is not in the cluster, which goes without reaching it.
const msgStrayUp = "The node is running, and a node that is not in the cluster is removed without reaching it; shut it down first."

// actionRefusals are the answers to the refusals of a node action.
var actionRefusals = map[string]struct {
	status        int
	code, message string
}{
	cluster.ReasonNotBootstrapped: {http.StatusConflict, "not_bootstrapped", "Nodes can be acted on once setup is complete."},
	cluster.ReasonBusy:            {http.StatusConflict, "busy", msgBusy},
	cluster.ReasonAddressChanging: {http.StatusConflict, "address_changing", msgAddressChanging},
	cluster.ReasonJoining:         {http.StatusConflict, "joining", msgJoining},
	cluster.ReasonActing:          {http.StatusConflict, "node_action", msgActing},
	cluster.ReasonMajority: {http.StatusConflict, "majority_at_risk",
		"The cluster would be left with fewer healthy voting nodes than its majority; bring the other voting nodes back into service first."},
	cluster.ReasonDatabaseOnNode: {http.StatusConflict, "database_on_node",
		"The node holds the only database instance, which cannot move off it; remove the other node instead, or, if the node is lost, restore a backup onto a fresh appliance."},
	cluster.ReasonCBOMStoreOnNode: {http.StatusConflict, "cbom_store_on_node",
		"The node holds the volume of the appliance's CBOM store, which would be lost with it and which the appliance cannot move; take a backup and switch the CBOM repository to external storage first."},
	cluster.ReasonHsmKeyDataOnNode: {http.StatusConflict, "hsm_key_data_on_node",
		"The node holds the key data of an nShield HSM profile, which backups do not include and which would be lost with it; to go on, remove the nShield profile first, giving up its key data."},
	cluster.ReasonNodeUp: {http.StatusConflict, "node_up", "The node is running; remove it instead of replacing it."},
	cluster.ReasonReplacing: {http.StatusConflict, "replacement_pending",
		"The voting node was replaced and its replacement has not joined; add the replacement before any other action on the nodes."},
	cluster.ReasonUnknownNode: {http.StatusNotFound, "unknown_node", "The cluster has no such node."},
	// The nodes cannot be read without the Talos API.
	cluster.ReasonTalosUnavailable: {http.StatusServiceUnavailable, codeUnavailable, messageUnavailable},
}

// startAction starts action on node and returns the status of the answer, with the error to answer a refusal with.
func (s *Server) startAction(ctx context.Context, action, node string) (int, Error, error) {
	if s.deps.Actions == nil {
		return http.StatusServiceUnavailable, Error{Code: codeUnavailable, Message: messageUnavailable}, nil
	}
	details := map[string]string{"action": action}
	if node != "" {
		details["node"] = node
	}
	recordDetails(ctx, details)
	err := s.deps.Actions.Start(ctx, action, node, requestFrom(ctx).user)
	var refused *cluster.Error
	if errors.As(err, &refused) {
		if r, ok := actionRefusals[refused.Reason]; ok {
			out := Error{Code: r.code, Message: r.message}
			if refused.Reason == cluster.ReasonNodeUp && action == v1alpha1.NodeActionRemove {
				out.Message = msgStrayUp
			}
			if refused.Node != "" {
				out.Message = "Node " + refused.Node + ": " + out.Message
			}
			return r.status, out, nil
		}
	}
	if err != nil {
		return 0, Error{}, err
	}
	s.deps.Log.Info("node action requested", "action", action, "node", node)
	return http.StatusAccepted, Error{}, nil
}

// PostClusterNodeAction starts an action on a node once the request confirms it.
func (s *Server) PostClusterNodeAction(ctx context.Context, req PostClusterNodeActionRequestObject) (PostClusterNodeActionResponseObject, error) {
	switch {
	case !req.Action.Valid():
		return PostClusterNodeAction400JSONResponse{BadRequestJSONResponse: badRequestField("action", "Choose drain, undrain, reboot, shutdown, remove or replace.")}, nil
	case req.Body == nil || !req.Body.Confirm:
		return PostClusterNodeAction400JSONResponse{BadRequestJSONResponse: badRequestField("confirm", "Confirm the action.")}, nil
	}
	recordPaths(ctx, []string{specClusterNodes})
	status, refusal, err := s.startAction(ctx, string(req.Action), req.Name)
	switch status {
	case http.StatusServiceUnavailable:
		return PostClusterNodeAction503JSONResponse{ServiceUnavailableJSONResponse: ServiceUnavailableJSONResponse(refusal)}, nil
	case http.StatusNotFound:
		return PostClusterNodeAction404JSONResponse{NotFoundJSONResponse: NotFoundJSONResponse(refusal)}, nil
	case http.StatusConflict:
		return PostClusterNodeAction409JSONResponse{ConflictJSONResponse: ConflictJSONResponse(refusal)}, nil
	}
	if err != nil {
		return nil, err
	}
	return PostClusterNodeAction202Response{}, nil
}

// PostClusterShutdown shuts the whole cluster down once the request confirms it.
func (s *Server) PostClusterShutdown(ctx context.Context, req PostClusterShutdownRequestObject) (PostClusterShutdownResponseObject, error) {
	if req.Body == nil || !req.Body.Confirm {
		return PostClusterShutdown400JSONResponse{BadRequestJSONResponse: badRequestField("confirm", "Confirm the shutdown of the cluster.")}, nil
	}
	status, refusal, err := s.startAction(ctx, v1alpha1.NodeActionShutdownCluster, "")
	switch status {
	case http.StatusServiceUnavailable:
		return PostClusterShutdown503JSONResponse{ServiceUnavailableJSONResponse: ServiceUnavailableJSONResponse(refusal)}, nil
	case http.StatusConflict:
		return PostClusterShutdown409JSONResponse{ConflictJSONResponse: ConflictJSONResponse(refusal)}, nil
	}
	if err != nil {
		return nil, err
	}
	return PostClusterShutdown202Response{}, nil
}

// nodeAction is act as the API shows it, without what only the job needs; nil without one.
func nodeAction(act *v1alpha1.NodeAction) *NodeAction {
	if act == nil {
		return nil
	}
	out := &NodeAction{
		Action: NodeActionAction(act.Action), Node: optional(act.Node), Address: optional(act.Address), Gateway: optional(act.Gateway),
		Step: NodeActionStep(act.Step), Failure: optional(act.Failure), StartedAt: act.StartedAt.Time, StartedBy: optional(act.StartedBy),
	}
	if act.Role != "" {
		role := NodeActionRole(act.Role)
		out.Role = &role
	}
	if len(act.Tags) > 0 {
		out.Tags = &act.Tags
	}
	if act.Stray {
		out.Stray = &act.Stray
	}
	return out
}
