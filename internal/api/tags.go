package api

import (
	"context"
	"fmt"
	"slices"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/OmniTrustILM/appliance-ng/api/v1alpha1"
	"github.com/OmniTrustILM/appliance-ng/internal/hsm"
)

const (
	fieldNodeTags    = "nodeTags"
	msgInvalidTags   = "Enter up to 8 tags of lowercase letters, digits and dashes."
	specClusterNodes = "spec.cluster.nodes"
)

// invalidTags reports whether tags are more than a node has or one of them is not a valid tag.
func invalidTags(tags []string) bool {
	return len(tags) > maxNodeTags || slices.ContainsFunc(tags, func(t string) bool { return !nodeTag.MatchString(t) })
}

// nodesWithTag counts the nodes among nodes that have tag.
func nodesWithTag(nodes []v1alpha1.ClusterNode, tag string) int {
	n := 0
	for _, node := range nodes {
		if slices.Contains(node.Tags, tag) {
			n++
		}
	}
	return n
}

// tagWarning is the warning for a connector placed on the nodes with tag among nodes: none matches, or only one of
// several does; nil when the tag is unset or matches enough nodes.
func tagWarning(nodes []v1alpha1.ClusterNode, tag string) *TagWarning {
	if tag == "" {
		return nil
	}
	var warning TagWarning
	switch nodesWithTag(nodes, tag) {
	case 0:
		warning = TagMatchesNoNode
	case 1:
		if len(nodes) == 1 {
			return nil
		}
		warning = TagMatchesOneNode
	default:
		return nil
	}
	return &warning
}

// tagWarnings are the warnings of the chosen connectors of a, in their order.
func tagWarnings(a *v1alpha1.Appliance) []ComponentTagWarning {
	if a.Spec.Platform == nil {
		return nil
	}
	var out []ComponentTagWarning
	for _, c := range a.Spec.Platform.Components {
		if w := tagWarning(a.Spec.Cluster.Nodes, c.NodeTag); w != nil {
			out = append(out, ComponentTagWarning{Component: c.Name, Tag: c.NodeTag, Warning: *w})
		}
	}
	return out
}

// nodeTagCounts are the tags of nodes, sorted, with how many nodes have each and the warning for a connector placed
// with it.
func nodeTagCounts(nodes []v1alpha1.ClusterNode) []NodeTagCount {
	var tags []string
	for _, n := range nodes {
		tags = append(tags, n.Tags...)
	}
	slices.Sort(tags)
	out := []NodeTagCount{}
	for _, tag := range slices.Compact(tags) {
		out = append(out, NodeTagCount{Tag: tag, Nodes: nodesWithTag(nodes, tag), Warning: tagWarning(nodes, tag)})
	}
	return out
}

// parseComponentTags refuses node tags for names that are not among the chosen components, the connectors, and
// invalid tags; nil tags are left out of the request.
func parseComponentTags(chosen []string, tags *map[string]string) *fieldError {
	if tags == nil {
		return nil
	}
	for name, tag := range *tags {
		if !slices.Contains(chosen, name) {
			return &fieldError{fieldNodeTags, fmt.Sprintf("Only chosen connectors are placed with a node tag; %q is none.", name)}
		}
		if tag != "" && !nodeTag.MatchString(tag) {
			return &fieldError{fieldNodeTags, fmt.Sprintf("The node tag of %q must be lowercase letters, digits and dashes.", name)}
		}
	}
	return nil
}

// setComponentTags sets the node tag of each component of platform to the one tags gives it, none when it gives
// none; nil tags leave them as they are.
func setComponentTags(platform *v1alpha1.PlatformSpec, tags *map[string]string) {
	if tags == nil {
		return
	}
	for i := range platform.Components {
		platform.Components[i].NodeTag = (*tags)[platform.Components[i].Name]
	}
}

// hsmKeysPlacedBy names the profiles whose keys a node with the host name host loses with a tag in before that after
// lacks: the softhsm profiles placed by it, whose token goes with their pod, and the nshield profiles placed by it whose
// key data is bound to the node, without which their broker cannot start.
func (s *Server) hsmKeysPlacedBy(ctx context.Context, profiles []v1alpha1.HsmProfile, host string, before, after []string) ([]string, error) {
	var named []string
	for _, p := range profiles {
		if p.NodeTag == "" || !slices.Contains(before, p.NodeTag) || slices.Contains(after, p.NodeTag) {
			continue
		}
		switch p.Vendor {
		case v1alpha1.HsmVendorSoftHSM:
			named = append(named, p.Name)
		case v1alpha1.HsmVendorNShield:
			node, err := s.keyDataNode(ctx, p.Name)
			if err != nil {
				return nil, err
			}
			if node == hsm.NodeName(host) {
				named = append(named, p.Name)
			}
		}
	}
	return named, nil
}

// PutClusterNodeTags replaces the tags of a node; the node controller labels the nodes with them. A change that
// removes the node tag of a softhsm profile, or of an nshield profile whose key data is on the node, needs its key loss
// confirmed.
func (s *Server) PutClusterNodeTags(ctx context.Context, req PutClusterNodeTagsRequestObject) (PutClusterNodeTagsResponseObject, error) {
	if req.Body == nil || req.Body.Tags == nil || invalidTags(req.Body.Tags) {
		return PutClusterNodeTags400JSONResponse{BadRequestJSONResponse: badRequestField("tags", msgInvalidTags)}, nil
	}
	name := strings.ToLower(req.Name)
	tags := slices.Compact(slices.Sorted(slices.Values(req.Body.Tags)))
	recordDetails(ctx, map[string]string{"node": name, "tags": strings.Join(tags, ",")})
	recordPaths(ctx, []string{specClusterNodes})
	found := true
	var keyLoss []string
	confirmed := req.Body.ConfirmHsmKeyLoss != nil && *req.Body.ConfirmHsmKeyLoss
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		a, err := s.appliance(ctx)
		if err != nil {
			return err
		}
		node := a.Spec.NodeNamed(name)
		if found = node != nil; !found {
			return nil
		}
		if keyLoss, err = s.hsmKeysPlacedBy(ctx, a.Spec.Hsm, name, node.Tags, tags); err != nil || len(keyLoss) > 0 && !confirmed {
			return err
		}
		node.Tags = tags
		return s.deps.Client.Update(ctx, a, client.FieldOwner(FieldManager))
	})
	switch {
	case apierrors.IsNotFound(err):
		return PutClusterNodeTags409JSONResponse{ConflictJSONResponse: notSetUp()}, nil
	case err != nil:
		return nil, err
	case !found:
		return PutClusterNodeTags404JSONResponse{NotFoundJSONResponse: NotFoundJSONResponse{Code: "unknown_node", Message: "The cluster has no such node."}}, nil
	case len(keyLoss) > 0 && !confirmed:
		return PutClusterNodeTags400JSONResponse{BadRequestJSONResponse: badRequestField("confirmHsmKeyLoss", fmt.Sprintf(
			"Confirm that these HSM profiles move off the node: a SoftHSM test token is created anew without its keys, and an nShield profile cannot start on another node, since its key data stays on this one: %s.",
			strings.Join(keyLoss, ", ")))}, nil
	}
	s.deps.Log.Info("node tags saved", "node", name, "tags", tags)
	return PutClusterNodeTags202Response{}, nil
}
