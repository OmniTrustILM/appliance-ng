package api

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/OmniTrustILM/appliance-ng/api/v1alpha1"
	"github.com/OmniTrustILM/appliance-ng/internal/cluster"
)

const pathClusterShutdown = "/appliance/api/v1/cluster/shutdown"

// fakeActions records the node actions the API starts and refuses them with err.
type fakeActions struct {
	err     error
	started []string
}

func (f *fakeActions) Start(_ context.Context, action, node, user string) error {
	if f.err != nil {
		return f.err
	}
	f.started = append(f.started, action+" "+node+" "+user)
	return nil
}

func (h *harness) withActions() *fakeActions {
	f := &fakeActions{}
	h.srv.deps.Actions = f
	return f
}

func nodeActionPath(node, action string) string {
	return pathClusterNodes + "/" + node + "/" + action
}

// TestPostClusterNodeAction starts each action on the named node once confirmed, audited with the action and node.
func TestPostClusterNodeAction(t *testing.T) {
	h := newHarness(t)
	s := h.signIn()
	createAppliance(t, v1alpha1.SetupComplete)
	confirm := Confirmation{Confirm: true}
	wantCode(t, h.request(http.MethodPost, nodeActionPath("ilm2.example.com", "drain"), confirm, s), http.StatusServiceUnavailable, codeUnavailable)

	f := h.withActions()
	var want []string
	for _, action := range []string{"drain", "undrain", "reboot", "shutdown", "remove", "replace"} {
		wantStatus(t, h.request(http.MethodPost, nodeActionPath("ilm2.example.com", action), confirm, s), http.StatusAccepted)
		want = append(want, action+" ilm2.example.com "+testUser)
		e := lastEntry(h)
		if e.Action != string(AuditEntryActionClusterNodeAction) || e.Result != string(Success) ||
			e.Details["action"] != action || e.Details["node"] != "ilm2.example.com" || !slices.Equal(e.Paths, []string{"spec.cluster.nodes"}) {
			t.Errorf("audit entry %+v, want the %s of the node", e, action)
		}
	}
	if !slices.Equal(f.started, want) {
		t.Errorf("started %v, want %v", f.started, want)
	}

	rec := h.request(http.MethodPost, nodeActionPath("ilm2.example.com", "drain"), Confirmation{}, s)
	wantStatus(t, rec, http.StatusBadRequest)
	var e Error
	decode(t, rec, &e)
	if e.Field == nil || *e.Field != "confirm" {
		t.Errorf("refusal %+v, want field confirm", e)
	}
	wantStatus(t, h.request(http.MethodPost, nodeActionPath("ilm2.example.com", "explode"), confirm, s), http.StatusBadRequest)
	if len(f.started) != len(want) {
		t.Errorf("refused requests started actions: %v", f.started)
	}
}

// TestNodeActionRefusals answers each refusal of a node action with its status and code, naming the node.
func TestNodeActionRefusals(t *testing.T) {
	h := newHarness(t)
	s := h.signIn()
	createAppliance(t, v1alpha1.SetupComplete)
	f := h.withActions()
	for reason, want := range map[string]struct {
		status int
		code   string
	}{
		cluster.ReasonNotBootstrapped:  {http.StatusConflict, "not_bootstrapped"},
		cluster.ReasonBusy:             {http.StatusConflict, "busy"},
		cluster.ReasonAddressChanging:  {http.StatusConflict, "address_changing"},
		cluster.ReasonJoining:          {http.StatusConflict, "joining"},
		cluster.ReasonActing:           {http.StatusConflict, "node_action"},
		cluster.ReasonMajority:         {http.StatusConflict, "majority_at_risk"},
		cluster.ReasonDatabaseOnNode:   {http.StatusConflict, "database_on_node"},
		cluster.ReasonCBOMStoreOnNode:  {http.StatusConflict, "cbom_store_on_node"},
		cluster.ReasonHsmKeyDataOnNode: {http.StatusConflict, "hsm_key_data_on_node"},
		cluster.ReasonNodeUp:           {http.StatusConflict, "node_up"},
		cluster.ReasonReplacing:        {http.StatusConflict, "replacement_pending"},
		cluster.ReasonUnknownNode:      {http.StatusNotFound, "unknown_node"},
		cluster.ReasonTalosUnavailable: {http.StatusServiceUnavailable, codeUnavailable},
	} {
		f.err = &cluster.Error{Reason: reason, Node: "ilm2.example.com"}
		rec := h.request(http.MethodPost, nodeActionPath("ilm2.example.com", "remove"), Confirmation{Confirm: true}, s)
		wantCode(t, rec, want.status, want.code)
		if !strings.Contains(rec.Body.String(), "ilm2.example.com") {
			t.Errorf("%s: answer %s does not name the node", reason, rec.Body)
		}
		if e := lastEntry(h); e.Action != string(AuditEntryActionClusterNodeAction) || e.Result != string(Failure) {
			t.Errorf("%s: audit entry %+v, want a failure", reason, e)
		}
	}
	// A lost node with the only database instance is not replaced; the answer points to a backup.
	f.err = &cluster.Error{Reason: cluster.ReasonDatabaseOnNode, Node: "ilm2.example.com"}
	rec := h.request(http.MethodPost, nodeActionPath("ilm2.example.com", "replace"), Confirmation{Confirm: true}, s)
	wantCode(t, rec, http.StatusConflict, "database_on_node")
	if !strings.Contains(rec.Body.String(), "restore a backup onto a fresh appliance") {
		t.Errorf("answer %s does not point to restoring a backup", rec.Body)
	}
	// A running node is refused for a replace and for the removal of a stray node, each with its own advice.
	f.err = &cluster.Error{Reason: cluster.ReasonNodeUp, Node: "ilm2.example.com"}
	rec = h.request(http.MethodPost, nodeActionPath("ilm2.example.com", "replace"), Confirmation{Confirm: true}, s)
	if wantCode(t, rec, http.StatusConflict, "node_up"); !strings.Contains(rec.Body.String(), "remove it instead") {
		t.Errorf("replace: answer %s does not point to a removal", rec.Body)
	}
	rec = h.request(http.MethodPost, nodeActionPath("ilm5", "remove"), Confirmation{Confirm: true}, s)
	if wantCode(t, rec, http.StatusConflict, "node_up"); strings.Contains(rec.Body.String(), "remove it") ||
		!strings.Contains(rec.Body.String(), "shut it down first") {
		t.Errorf("remove: answer %s, want the advice to shut the node down first", rec.Body)
	}
	f.err = context.DeadlineExceeded
	wantStatus(t, h.request(http.MethodPost, nodeActionPath("ilm2.example.com", "drain"), Confirmation{Confirm: true}, s), http.StatusInternalServerError)
}

// TestPostClusterShutdown shuts the whole cluster down once confirmed.
func TestPostClusterShutdown(t *testing.T) {
	h := newHarness(t)
	s := h.signIn()
	createAppliance(t, v1alpha1.SetupComplete)
	wantCode(t, h.request(http.MethodPost, pathClusterShutdown, Confirmation{Confirm: true}, s), http.StatusServiceUnavailable, codeUnavailable)
	f := h.withActions()
	wantStatus(t, h.request(http.MethodPost, pathClusterShutdown, Confirmation{}, s), http.StatusBadRequest)
	wantStatus(t, h.request(http.MethodPost, pathClusterShutdown, Confirmation{Confirm: true}, s), http.StatusAccepted)
	if !slices.Equal(f.started, []string{v1alpha1.NodeActionShutdownCluster + "  " + testUser}) {
		t.Errorf("started %v, want the cluster shut down", f.started)
	}
	if e := lastEntry(h); e.Action != string(AuditEntryActionClusterShutdown) || e.Result != string(Success) {
		t.Errorf("audit entry %+v", e)
	}
	f.err = &cluster.Error{Reason: cluster.ReasonActing}
	wantCode(t, h.request(http.MethodPost, pathClusterShutdown, Confirmation{Confirm: true}, s), http.StatusConflict, "node_action")
}

// TestGetClusterShowsTheAction shows the latest node action, without what only the job needs, and the nodes in
// maintenance.
func TestGetClusterShowsTheAction(t *testing.T) {
	h := newHarness(t)
	s := h.signIn()
	a := createAppliance(t, v1alpha1.SetupComplete)
	a.Spec.Cluster.Nodes[0].Maintenance = true
	if err := testClient.Update(context.Background(), a); err != nil {
		t.Fatal(err)
	}
	if state := getCluster(t, h, s); state.Action != nil || state.Nodes[0].Maintenance == nil || !*state.Nodes[0].Maintenance {
		t.Errorf("state %+v, want the node in maintenance and no action", state)
	}
	started := metav1.NewTime(h.now)
	setStatus(t, func(st *v1alpha1.ApplianceStatus) {
		st.Cluster = &v1alpha1.ClusterStatus{Action: &v1alpha1.NodeAction{
			Action: v1alpha1.NodeActionReplace, Node: "ilm3.example.com", Role: v1alpha1.NodeRoleVoting, Address: "192.0.2.13/24",
			Gateway: "192.0.2.1", Tags: []string{"edge"}, Step: v1alpha1.ActionStepCopies, Failure: cluster.ReasonCopiesFailed,
			BootID: "boot", StartedAt: started, StartedBy: testUser,
		}}
	})
	act := getCluster(t, h, s).Action
	if act == nil || act.Action != NodeActionActionReplace || deref(act.Node) != "ilm3.example.com" || act.Role == nil ||
		*act.Role != NodeActionRoleVoting || deref(act.Address) != "192.0.2.13/24" || deref(act.Gateway) != "192.0.2.1" ||
		act.Tags == nil || !slices.Equal(*act.Tags, []string{"edge"}) || act.Step != NodeActionStepCopies ||
		deref(act.Failure) != cluster.ReasonCopiesFailed || !act.StartedAt.Equal(h.now) || deref(act.StartedBy) != testUser {
		t.Errorf("action %+v", act)
	}
}

// TestSystemPowerTakesANode: on a cluster of several nodes a reboot or shutdown names its node and runs as its node
// action; one without a node is refused.
func TestSystemPowerTakesANode(t *testing.T) {
	h := newHarness(t)
	s := h.signIn()
	a := createAppliance(t, v1alpha1.SetupComplete)
	a.Spec.Cluster.Nodes = append(a.Spec.Cluster.Nodes, v1alpha1.ClusterNode{HostName: "ilm2.example.com", Role: v1alpha1.NodeRoleVoting})
	if err := testClient.Update(context.Background(), a); err != nil {
		t.Fatal(err)
	}
	node := &fakeTalos{}
	h.withTalos(node, nil)
	for _, path := range []string{"/appliance/api/v1/system/reboot", "/appliance/api/v1/system/shutdown"} {
		rec := h.request(http.MethodPost, path, SystemPower{Confirm: true}, s)
		wantStatus(t, rec, http.StatusBadRequest)
		var e Error
		decode(t, rec, &e)
		if e.Field == nil || *e.Field != "node" {
			t.Errorf("%s: refusal %+v, want field node", path, e)
		}
		wantCode(t, h.request(http.MethodPost, path, SystemPower{Confirm: true, Node: ptr("ilm2.example.com")}, s), http.StatusServiceUnavailable, codeUnavailable)
	}
	f := h.withActions()
	wantStatus(t, h.request(http.MethodPost, "/appliance/api/v1/system/reboot", SystemPower{Confirm: true, Node: ptr("ilm2.example.com")}, s), http.StatusAccepted)
	wantStatus(t, h.request(http.MethodPost, "/appliance/api/v1/system/shutdown", SystemPower{Confirm: true, Node: ptr("ilm2.example.com")}, s), http.StatusAccepted)
	if want := []string{"reboot ilm2.example.com " + testUser, "shutdown ilm2.example.com " + testUser}; !slices.Equal(f.started, want) {
		t.Errorf("started %v, want %v", f.started, want)
	}
	if e := lastEntry(h); e.Action != string(AuditEntryActionShutdown) || e.Details["node"] != "ilm2.example.com" {
		t.Errorf("audit entry %+v, want the shutdown of the node", e)
	}
	f.err = &cluster.Error{Reason: cluster.ReasonMajority, Node: "ilm2.example.com"}
	wantCode(t, h.request(http.MethodPost, "/appliance/api/v1/system/reboot", SystemPower{Confirm: true, Node: ptr("ilm2.example.com")}, s), http.StatusConflict, "majority_at_risk")
	f.err = &cluster.Error{Reason: cluster.ReasonUnknownNode, Node: "ilm9.example.com"}
	wantCode(t, h.request(http.MethodPost, "/appliance/api/v1/system/shutdown", SystemPower{Confirm: true, Node: ptr("ilm9.example.com")}, s), http.StatusNotFound, "unknown_node")
	if node.reboots != 0 || node.shutdowns != 0 {
		t.Errorf("%d reboots and %d shutdowns of the leader's node", node.reboots, node.shutdowns)
	}

	// The node of a one-node cluster is the one the manager runs on.
	a = getAppliance(t)
	a.Spec.Cluster.Nodes = a.Spec.Cluster.Nodes[:1]
	if err := testClient.Update(context.Background(), a); err != nil {
		t.Fatal(err)
	}
	wantStatus(t, h.request(http.MethodPost, "/appliance/api/v1/system/reboot", SystemPower{Confirm: true, Node: ptr("appliance.example.com")}, s), http.StatusAccepted)
	if node.reboots != 1 {
		t.Errorf("%d reboots of the only node, want 1", node.reboots)
	}
}

// TestSoleVotingNodePowersThroughItsAction: the only voting node of a cluster with workers reboots and shuts down as
// its node action, which takes the admission, whether the request names it or names no node.
func TestSoleVotingNodePowersThroughItsAction(t *testing.T) {
	h := newHarness(t)
	s := h.signIn()
	a := createAppliance(t, v1alpha1.SetupComplete)
	a.Spec.Cluster.Nodes = append(a.Spec.Cluster.Nodes, v1alpha1.ClusterNode{HostName: "worker.example.com", Role: v1alpha1.NodeRoleWorker})
	if err := testClient.Update(context.Background(), a); err != nil {
		t.Fatal(err)
	}
	node := &fakeTalos{}
	h.withTalos(node, nil)
	f := h.withActions()
	named := SystemPower{Confirm: true, Node: ptr("appliance.example.com")}
	unnamed := SystemPower{Confirm: true}
	wantStatus(t, h.request(http.MethodPost, "/appliance/api/v1/system/reboot", named, s), http.StatusAccepted)
	wantStatus(t, h.request(http.MethodPost, "/appliance/api/v1/system/shutdown", named, s), http.StatusAccepted)
	wantStatus(t, h.request(http.MethodPost, "/appliance/api/v1/system/reboot", unnamed, s), http.StatusAccepted)
	if e := lastEntry(h); e.Action != string(AuditEntryActionReboot) || e.Details["node"] != "appliance.example.com" {
		t.Errorf("audit entry %+v, want the reboot of the voting node", e)
	}
	wantStatus(t, h.request(http.MethodPost, "/appliance/api/v1/system/shutdown", unnamed, s), http.StatusAccepted)
	want := []string{
		"reboot appliance.example.com " + testUser, "shutdown appliance.example.com " + testUser,
		"reboot appliance.example.com " + testUser, "shutdown appliance.example.com " + testUser,
	}
	if node.reboots != 0 || node.shutdowns != 0 || !slices.Equal(f.started, want) {
		t.Errorf("%d reboots, %d shutdowns, actions %v: want the actions %v", node.reboots, node.shutdowns, f.started, want)
	}
	f.err = &cluster.Error{Reason: cluster.ReasonBusy}
	wantStatus(t, h.request(http.MethodPost, "/appliance/api/v1/system/reboot", unnamed, s), http.StatusConflict)
	// A worker is no voting node: its reboot is its node action too.
	f.err = nil
	wantStatus(t, h.request(http.MethodPost, "/appliance/api/v1/system/reboot", SystemPower{Confirm: true, Node: ptr("worker.example.com")}, s), http.StatusAccepted)
	if len(f.started) != 5 {
		t.Errorf("actions %v, want the worker's reboot", f.started)
	}
}
