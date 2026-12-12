// Package hsm checks the hardware security module profiles of the appliance spec and renders their connectors.
package hsm

import (
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/google/go-containerregistry/pkg/name"

	v1alpha1 "github.com/OmniTrustILM/appliance-ng/api/v1alpha1"
	"github.com/OmniTrustILM/appliance-ng/internal/hsm/vendors"
)

var secretName = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$`)

// serialPattern takes the decimal serial of a YubiHSM, which keeps it fit for the device plugin's arguments and the
// resource name it advertises.
var serialPattern = regexp.MustCompile(`^[0-9]{1,32}$`)

// maxFilesRef keeps "secret-" + filesRef, the name the operator gives its volume, within 63 characters.
const maxFilesRef = 56

// reservedNames are the profile names the provider keeps for its own health groups.
var reservedNames = []string{"liveness", "readiness"}

// networkVendors are the vendors of a network profile.
var networkVendors = []string{v1alpha1.HsmVendorSoftHSM, v1alpha1.HsmVendorUtimaco, v1alpha1.HsmVendorNShield}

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
// carries, or none, a serial, which only a USB profile takes, names one device only and is set on each USB profile of
// a node with two or more once one of them has a serial or spec places a USB profile on it that previous, the stored
// profiles, does not, the secretRef is a Secret name rather than a PIN, and no name is one the provider reserves. A
// profile of a vendor the release pins (yubihsm, softhsm) takes no image, settings or filesRef; any other names its
// sidecar image by digest, and only settings its vendor takes, with valid values.
func Validate(spec *v1alpha1.ApplianceSpec, previous []v1alpha1.HsmProfile) error {
	seen := map[string]bool{}
	for i, p := range spec.Hsm {
		if seen[p.Name] {
			return &InvalidProfile{Index: i, Name: p.Name, Field: "name", Reason: "duplicate name"}
		}
		seen[p.Name] = true
		if slices.Contains(reservedNames, p.Name) {
			return &InvalidProfile{Index: i, Name: p.Name, Field: "name", Reason: "the name is reserved by the provider"}
		}
		if field, reason := validateProfile(spec, previous, p); reason != "" {
			return &InvalidProfile{Index: i, Name: p.Name, Field: field, Reason: reason}
		}
	}
	return nil
}

// validateProfile returns the field of p at fault and why, or an empty reason when p is valid.
func validateProfile(spec *v1alpha1.ApplianceSpec, previous []v1alpha1.HsmProfile, p v1alpha1.HsmProfile) (field, reason string) {
	switch p.Kind {
	case v1alpha1.HsmKindUSB:
		field, reason = validateUSB(spec, previous, p)
	case v1alpha1.HsmKindNetwork:
		field, reason = validateNetwork(spec, p)
	default:
		return "kind", fmt.Sprintf("kind %q is not %s or %s", p.Kind, v1alpha1.HsmKindUSB, v1alpha1.HsmKindNetwork)
	}
	if reason != "" {
		return field, reason
	}
	if p.SecretRef != "" && !secretName.MatchString(p.SecretRef) {
		return "secretRef", "secretRef must be the name of a Secret"
	}
	return validateVendorFields(p)
}

// validateVendorFields checks the image, settings and filesRef of p against its vendor.
func validateVendorFields(p v1alpha1.HsmProfile) (field, reason string) {
	if p.Vendor == v1alpha1.HsmVendorYubiHSM || p.Vendor == v1alpha1.HsmVendorSoftHSM {
		switch {
		case p.Image != "":
			return "image", fmt.Sprintf("a %s profile takes no image: the release pins it", p.Vendor)
		case len(p.Settings) > 0:
			return "settings", fmt.Sprintf("a %s profile takes no settings", p.Vendor)
		case p.FilesRef != "":
			return "filesRef", fmt.Sprintf("a %s profile takes no vendor files", p.Vendor)
		}
		return "", ""
	}
	if p.Image == "" {
		return "image", fmt.Sprintf("a %s profile needs the image of its vendor sidecar", p.Vendor)
	}
	if _, err := name.NewDigest(p.Image, name.StrictValidation); err != nil {
		return "image", "image must be <registry>/<repository>[:tag]@sha256:<digest>"
	}
	if p.FilesRef != "" && !secretName.MatchString(p.FilesRef) {
		return "filesRef", "filesRef must be the name of a Secret"
	}
	if len(p.FilesRef) > maxFilesRef {
		return "filesRef", fmt.Sprintf("filesRef must be at most %d characters", maxFilesRef)
	}
	v, _ := vendors.Get(p.Vendor)
	if err := v.CheckSettings(p.Settings); err != nil {
		return "settings", err.Error()
	}
	return "", ""
}

func validateUSB(spec *v1alpha1.ApplianceSpec, previous []v1alpha1.HsmProfile, p v1alpha1.HsmProfile) (field, reason string) {
	switch {
	case p.Vendor != v1alpha1.HsmVendorYubiHSM:
		return "vendor", "a usb profile takes the vendor " + v1alpha1.HsmVendorYubiHSM
	case p.NodeTag != "":
		return "nodeTag", "a usb profile names a node, not a tag"
	case spec.NodeNamed(p.Node) == nil:
		return "node", fmt.Sprintf("node %q is not in the cluster", p.Node)
	case p.Serial != "" && !serialPattern.MatchString(p.Serial):
		return "serial", "serial must be at most 32 digits"
	case p.Serial == "" && needsSerial(spec, previous, p):
		return "serial", "every usb profile of a node with two or more needs its device's serial once one has a serial or a profile is added"
	case p.Serial != "" && countUSB(spec, func(q v1alpha1.HsmProfile) bool { return q.Serial != "" && sameSerial(q.Serial, p.Serial) }) > 1:
		return "serial", "duplicate serial"
	}
	return "", ""
}

// sameSerial tells whether a and b name one device: a YubiHSM's serial reads the same with or without leading zeros.
func sameSerial(a, b string) bool {
	return trimZeros(a) == trimZeros(b)
}

// trimZeros is the serial without its leading zeros, empty for an all-zero serial.
func trimZeros(serial string) string { return strings.TrimLeft(serial, "0") }

// needsSerial tells whether the usb profile p shares its node with another usb profile and must name its device: when
// a usb profile of that node has a serial, or spec places a usb profile on that node that previous does not.
func needsSerial(spec *v1alpha1.ApplianceSpec, previous []v1alpha1.HsmProfile, p v1alpha1.HsmProfile) bool {
	if countUSB(spec, func(q v1alpha1.HsmProfile) bool { return q.Node == p.Node }) < 2 {
		return false
	}
	anySerial := countUSB(spec, func(q v1alpha1.HsmProfile) bool { return q.Node == p.Node && q.Serial != "" }) > 0
	return anySerial || placesNewUSB(spec, previous, p.Node)
}

// placesNewUSB tells whether spec places a usb profile on node that previous does not place on it.
func placesNewUSB(spec *v1alpha1.ApplianceSpec, previous []v1alpha1.HsmProfile, node string) bool {
	return slices.ContainsFunc(spec.Hsm, func(q v1alpha1.HsmProfile) bool {
		return q.Kind == v1alpha1.HsmKindUSB && q.Node == node && !slices.ContainsFunc(previous, func(r v1alpha1.HsmProfile) bool {
			return r.Kind == v1alpha1.HsmKindUSB && r.Name == q.Name && r.Node == node
		})
	})
}

// countUSB counts the USB profiles of spec that match.
func countUSB(spec *v1alpha1.ApplianceSpec, match func(q v1alpha1.HsmProfile) bool) int {
	n := 0
	for _, q := range spec.Hsm {
		if q.Kind == v1alpha1.HsmKindUSB && match(q) {
			n++
		}
	}
	return n
}

func validateNetwork(spec *v1alpha1.ApplianceSpec, p v1alpha1.HsmProfile) (field, reason string) {
	switch {
	case !slices.Contains(networkVendors, p.Vendor):
		return "vendor", "a network profile takes the vendor " + strings.Join(networkVendors, ", ")
	case p.Node != "":
		return "node", "a network profile names a tag, not a node"
	case p.Serial != "":
		return "serial", "a network profile takes no serial"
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
