package api

import (
	"context"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/OmniTrustILM/appliance-ng/api/v1alpha1"
)

// taggedCluster sets up a cluster of three nodes, ilm1 tagged hsm and usb, ilm2 tagged hsm, ilm3 untagged, with the
// components chosen.
func taggedCluster(t *testing.T, components ...v1alpha1.ComponentSpec) {
	t.Helper()
	installedAppliance(t)
	a := getAppliance(t)
	a.Spec.Cluster.Nodes = []v1alpha1.ClusterNode{
		{HostName: "ilm1.example.com", Tags: []string{"hsm", "usb"}},
		{HostName: "ilm2.example.com", Tags: []string{"hsm"}},
		{HostName: "ilm3.example.com"},
	}
	a.Spec.Platform.Components = components
	if err := testClient.Update(context.Background(), a); err != nil {
		t.Fatal(err)
	}
}

// TestNodeTagOnlyForConnectors: PUT /platform sets the node tags of chosen connectors and refuses one for a name that
// is not a chosen connector, such as a platform component, or an invalid tag; left out, the tags stay.
func TestNodeTagOnlyForConnectors(t *testing.T) {
	h := newHarness(t)
	s := h.signIn()
	taggedCluster(t, v1alpha1.ComponentSpec{Name: "ejbca-ng-connector"})
	update := func(tags map[string]string) PlatformUpdate {
		body := PlatformUpdate{HostName: "ilm.example.com", Components: []string{"ejbca-ng-connector", "common-credential-provider"}}
		if tags != nil {
			body.NodeTags = &tags
		}
		return body
	}

	wantStatus(t, h.request(http.MethodPut, pathPlatform, update(map[string]string{"ejbca-ng-connector": "hsm"}), s), http.StatusAccepted)
	want := []v1alpha1.ComponentSpec{{Name: "ejbca-ng-connector", NodeTag: "hsm"}, {Name: "common-credential-provider"}}
	if got := getAppliance(t).Spec.Platform.Components; !reflect.DeepEqual(got, want) {
		t.Errorf("components %+v, want %+v", got, want)
	}
	if e := lastEntry(h); !slices.Contains(e.Paths, "spec.platform.components") {
		t.Errorf("audit paths %v, want the components", e.Paths)
	}

	wantStatus(t, h.request(http.MethodPut, pathPlatform, update(nil), s), http.StatusAccepted)
	if got := getAppliance(t).Spec.Platform.Components; !reflect.DeepEqual(got, want) {
		t.Errorf("components %+v after a save without node tags, want %+v kept", got, want)
	}

	for _, tc := range []struct {
		name string
		tags map[string]string
	}{
		{"platform component", map[string]string{"core": "hsm"}},
		{"database", map[string]string{"postgresql": "hsm"}},
		{"connector not chosen", map[string]string{"pyadcs-connector": "hsm"}},
		{"invalid tag", map[string]string{"ejbca-ng-connector": "HSM!"}},
		{"tag ending in a dash", map[string]string{"ejbca-ng-connector": "hsm-"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := h.request(http.MethodPut, pathPlatform, update(tc.tags), s)
			wantStatus(t, rec, http.StatusBadRequest)
			wantField(t, rec.Body.Bytes(), "nodeTags", "")
			if got := getAppliance(t).Spec.Platform.Components; !reflect.DeepEqual(got, want) {
				t.Errorf("components %+v after a refused save, want %+v", got, want)
			}
		})
	}

	wantStatus(t, h.request(http.MethodPut, pathPlatform, update(map[string]string{"ejbca-ng-connector": ""}), s), http.StatusAccepted)
	want = []v1alpha1.ComponentSpec{{Name: "ejbca-ng-connector"}, {Name: "common-credential-provider"}}
	if got := getAppliance(t).Spec.Platform.Components; !reflect.DeepEqual(got, want) {
		t.Errorf("components %+v after clearing the tag, want %+v", got, want)
	}
}

// TestTagWarnings: a connector whose tag no node has cannot start, one whose tag only one node of several has stops
// with it; GET /platform and GET /status report both, and the platform lists the nodes' tags.
func TestTagWarnings(t *testing.T) {
	a := &v1alpha1.Appliance{Spec: v1alpha1.ApplianceSpec{
		Cluster: v1alpha1.ClusterSpec{Nodes: []v1alpha1.ClusterNode{
			{HostName: "ilm1.example.com", Tags: []string{"hsm", "usb"}},
			{HostName: "ilm2.example.com", Tags: []string{"hsm"}},
		}},
		Platform: &v1alpha1.PlatformSpec{Components: []v1alpha1.ComponentSpec{
			{Name: "a", NodeTag: "hsm"}, {Name: "b", NodeTag: "usb"}, {Name: "c", NodeTag: "gone"}, {Name: "d"},
		}},
	}}
	want := []ComponentTagWarning{
		{Component: "b", Tag: "usb", Warning: TagMatchesOneNode},
		{Component: "c", Tag: "gone", Warning: TagMatchesNoNode},
	}
	if got := tagWarnings(a); !reflect.DeepEqual(got, want) {
		t.Errorf("warnings %+v, want %+v", got, want)
	}
	a.Spec.Cluster.Nodes = a.Spec.Cluster.Nodes[:1]
	want = []ComponentTagWarning{{Component: "c", Tag: "gone", Warning: TagMatchesNoNode}}
	if got := tagWarnings(a); !reflect.DeepEqual(got, want) {
		t.Errorf("warnings on one node %+v, want %+v: a single node is no reason to warn", got, want)
	}

	h := newHarness(t)
	s := h.signIn()
	taggedCluster(t, v1alpha1.ComponentSpec{Name: "ejbca-ng-connector", NodeTag: "usb"}, v1alpha1.ComponentSpec{Name: "common-credential-provider", NodeTag: "hsm"})
	var platformState PlatformState
	decode(t, h.request(http.MethodGet, pathPlatform, nil, s), &platformState)
	if got, want := platformState.NodeTags, []NodeTagCount{{Tag: "hsm", Nodes: 2}, {Tag: "usb", Nodes: 1, Warning: ptr(TagMatchesOneNode)}}; !reflect.DeepEqual(got, want) {
		t.Errorf("node tags %+v, want %+v", got, want)
	}
	for _, c := range platformState.Components {
		switch c.Name {
		case "ejbca-ng-connector":
			if c.NodeTag == nil || *c.NodeTag != "usb" || c.TagWarning == nil || *c.TagWarning != TagMatchesOneNode {
				t.Errorf("%s: %+v, want tag usb matching one node", c.Name, c)
			}
		case "common-credential-provider":
			if c.NodeTag == nil || *c.NodeTag != "hsm" || c.TagWarning != nil {
				t.Errorf("%s: %+v, want tag hsm without a warning", c.Name, c)
			}
		default:
			if c.NodeTag != nil || c.TagWarning != nil {
				t.Errorf("%s: %+v, want no tag", c.Name, c)
			}
		}
	}

	var status Status
	decode(t, h.request(http.MethodGet, "/appliance/api/v1/status", nil, s), &status)
	wantStatusWarnings := []ComponentTagWarning{{Component: "ejbca-ng-connector", Tag: "usb", Warning: TagMatchesOneNode}}
	if status.Cluster == nil || status.Cluster.TagWarnings == nil || !reflect.DeepEqual(*status.Cluster.TagWarnings, wantStatusWarnings) {
		t.Errorf("status cluster %+v, want the warnings %+v", status.Cluster, wantStatusWarnings)
	}
}

func nodeTagsPath(node string) string { return pathClusterNodes + "/" + node + "/tags" }

// TestPutClusterNodeTags: the tags of a node are replaced and audited; invalid tags and unknown nodes are refused.
func TestPutClusterNodeTags(t *testing.T) {
	h := newHarness(t)
	s := h.signIn()
	wantStatus(t, h.request(http.MethodPut, nodeTagsPath("ilm1.example.com"), NodeTags{Tags: []string{}}, s), http.StatusConflict)
	taggedCluster(t)

	wantStatus(t, h.request(http.MethodPut, nodeTagsPath("ilm2.example.com"), NodeTags{Tags: []string{"usb", "hsm", "usb"}}, s), http.StatusAccepted)
	if got := getAppliance(t).Spec.NodeNamed("ilm2.example.com").Tags; !slices.Equal(got, []string{"hsm", "usb"}) {
		t.Errorf("tags %v, want hsm and usb", got)
	}
	e := lastEntry(h)
	if e.Action != string(AuditEntryActionClusterNodeTags) || e.Result != string(Success) || e.Details["node"] != "ilm2.example.com" ||
		!slices.Equal(e.Paths, []string{"spec.cluster.nodes"}) {
		t.Errorf("audit entry %+v, want the tags of the node", e)
	}

	wantStatus(t, h.request(http.MethodPut, nodeTagsPath("ilm1.example.com"), NodeTags{Tags: []string{}}, s), http.StatusAccepted)
	if got := getAppliance(t).Spec.NodeNamed("ilm1.example.com").Tags; len(got) != 0 {
		t.Errorf("tags %v, want none", got)
	}

	for _, tags := range [][]string{{"HSM"}, {"-hsm"}, {"a", "b", "c", "d", "e", "f", "g", "h", "i"}} {
		rec := h.request(http.MethodPut, nodeTagsPath("ilm3.example.com"), NodeTags{Tags: tags}, s)
		wantStatus(t, rec, http.StatusBadRequest)
		wantField(t, rec.Body.Bytes(), "tags", "")
	}
	wantStatus(t, h.request(http.MethodPut, nodeTagsPath("ilm2.example.com"), map[string]any{}, s), http.StatusBadRequest)
	if got := getAppliance(t).Spec.NodeNamed("ilm2.example.com").Tags; !slices.Equal(got, []string{"hsm", "usb"}) {
		t.Errorf("tags %v after a request without tags, want them kept", got)
	}
	wantCode(t, h.request(http.MethodPut, nodeTagsPath("ilm9.example.com"), NodeTags{Tags: []string{"hsm"}}, s), http.StatusNotFound, "unknown_node")
	if got := getAppliance(t).Spec.NodeNamed("ilm3.example.com").Tags; len(got) != 0 {
		t.Errorf("tags %v after refusals, want none", got)
	}
}

// TestNodeTagsConfirmSoftHSMKeyLoss refuses to remove the node tag of a softhsm profile, naming it, until the request
// confirms that the token's keys are lost; other tag changes need no confirmation.
func TestNodeTagsConfirmSoftHSMKeyLoss(t *testing.T) {
	h := newHarness(t)
	s := h.signIn()
	taggedCluster(t)
	path := nodeTagsPath("ilm2.example.com")
	wantStatus(t, h.request(http.MethodPut, path, NodeTags{Tags: []string{"hsm", "usb"}}, s), http.StatusAccepted)
	a := getAppliance(t)
	a.Spec.Hsm = []v1alpha1.HsmProfile{{Name: "soft-1", Kind: v1alpha1.HsmKindNetwork, Vendor: v1alpha1.HsmVendorSoftHSM, NodeTag: "hsm"}}
	if err := testClient.Update(context.Background(), a); err != nil {
		t.Fatal(err)
	}

	wantStatus(t, h.request(http.MethodPut, path, NodeTags{Tags: []string{"hsm"}}, s), http.StatusAccepted)
	rec := h.request(http.MethodPut, path, NodeTags{Tags: []string{}}, s)
	wantStatus(t, rec, http.StatusBadRequest)
	wantField(t, rec.Body.Bytes(), "confirmHsmKeyLoss", "")
	if !strings.Contains(rec.Body.String(), "soft-1") {
		t.Errorf("answer %s does not name soft-1", rec.Body.String())
	}
	if got := getAppliance(t).Spec.NodeNamed("ilm2.example.com").Tags; !slices.Equal(got, []string{"hsm"}) {
		t.Errorf("tags %v after the refusal, want hsm kept", got)
	}
	wantStatus(t, h.request(http.MethodPut, path, NodeTags{Tags: []string{}, ConfirmHsmKeyLoss: ptr(true)}, s), http.StatusAccepted)
	if got := getAppliance(t).Spec.NodeNamed("ilm2.example.com").Tags; len(got) != 0 {
		t.Errorf("tags %v after the confirmation, want none", got)
	}
}

// TestNodeTagsConfirmNShieldKeyData refuses to remove the node tag of an nShield profile from the node its key data is
// bound to until the request confirms it; the tag may leave the other nodes.
func TestNodeTagsConfirmNShieldKeyData(t *testing.T) {
	h := newHarness(t)
	s := h.signIn()
	taggedCluster(t)
	a := getAppliance(t)
	a.Spec.Hsm = []v1alpha1.HsmProfile{{Name: "shield", Kind: v1alpha1.HsmKindNetwork, Vendor: v1alpha1.HsmVendorNShield, NodeTag: "hsm"}}
	if err := testClient.Update(context.Background(), a); err != nil {
		t.Fatal(err)
	}
	boundKeyData(t, "shield", "ilm2")

	wantStatus(t, h.request(http.MethodPut, nodeTagsPath("ilm1.example.com"), NodeTags{Tags: []string{"usb"}}, s), http.StatusAccepted)
	path := nodeTagsPath("ilm2.example.com")
	rec := h.request(http.MethodPut, path, NodeTags{Tags: []string{}}, s)
	wantStatus(t, rec, http.StatusBadRequest)
	wantField(t, rec.Body.Bytes(), "confirmHsmKeyLoss", "shield")
	if got := getAppliance(t).Spec.NodeNamed("ilm2.example.com").Tags; !slices.Equal(got, []string{"hsm"}) {
		t.Errorf("tags %v after the refusal, want hsm kept", got)
	}
	wantStatus(t, h.request(http.MethodPut, path, NodeTags{Tags: []string{}, ConfirmHsmKeyLoss: ptr(true)}, s), http.StatusAccepted)
}
