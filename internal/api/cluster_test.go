package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/OmniTrustILM/appliance-ng/api/v1alpha1"
	"github.com/OmniTrustILM/appliance-ng/internal/api/setupapi"
	"github.com/OmniTrustILM/appliance-ng/internal/cluster"
)

const pathClusterAddress = "/appliance/api/v1/cluster/address"

// fakeAddresses records the address changes the API starts and refuses them with err.
type fakeAddresses struct {
	err     error
	started []v1alpha1.ClusterAddress
	users   []string
}

func (f *fakeAddresses) Start(_ context.Context, address v1alpha1.ClusterAddress, user string) error {
	if f.err != nil {
		return f.err
	}
	f.started, f.users = append(f.started, address), append(f.users, user)
	return nil
}

func (h *harness) withAddresses() *fakeAddresses {
	f := &fakeAddresses{}
	h.srv.deps.Address = f
	return f
}

func TestPutClusterAddress(t *testing.T) {
	h := newHarness(t)
	s := h.signIn()
	createAppliance(t, v1alpha1.SetupComplete)
	f := h.withAddresses()

	wantStatus(t, h.request(http.MethodPut, pathClusterAddress, ClusterAddress{Virtual: ptr(" 192.0.2.100 "), Console: ptr(" 192.0.2.101 ")}, s), http.StatusAccepted)
	wantStatus(t, h.request(http.MethodPut, pathClusterAddress, ClusterAddress{External: ptr("Cluster.Example.com"), ExternalAddress: ptr("192.0.2.50")}, s), http.StatusAccepted)
	want := []v1alpha1.ClusterAddress{{Virtual: "192.0.2.100", Console: "192.0.2.101"}, {External: "cluster.example.com", ExternalAddress: "192.0.2.50"}}
	if !slices.Equal(f.started, want) || !slices.Equal(f.users, []string{testUser, testUser}) {
		t.Errorf("started %+v by %v, want %+v by %s", f.started, f.users, want, testUser)
	}
	if e := lastEntry(h); e.Action != string(AuditEntryActionClusterAddress) || e.Result != string(Success) || !slices.Equal(e.Paths, []string{"spec.cluster.address"}) {
		t.Errorf("audit entry %+v, want cluster-address success with the address path", e)
	}

	for _, tc := range []struct {
		body  ClusterAddress
		field string
	}{
		{ClusterAddress{}, "virtual"},
		{ClusterAddress{Virtual: ptr("192.0.2.100"), External: ptr("cluster.example.com")}, "virtual"},
		{ClusterAddress{Virtual: ptr("2001:db8::1")}, "virtual"},
		{ClusterAddress{Virtual: ptr("127.0.0.1")}, "virtual"},
		{ClusterAddress{External: ptr("cluster")}, "external"},
		{ClusterAddress{External: ptr("-bad.example.com")}, "external"},
		{ClusterAddress{External: ptr("10.0.2.100")}, "external"},
		{ClusterAddress{Virtual: ptr("192.0.2.100"), ExternalAddress: ptr("192.0.2.50")}, "externalAddress"},
		{ClusterAddress{External: ptr("cluster.example.com"), ExternalAddress: ptr("cluster")}, "externalAddress"},
		{ClusterAddress{Virtual: ptr("192.0.2.100")}, "console"},
		{ClusterAddress{Virtual: ptr("192.0.2.100"), Console: ptr("2001:db8::2")}, "console"},
		{ClusterAddress{Virtual: ptr("192.0.2.100"), Console: ptr("192.0.2.100")}, "console"},
		{ClusterAddress{External: ptr("cluster.example.com"), Console: ptr("192.0.2.101")}, "console"},
	} {
		rec := h.request(http.MethodPut, pathClusterAddress, tc.body, s)
		wantStatus(t, rec, http.StatusBadRequest)
		var e Error
		decode(t, rec, &e)
		if e.Field == nil || *e.Field != tc.field {
			t.Errorf("%+v: refusal %+v, want field %s", tc.body, e, tc.field)
		}
	}
	wantMessage(t, h.request(http.MethodPut, pathClusterAddress, ClusterAddress{External: ptr("10.0.2.100")}, s), http.StatusBadRequest,
		"Enter the external name as a DNS name such as cluster.example.com, not an IP address.")
	if len(f.started) != 2 {
		t.Errorf("invalid requests started changes: %+v", f.started)
	}
}

func TestPutClusterAddressRefusals(t *testing.T) {
	h := newHarness(t)
	s := h.signIn()
	createAppliance(t, v1alpha1.SetupComplete)
	body := ClusterAddress{Virtual: ptr("192.0.2.100"), Console: ptr("192.0.2.101")}
	wantCode(t, h.request(http.MethodPut, pathClusterAddress, body, s), http.StatusServiceUnavailable, codeUnavailable)

	f := h.withAddresses()
	for reason, want := range map[string]struct {
		status int
		code   string
	}{
		cluster.ReasonNotBootstrapped:  {http.StatusConflict, "not_bootstrapped"},
		cluster.ReasonBusy:             {http.StatusConflict, "busy"},
		cluster.ReasonAddressChanging:  {http.StatusConflict, "address_changing"},
		cluster.ReasonJoining:          {http.StatusConflict, "joining"},
		cluster.ReasonActing:           {http.StatusConflict, "node_action"},
		cluster.ReasonAddressTaken:     {http.StatusBadRequest, "address_taken"},
		cluster.ReasonNotInSegment:     {http.StatusBadRequest, "not_in_segment"},
		cluster.ReasonNoConsoleAddress: {http.StatusBadRequest, "no_console_address"},
		cluster.ReasonClusterUnhealthy: {http.StatusConflict, "cluster_unhealthy"},
	} {
		f.err = &cluster.Error{Reason: reason}
		wantCode(t, h.request(http.MethodPut, pathClusterAddress, body, s), want.status, want.code)
		if e := lastEntry(h); e.Action != string(AuditEntryActionClusterAddress) || e.Result != string(Failure) {
			t.Errorf("%s: audit entry %+v, want a failure", reason, e)
		}
	}
	f.err = &cluster.Error{Reason: cluster.ReasonClusterUnhealthy, Node: "ilm2.example.com"}
	var unhealthy Error
	decode(t, h.request(http.MethodPut, pathClusterAddress, body, s), &unhealthy)
	if !strings.HasPrefix(unhealthy.Message, "Node ilm2.example.com: ") {
		t.Errorf("refusal %+v, want it to name the node", unhealthy)
	}
	for console, field := range map[bool]string{false: "virtual", true: "console"} {
		f.err = &cluster.Error{Reason: cluster.ReasonAddressTaken, Console: console}
		rec := h.request(http.MethodPut, pathClusterAddress, body, s)
		var e Error
		decode(t, rec, &e)
		if e.Field == nil || *e.Field != field {
			t.Errorf("refusal %+v of the console address %v, want field %s", e, console, field)
		}
	}
}

func TestGetClusterAddress(t *testing.T) {
	h := newHarness(t)
	s := h.signIn()
	a := createAppliance(t, v1alpha1.SetupComplete)
	var state ClusterAddressState
	rec := h.request(http.MethodGet, pathClusterAddress, nil, s)
	wantStatus(t, rec, http.StatusOK)
	decode(t, rec, &state)
	if state.Address != nil || state.Holder != nil || state.Change != nil {
		t.Errorf("state %+v, want nothing before an address is set", state)
	}

	a.Spec.Cluster.Address.Virtual, a.Spec.Cluster.Address.Console = "192.0.2.100", "192.0.2.101"
	if err := testClient.Update(context.Background(), a); err != nil {
		t.Fatal(err)
	}
	started := metav1.NewTime(h.now)
	setStatus(t, func(st *v1alpha1.ApplianceStatus) {
		st.Cluster = &v1alpha1.ClusterStatus{AddressHolder: "appliance.example.com", ConsoleAddressHolder: "ilm2.example.com", AddressChange: &v1alpha1.AddressChange{
			Address: v1alpha1.ClusterAddress{Virtual: "192.0.2.100"}, Step: v1alpha1.AddressStepReachable,
			Failure: cluster.ReasonUnreachable, StartedAt: started, StartedBy: testUser,
		}}
	})
	rec = h.request(http.MethodGet, pathClusterAddress, nil, s)
	wantStatus(t, rec, http.StatusOK)
	state = ClusterAddressState{}
	decode(t, rec, &state)
	ch := state.Change
	if state.Address == nil || deref(state.Address.Virtual) != "192.0.2.100" || deref(state.Address.Console) != "192.0.2.101" ||
		deref(state.Holder) != "appliance.example.com" || deref(state.ConsoleHolder) != "ilm2.example.com" || ch == nil || ch.Step != ClusterAddressChangeStepReachable || ch.Failure == nil || *ch.Failure != ClusterAddressChangeFailureAddressUnreachable || !ch.StartedAt.Equal(h.now) ||
		deref(ch.StartedBy) != testUser {
		t.Errorf("state %+v, change %+v", state, ch)
	}
}

// addressInUse records a change to the virtual address 192.0.2.100 as done.
func addressInUse(t *testing.T, h *harness) {
	t.Helper()
	setStatus(t, func(st *v1alpha1.ApplianceStatus) {
		st.Cluster = &v1alpha1.ClusterStatus{AddressChange: &v1alpha1.AddressChange{
			Address: v1alpha1.ClusterAddress{Virtual: "192.0.2.100"}, Step: v1alpha1.AddressStepDone, StartedAt: metav1.NewTime(h.now),
		}}
	})
}

func TestKubeconfigUsesClusterAddressOnceInUse(t *testing.T) {
	h := newHarness(t)
	s := h.signIn()
	withKitAccess(t, h)
	addressInUse(t, h)
	rec := h.request(http.MethodPost, pathKubeconfig, KubeconfigRequest{Role: View, Hours: ptr(1)}, s)
	wantStatus(t, rec, http.StatusOK)
	cfg, err := clientcmd.Load(rec.Body.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	if server := cfg.Clusters[cfg.Contexts[cfg.CurrentContext].Cluster].Server; server != "https://192.0.2.100:6443" {
		t.Errorf("server %s, want the cluster address", server)
	}
}

func TestKitReissueRecommendedAfterAddressChange(t *testing.T) {
	h := newHarness(t)
	s := h.signIn()
	withKitAccess(t, h)
	openKit(t, h.request(http.MethodPost, pathRecoveryKit, RecoveryKitRequest{Passphrase: ptr(kitPassphrase)}, s), kitPassphrase)
	st := getAppliance(t).Status.RecoveryKit
	if st.Server != "https://"+certNodeAddress+":6443" || !slices.Equal(st.TalosEndpoints, []string{certNodeAddress}) {
		t.Errorf("kit status records %s and %v, want the node address", st.Server, st.TalosEndpoints)
	}
	if k := kitState(t, h, s); k.ReissueRecommended == nil || *k.ReissueRecommended {
		t.Errorf("kit %+v, want no reissue right after the issue", k)
	}

	addressInUse(t, h)
	if k := kitState(t, h, s); k.ReissueRecommended == nil || !*k.ReissueRecommended {
		t.Errorf("kit %+v, want a reissue once the cluster address is in use", k)
	}
}

const (
	pathClusterNodes = "/appliance/api/v1/cluster/nodes"
	pathNodesProbe   = pathClusterNodes + "/probe"
	pathNodesFp      = pathClusterNodes + "/fingerprint"
	testSetupCode    = "ABCDE-FGHJK"
)

// fakeJoins records the fingerprint reads, probes and additions the API starts and refuses them with err.
type fakeJoins struct {
	err     error
	reached []string
	probed  []string
	started [][]cluster.NewNode
	users   []string
}

func (f *fakeJoins) Fingerprint(_ context.Context, address string) (string, error) {
	if f.err != nil {
		return "", f.err
	}
	f.reached = append(f.reached, address)
	return "AB:CD", nil
}

func (f *fakeJoins) Probe(_ context.Context, address, code, fingerprint string) (cluster.Probe, error) {
	if f.err != nil {
		return cluster.Probe{}, f.err
	}
	f.probed = append(f.probed, address+" "+code+" "+fingerprint)
	id := "ilm-data"
	return cluster.Probe{Fingerprint: "AB:CD", Info: setupapi.JoinInfo{
		Release: "0.2.0", Arch: "arm64", EncryptsVolumes: new(true), Cpus: 4, MemoryBytes: 8 << 30,
		Disks: []setupapi.JoinDisk{{DevPath: "/dev/vdb", Id: &id, SizeBytes: 100, Empty: true, Data: true}},
	}}, nil
}

func (f *fakeJoins) Start(_ context.Context, nodes []cluster.NewNode, user string) error {
	if f.err != nil {
		return f.err
	}
	f.started, f.users = append(f.started, nodes), append(f.users, user)
	return nil
}

func newNodeAdd() NodeAdd {
	return NodeAdd{
		Address: "192.0.2.50", Code: ptr(testSetupCode), Fingerprint: "AB:CD", HostName: "ILM2.example.com",
		StaticAddress: ptr("192.0.2.12/24"), Gateway: ptr("192.0.2.1"), Tags: &[]string{"edge"},
	}
}

func TestPostClusterNodesFingerprint(t *testing.T) {
	h := newHarness(t)
	s := h.signIn()
	createAppliance(t, v1alpha1.SetupComplete)
	body := NodeAddress{Address: " 192.0.2.50 "}
	wantCode(t, h.request(http.MethodPost, pathNodesFp, body, s), http.StatusServiceUnavailable, codeUnavailable)

	f := &fakeJoins{}
	h.srv.deps.Joins = f
	rec := h.request(http.MethodPost, pathNodesFp, body, s)
	wantStatus(t, rec, http.StatusOK)
	var out NodeFingerprint
	decode(t, rec, &out)
	if out.Fingerprint != "AB:CD" || !slices.Equal(f.reached, []string{"192.0.2.50"}) {
		t.Errorf("fingerprint %+v of %v", out, f.reached)
	}
	if e := lastEntry(h); e.Action != string(AuditEntryActionClusterNodeFingerprint) || e.Result != string(Success) {
		t.Errorf("audit entry %+v", e)
	}

	rec = h.request(http.MethodPost, pathNodesFp, NodeAddress{Address: "node.example.com"}, s)
	wantStatus(t, rec, http.StatusBadRequest)
	for reason, want := range map[string]struct {
		status int
		code   string
	}{
		cluster.ReasonNodeNotFresh:    {http.StatusConflict, "node_not_fresh"},
		cluster.ReasonNodeUnreachable: {http.StatusConflict, "unreachable"},
		cluster.ReasonInvalidCode:     {http.StatusBadRequest, "invalid_code"},
	} {
		f.err = &cluster.Error{Reason: reason, Node: "192.0.2.50"}
		wantCode(t, h.request(http.MethodPost, pathNodesFp, body, s), want.status, want.code)
	}
	f.err = errors.New("internal")
	wantStatus(t, h.request(http.MethodPost, pathNodesFp, body, s), http.StatusInternalServerError)
}

func TestPostClusterNodesProbe(t *testing.T) {
	h := newHarness(t)
	s := h.signIn()
	createAppliance(t, v1alpha1.SetupComplete)
	body := NodeProbe{Address: "192.0.2.50", Code: ptr(testSetupCode), Fingerprint: "AB:CD"}
	wantCode(t, h.request(http.MethodPost, pathNodesProbe, body, s), http.StatusServiceUnavailable, codeUnavailable)

	f := &fakeJoins{}
	h.srv.deps.Joins = f
	rec := h.request(http.MethodPost, pathNodesProbe, body, s)
	wantStatus(t, rec, http.StatusOK)
	var out NodeProbeResult
	decode(t, rec, &out)
	if out.Fingerprint != "AB:CD" || out.Info.Release != "0.2.0" || out.Info.Arch != "arm64" || len(out.Info.Disks) != 1 || !out.Info.Disks[0].Data ||
		out.Info.EncryptsVolumes == nil || !*out.Info.EncryptsVolumes {
		t.Errorf("probe %+v", out)
	}
	if !slices.Equal(f.probed, []string{"192.0.2.50 " + testSetupCode + " AB:CD"}) {
		t.Errorf("probed %v", f.probed)
	}
	if e := lastEntry(h); e.Action != string(AuditEntryActionClusterNodeProbe) || e.Result != string(Success) {
		t.Errorf("audit entry %+v", e)
	}

	for _, tc := range []struct {
		body  NodeProbe
		field string
	}{
		{NodeProbe{Address: "node.example.com", Code: ptr(testSetupCode), Fingerprint: "AB:CD"}, "address"},
		{NodeProbe{Address: "192.0.2.50", Fingerprint: "AB:CD"}, "code"},
		{NodeProbe{Address: "192.0.2.50", Code: ptr(testSetupCode)}, "fingerprint"},
	} {
		rec := h.request(http.MethodPost, pathNodesProbe, tc.body, s)
		wantStatus(t, rec, http.StatusBadRequest)
		var e Error
		decode(t, rec, &e)
		if e.Field == nil || *e.Field != tc.field {
			t.Errorf("%+v: refusal %+v, want field %s", tc.body, e, tc.field)
		}
	}

	for reason, want := range map[string]struct {
		status int
		code   string
	}{
		cluster.ReasonInvalidCode:        {http.StatusBadRequest, "invalid_code"},
		cluster.ReasonFingerprintChanged: {http.StatusConflict, "fingerprint_changed"},
		cluster.ReasonNodeTooOld:         {http.StatusConflict, "node_too_old"},
		cluster.ReasonNodeNotFresh:       {http.StatusConflict, "node_not_fresh"},
		cluster.ReasonNodeBusy:           {http.StatusConflict, "node_busy"},
		cluster.ReasonNodeUnreachable:    {http.StatusConflict, "unreachable"},
	} {
		f.err = &cluster.Error{Reason: reason, Node: "192.0.2.50"}
		rec := h.request(http.MethodPost, pathNodesProbe, body, s)
		wantCode(t, rec, want.status, want.code)
	}
	f.err = errors.New("internal")
	wantStatus(t, h.request(http.MethodPost, pathNodesProbe, body, s), http.StatusInternalServerError)
	for _, e := range h.entries() {
		if strings.Contains(fmt.Sprintf("%+v", e), testSetupCode) {
			t.Errorf("the audit log holds the setup code: %+v", e)
		}
	}
}

func TestPostClusterNodes(t *testing.T) {
	h := newHarness(t)
	s := h.signIn()
	createAppliance(t, v1alpha1.SetupComplete)
	body := NodesAdd{Nodes: []NodeAdd{newNodeAdd()}}
	wantCode(t, h.request(http.MethodPost, pathClusterNodes, body, s), http.StatusServiceUnavailable, codeUnavailable)

	f := &fakeJoins{}
	h.srv.deps.Joins = f
	wantStatus(t, h.request(http.MethodPost, pathClusterNodes, body, s), http.StatusAccepted)
	want := cluster.NewNode{
		SetupAddress: "192.0.2.50", Code: testSetupCode, Fingerprint: "AB:CD", HostName: "ilm2.example.com",
		Address: "192.0.2.12/24", Gateway: "192.0.2.1", Tags: []string{"edge"},
	}
	if len(f.started) != 1 || len(f.started[0]) != 1 || !reflect.DeepEqual(f.started[0][0], want) || f.users[0] != testUser {
		t.Errorf("started %+v by %v, want %+v", f.started, f.users, want)
	}
	if e := lastEntry(h); e.Action != string(AuditEntryActionClusterNodeAdd) || e.Result != string(Success) || !slices.Equal(e.Paths, []string{"spec.cluster.nodes"}) {
		t.Errorf("audit entry %+v", e)
	}

	dhcp := newNodeAdd()
	dhcp.StaticAddress, dhcp.Gateway, dhcp.Tags = nil, nil, nil
	wantStatus(t, h.request(http.MethodPost, pathClusterNodes, NodesAdd{Nodes: []NodeAdd{dhcp}}, s), http.StatusAccepted)

	for _, tc := range []struct {
		edit  func(*NodeAdd)
		field string
	}{
		{func(n *NodeAdd) { n.Address = "" }, "nodes[0].address"},
		{func(n *NodeAdd) { n.Code = nil }, "nodes[0].code"},
		{func(n *NodeAdd) { n.Fingerprint = "" }, "nodes[0].fingerprint"},
		{func(n *NodeAdd) { n.HostName = "ilm2" }, "nodes[0].hostName"},
		{func(n *NodeAdd) { n.Tags = &[]string{"Edge"} }, "nodes[0].tags"},
		{func(n *NodeAdd) { n.StaticAddress = ptr("192.0.2.12") }, "nodes[0].staticAddress"},
		{func(n *NodeAdd) { n.Gateway = ptr("198.51.100.1") }, "nodes[0].gateway"},
		{func(n *NodeAdd) { n.StaticAddress = nil }, "nodes[0].gateway"},
	} {
		n := newNodeAdd()
		tc.edit(&n)
		rec := h.request(http.MethodPost, pathClusterNodes, NodesAdd{Nodes: []NodeAdd{n}}, s)
		wantStatus(t, rec, http.StatusBadRequest)
		var e Error
		decode(t, rec, &e)
		if e.Field == nil || *e.Field != tc.field {
			t.Errorf("refusal %+v, want field %s", e, tc.field)
		}
	}
	wantStatus(t, h.request(http.MethodPost, pathClusterNodes, NodesAdd{}, s), http.StatusBadRequest)

	for reason, want := range map[string]struct {
		status int
		code   string
	}{
		cluster.ReasonNotBootstrapped:        {http.StatusConflict, "not_bootstrapped"},
		cluster.ReasonNoClusterAddress:       {http.StatusConflict, "no_cluster_address"},
		cluster.ReasonAddressChanging:        {http.StatusConflict, "address_changing"},
		cluster.ReasonJoining:                {http.StatusConflict, "joining"},
		cluster.ReasonActing:                 {http.StatusConflict, "node_action"},
		cluster.ReasonTooManyNodes:           {http.StatusConflict, "too_many_nodes"},
		cluster.ReasonClusterUnhealthy:       {http.StatusConflict, "cluster_unhealthy"},
		cluster.ReasonFingerprintChanged:     {http.StatusConflict, "fingerprint_changed"},
		cluster.ReasonFingerprintUnconfirmed: {http.StatusBadRequest, "fingerprint_unconfirmed"},
		cluster.ReasonReleaseMismatch:        {http.StatusConflict, "release_mismatch"},
		cluster.ReasonArchMismatch:           {http.StatusConflict, "arch_mismatch"},
		cluster.ReasonAddressTaken:           {http.StatusBadRequest, "address_taken"},
		cluster.ReasonHostNameTaken:          {http.StatusBadRequest, "host_name_taken"},
	} {
		f.err = &cluster.Error{Reason: reason, Node: "ilm2.example.com"}
		rec := h.request(http.MethodPost, pathClusterNodes, body, s)
		wantCode(t, rec, want.status, want.code)
		var e Error
		decode(t, rec, &e)
		if !strings.HasPrefix(e.Message, "Node ilm2.example.com: ") {
			t.Errorf("%s: message %q does not name the node", reason, e.Message)
		}
	}
	f.err = &cluster.Error{Reason: cluster.ReasonReleaseMismatch, Node: "ilm2.example.com", Release: "1.4.0"}
	var e Error
	decode(t, h.request(http.MethodPost, pathClusterNodes, body, s), &e)
	if !strings.Contains(e.Message, "boot it from the ISO of release 1.4.0") {
		t.Errorf("message %q does not name the release to boot", e.Message)
	}
	f.err = &cluster.Error{Reason: cluster.ReasonArchMismatch, Node: "ilm2.example.com", Arch: "arm64"}
	decode(t, h.request(http.MethodPost, pathClusterNodes, body, s), &e)
	if !strings.Contains(e.Message, "arm64") {
		t.Errorf("message %q does not name the cluster's architecture", e.Message)
	}
	f.err = &cluster.Error{Reason: cluster.ReasonJoinTimedOut}
	wantStatus(t, h.request(http.MethodPost, pathClusterNodes, body, s), http.StatusInternalServerError)
}

const pathCluster = "/appliance/api/v1/cluster"

func getCluster(t *testing.T, h *harness, s *session) ClusterState {
	t.Helper()
	rec := h.request(http.MethodGet, pathCluster, nil, s)
	wantStatus(t, rec, http.StatusOK)
	var state ClusterState
	decode(t, rec, &state)
	return state
}

// TestGetCluster returns the nodes of the spec, first node first, with what the status records of them, the shared
// roles, the address, the latest addition of nodes without anything secret, and ClusterHealthy.
func TestGetCluster(t *testing.T) {
	h := newHarness(t)
	s := h.signIn()
	a := createAppliance(t, v1alpha1.SetupComplete)
	if state := getCluster(t, h, s); len(state.Nodes) != 1 || state.Nodes[0].HostName != "appliance.example.com" ||
		state.Nodes[0].Role != ClusterNodeStateRoleVoting || state.Nodes[0].Ready || state.Join != nil || state.Health != nil || state.Address != nil {
		t.Errorf("state %+v, want the first node only, not observed yet", state)
	}

	a.Spec.Cluster.Address.Virtual, a.Spec.Cluster.Address.Console = "192.0.2.100", "192.0.2.101"
	a.Spec.Cluster.Nodes = append(a.Spec.Cluster.Nodes, v1alpha1.ClusterNode{HostName: "ilm2.example.com", Role: v1alpha1.NodeRoleWorker, Tags: []string{"hsm"}})
	if err := testClient.Update(context.Background(), a); err != nil {
		t.Fatal(err)
	}
	started := metav1.NewTime(h.now)
	setStatus(t, func(st *v1alpha1.ApplianceStatus) {
		st.Versions.Appliance = "1.4.0"
		st.Conditions = []metav1.Condition{{
			Type: v1alpha1.ConditionClusterHealthy, Status: metav1.ConditionFalse, Reason: v1alpha1.ReasonCopyBehind,
			Message: "copies behind: ilm2.example.com", LastTransitionTime: started,
		}}
		st.Cluster = &v1alpha1.ClusterStatus{
			AddressHolder: "appliance.example.com", ConsoleAddressHolder: "ilm2.example.com", Leader: "appliance.example.com", DatabasePrimary: "ilm2.example.com",
			Replacing: "ilm4.example.com",
			Nodes: []v1alpha1.NodeStatus{
				{HostName: "appliance.example.com", Ready: true},
				{HostName: "ilm2.example.com", Role: v1alpha1.NodeRoleWorker, Address: "192.0.2.12", Ready: true, Talos: "v1.14.5",
					Kubernetes: "v1.37.1", CPUs: 4, MemoryBytes: 8 << 30, DataVolume: &v1alpha1.VolumeStatus{SizeBytes: 100, FreeBytes: 50},
					Tags: []string{"hsm"}, CopyBehind: true, ConfigPending: true, SecureBoot: "disabled", Encryption: "node-key",
					SigningKeyFingerprint: "AA:BB", PCRKeyFingerprint: "CC:DD"},
				{HostName: "gone.example.com", Ready: true},
			},
			Join: &v1alpha1.NodeJoin{StartedAt: started, StartedBy: testUser, Nodes: []v1alpha1.JoiningNode{{
				HostName: "ilm3.example.com", SetupAddress: "192.0.2.50", Fingerprint: "AA:BB", Address: "192.0.2.13/24",
				Gateway: "192.0.2.1", Role: v1alpha1.NodeRoleVoting, Step: v1alpha1.JoinStepInstall, Failure: cluster.ReasonJoinTimedOut,
			}}},
		}
	})
	state := getCluster(t, h, s)
	if deref(state.Address.Virtual) != "192.0.2.100" || deref(state.Address.Console) != "192.0.2.101" || deref(state.Holder) != "appliance.example.com" ||
		deref(state.ConsoleHolder) != "ilm2.example.com" || deref(state.Leader) != "appliance.example.com" || deref(state.DatabasePrimary) != "ilm2.example.com" {
		t.Errorf("state %+v, want the address and the shared roles", state)
	}
	if got := state.Nodes; len(got) != 2 || got[0].HostName != "appliance.example.com" || got[1].HostName != "ilm2.example.com" {
		t.Fatalf("nodes %+v, want the nodes of the spec in its order", got)
	}
	if first := state.Nodes[0]; !first.Ready || first.PcrKeyFingerprint != nil {
		t.Errorf("first node %+v, want it observed without a PCR key", first)
	}
	n := state.Nodes[1]
	if n.Role != ClusterNodeStateRoleWorker || !n.Ready || n.EtcdHealthy || deref(n.Talos) != "v1.14.5" || deref(n.Kubernetes) != "v1.37.1" ||
		n.Cpus == nil || *n.Cpus != 4 || n.MemoryBytes == nil || *n.MemoryBytes != 8<<30 || n.DataVolume == nil || n.DataVolume.FreeBytes != 50 ||
		!slices.Equal(n.Tags, []string{"hsm"}) || !n.CopyBehind || !n.ConfigPending || deref(n.Address) != "192.0.2.12" ||
		deref(n.SecureBoot) != "disabled" || deref(n.Encryption) != "node-key" || deref(n.SigningKeyFingerprint) != "AA:BB" || deref(n.PcrKeyFingerprint) != "CC:DD" {
		t.Errorf("node %+v", n)
	}
	j := state.Join
	if j == nil || len(j.Nodes) != 1 || deref(j.StartedBy) != testUser || !j.StartedAt.Equal(h.now) {
		t.Fatalf("join %+v", j)
	}
	if jn := j.Nodes[0]; jn.HostName != "ilm3.example.com" || jn.SetupAddress != "192.0.2.50" || deref(jn.Address) != "192.0.2.13/24" ||
		jn.Role == nil || *jn.Role != JoiningNodeRoleVoting || jn.Step == nil || *jn.Step != JoiningNodeStepInstall || deref(jn.Failure) != cluster.ReasonJoinTimedOut {
		t.Errorf("joining node %+v", jn)
	}
	if c := state.Health; c == nil || c.Status != False || deref(c.Reason) != v1alpha1.ReasonCopyBehind {
		t.Errorf("health %+v, want the ClusterHealthy condition", c)
	}
	if deref(state.Release) != "1.4.0" {
		t.Errorf("release %v, want the release the cluster runs", state.Release)
	}
	if deref(state.Replacing) != "ilm4.example.com" {
		t.Errorf("replacing %v, want the replaced voting node whose replacement has not joined", state.Replacing)
	}
}

// TestGetClusterRecommendsKitReissue says when the recovery kit points elsewhere than the cluster address.
func TestGetClusterRecommendsKitReissue(t *testing.T) {
	h := newHarness(t)
	s := h.signIn()
	withKitAccess(t, h)
	if state := getCluster(t, h, s); state.KitReissueRecommended != nil {
		t.Errorf("reissue %v before a kit was issued, want absent", *state.KitReissueRecommended)
	}
	openKit(t, h.request(http.MethodPost, pathRecoveryKit, RecoveryKitRequest{Passphrase: ptr(kitPassphrase)}, s), kitPassphrase)
	addressInUse(t, h)
	if state := getCluster(t, h, s); state.KitReissueRecommended == nil || !*state.KitReissueRecommended {
		t.Errorf("reissue %v, want recommended once the cluster address is in use", state.KitReissueRecommended)
	}
}
