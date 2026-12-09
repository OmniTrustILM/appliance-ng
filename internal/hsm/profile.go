// Package hsm checks the hardware security module profiles of the appliance spec and renders their connectors.
package hsm

import (
	"fmt"
	"regexp"
	"slices"

	v1alpha1 "github.com/OmniTrustILM/appliance-ng/api/v1alpha1"
)

var secretName = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$`)

// reservedNames are the profile names the provider keeps for its own health groups.
var reservedNames = []string{"liveness", "readiness"}

// InvalidProfile is the first rule a profile breaks: Index is its place in the spec and Field the field at fault.
type InvalidProfile struct {
	Index  int
	Name   string
	Field  string
	Reason string
}

func (e *InvalidProfile) Error() string {
	return fmt.Sprintf("hsm profile %q: %s", e.Name, e.Reason)
}

// Validate reports, as an *InvalidProfile, the first rule the profiles of spec break: names are unique, the vendor
// fits the kind, a USB profile names a node of the cluster and no tag, a network profile names a tag some node
// carries, or none, the secretRef is a Secret name rather than a PIN, and no name is one the provider reserves.
func Validate(spec *v1alpha1.ApplianceSpec) error {
	seen := map[string]bool{}
	for i, p := range spec.Hsm {
		if seen[p.Name] {
			return &InvalidProfile{Index: i, Name: p.Name, Field: "name", Reason: "duplicate name"}
		}
		seen[p.Name] = true
		if slices.Contains(reservedNames, p.Name) {
			return &InvalidProfile{Index: i, Name: p.Name, Field: "name", Reason: "the name is reserved by the provider"}
		}
		if field, reason := validateProfile(spec, p); reason != "" {
			return &InvalidProfile{Index: i, Name: p.Name, Field: field, Reason: reason}
		}
	}
	return nil
}

// validateProfile returns the field of p at fault and why, or an empty reason when p is valid.
func validateProfile(spec *v1alpha1.ApplianceSpec, p v1alpha1.HsmProfile) (field, reason string) {
	switch p.Kind {
	case v1alpha1.HsmKindUSB:
		field, reason = validateUSB(spec, p)
	case v1alpha1.HsmKindNetwork:
		field, reason = validateNetwork(spec, p)
	default:
		return "kind", fmt.Sprintf("kind %q is not %s or %s", p.Kind, v1alpha1.HsmKindUSB, v1alpha1.HsmKindNetwork)
	}
	if reason == "" && p.SecretRef != "" && !secretName.MatchString(p.SecretRef) {
		return "secretRef", "secretRef must be the name of a Secret"
	}
	return field, reason
}

func validateUSB(spec *v1alpha1.ApplianceSpec, p v1alpha1.HsmProfile) (field, reason string) {
	switch {
	case p.Vendor != v1alpha1.HsmVendorYubiHSM:
		return "vendor", "a usb profile takes the vendor " + v1alpha1.HsmVendorYubiHSM
	case p.NodeTag != "":
		return "nodeTag", "a usb profile names a node, not a tag"
	case spec.NodeNamed(p.Node) == nil:
		return "node", fmt.Sprintf("node %q is not in the cluster", p.Node)
	}
	return "", ""
}

func validateNetwork(spec *v1alpha1.ApplianceSpec, p v1alpha1.HsmProfile) (field, reason string) {
	switch {
	case p.Vendor != v1alpha1.HsmVendorSoftHSM:
		return "vendor", "a network profile takes the vendor " + v1alpha1.HsmVendorSoftHSM
	case p.Node != "":
		return "node", "a network profile names a tag, not a node"
	case p.NodeTag != "" && !tagExists(spec, p.NodeTag):
		return "nodeTag", fmt.Sprintf("no node carries the tag %q", p.NodeTag)
	}
	return "", ""
}

func tagExists(spec *v1alpha1.ApplianceSpec, tag string) bool {
	return slices.ContainsFunc(spec.Cluster.Nodes, func(n v1alpha1.ClusterNode) bool {
		return slices.Contains(n.Tags, tag)
	})
}
