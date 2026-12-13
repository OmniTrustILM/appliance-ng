package hsm_test

import (
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"

	v1alpha1 "github.com/OmniTrustILM/appliance-ng/api/v1alpha1"
	"github.com/OmniTrustILM/appliance-ng/internal/hsm"
)

func spec(profiles ...v1alpha1.HsmProfile) *v1alpha1.ApplianceSpec {
	return &v1alpha1.ApplianceSpec{
		Cluster: v1alpha1.ClusterSpec{Nodes: []v1alpha1.ClusterNode{
			{HostName: "n1.example.com", Tags: []string{"hsm"}},
			{HostName: "n2.example.com"},
		}},
		Hsm: profiles,
	}
}

func usb(name, node string) v1alpha1.HsmProfile {
	return v1alpha1.HsmProfile{Name: name, Kind: v1alpha1.HsmKindUSB, Vendor: v1alpha1.HsmVendorYubiHSM, Node: node}
}

func network(name, tag string) v1alpha1.HsmProfile {
	return v1alpha1.HsmProfile{Name: name, Kind: v1alpha1.HsmKindNetwork, Vendor: v1alpha1.HsmVendorSoftHSM, NodeTag: tag}
}

func TestUSBProfileNamesExistingNode(t *testing.T) {
	if err := hsm.Validate(spec(usb("a", "n1.example.com")), nil); err != nil {
		t.Fatalf("valid profile refused: %v", err)
	}
	for name, p := range map[string]v1alpha1.HsmProfile{
		"no node":      usb("a", ""),
		"unknown node": usb("a", "n9.example.com"),
		"with tag":     {Name: "a", Kind: "usb", Vendor: "yubihsm", Node: "n1.example.com", NodeTag: "hsm"},
		"wrong vendor": {Name: "a", Kind: "usb", Vendor: "softhsm", Node: "n1.example.com"},
	} {
		if err := hsm.Validate(spec(p), nil); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
}

func TestNetworkProfileTagMustExist(t *testing.T) {
	for _, tag := range []string{"", "hsm"} {
		if err := hsm.Validate(spec(network("a", tag)), nil); err != nil {
			t.Errorf("tag %q: %v", tag, err)
		}
	}
	for name, p := range map[string]v1alpha1.HsmProfile{
		"unknown tag":  network("a", "other"),
		"with node":    {Name: "a", Kind: "network", Vendor: "softhsm", Node: "n1.example.com"},
		"wrong vendor": {Name: "a", Kind: "network", Vendor: "yubihsm"},
		"unknown kind": {Name: "a", Kind: "serial", Vendor: "softhsm"},
	} {
		if err := hsm.Validate(spec(p), nil); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
}

func TestDuplicateNamesRefused(t *testing.T) {
	err := hsm.Validate(spec(usb("a", "n1.example.com"), network("a", "")), nil)
	if err == nil || !strings.Contains(err.Error(), "duplicate") {
		t.Fatalf("want a duplicate name error, got %v", err)
	}
}

func TestSpecCarriesNoSecretValues(t *testing.T) {
	typ := reflect.TypeOf(v1alpha1.HsmProfile{})
	for i := range typ.NumField() {
		name := strings.ToLower(typ.Field(i).Name)
		if strings.Contains(name, "pin") || strings.Contains(name, "password") {
			t.Errorf("field %s could carry a secret value", typ.Field(i).Name)
		}
	}
	p := network("a", "")
	p.SecretRef = "1234 5678"
	if err := hsm.Validate(spec(p), nil); err == nil {
		t.Error("a secretRef that is not a Secret name was accepted")
	}
	p.SecretRef = "hsm-a-pin"
	if err := hsm.Validate(spec(p), nil); err != nil {
		t.Errorf("a Secret name was refused: %v", err)
	}
}

func TestValidateNamesTheProfileAndField(t *testing.T) {
	for _, tc := range []struct {
		name     string
		profiles []v1alpha1.HsmProfile
		index    int
		field    string
	}{
		{"duplicate", []v1alpha1.HsmProfile{usb("a", "n1.example.com"), network("a", "")}, 1, "name"},
		{"unknown node", []v1alpha1.HsmProfile{network("b", ""), usb("a", "n9.example.com")}, 1, "node"},
		{"usb with tag", []v1alpha1.HsmProfile{{Name: "a", Kind: "usb", Vendor: "yubihsm", Node: "n1.example.com", NodeTag: "hsm"}}, 0, "nodeTag"},
		{"wrong vendor", []v1alpha1.HsmProfile{{Name: "a", Kind: "network", Vendor: "yubihsm"}}, 0, "vendor"},
		{"network with node", []v1alpha1.HsmProfile{{Name: "a", Kind: "network", Vendor: "softhsm", Node: "n1.example.com"}}, 0, "node"},
		{"unknown tag", []v1alpha1.HsmProfile{network("a", "other")}, 0, "nodeTag"},
		{"unknown kind", []v1alpha1.HsmProfile{{Name: "a", Kind: "serial", Vendor: "softhsm"}}, 0, "kind"},
	} {
		var invalid *hsm.InvalidProfile
		err := hsm.Validate(spec(tc.profiles...), nil)
		if !errors.As(err, &invalid) || invalid.Index != tc.index || invalid.Field != tc.field || invalid.Reason == "" {
			t.Errorf("%s: error %#v, want profile %d field %s", tc.name, err, tc.index, tc.field)
		}
	}
}

func TestProviderReservedNamesRefused(t *testing.T) {
	for _, name := range []string{"liveness", "readiness"} {
		var invalid *hsm.InvalidProfile
		if err := hsm.Validate(spec(network(name, "")), nil); !errors.As(err, &invalid) || invalid.Field != "name" {
			t.Errorf("profile %s: error %v, want the name refused", name, err)
		}
	}
	if err := hsm.Validate(spec(network("liveness-1", "")), nil); err != nil {
		t.Errorf("a name starting with a reserved one was refused: %v", err)
	}
}

const digest = "@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func vendorProfile(vendor string) v1alpha1.HsmProfile {
	p := v1alpha1.HsmProfile{Name: "a", Kind: v1alpha1.HsmKindNetwork, Vendor: vendor, FilesRef: "hsm-a-files",
		Image: "hub.example.com:5000/ilm-hsm/pkcs11-sidecar-" + vendor + ":1.0" + digest}
	if vendor == v1alpha1.HsmVendorNShield {
		p.Settings = map[string]string{"host": "nshield.example.internal", "esn": "1234-ABCD-5678",
			"knetiHash": "0123456789abcdef0123456789abcdef01234567"}
	}
	return p
}

func TestNetworkVendorProfiles(t *testing.T) {
	for _, vendor := range []string{v1alpha1.HsmVendorUtimaco, v1alpha1.HsmVendorNShield} {
		if err := hsm.Validate(spec(vendorProfile(vendor)), nil); err != nil {
			t.Errorf("%s: valid profile refused: %v", vendor, err)
		}
		untagged := vendorProfile(vendor)
		untagged.Image = "registry.example.com/sidecar" + digest
		if err := hsm.Validate(spec(untagged), nil); err != nil {
			t.Errorf("%s: image without a tag refused: %v", vendor, err)
		}
	}
	for _, tc := range []struct {
		name   string
		vendor string
		change func(p *v1alpha1.HsmProfile)
		field  string
	}{
		{"usb kind", "utimaco", func(p *v1alpha1.HsmProfile) { p.Kind = v1alpha1.HsmKindUSB; p.Node = "n1.example.com" }, "vendor"},
		{"no image", "utimaco", func(p *v1alpha1.HsmProfile) { p.Image = "" }, "image"},
		{"image by tag", "nshield", func(p *v1alpha1.HsmProfile) { p.Image = "registry.example.com/sidecar:1.0" }, "image"},
		{"short digest", "nshield", func(p *v1alpha1.HsmProfile) { p.Image = "registry.example.com/sidecar@sha256:0123" }, "image"},
		{"bad repository", "utimaco", func(p *v1alpha1.HsmProfile) { p.Image = "Registry Example/x" + digest }, "image"},
		{"unknown setting", "utimaco", func(p *v1alpha1.HsmProfile) { p.Settings = map[string]string{"host": "x"} }, "settings"},
		{"bad setting value", "nshield", func(p *v1alpha1.HsmProfile) { p.Settings["port"] = "port" }, "settings"},
		{"missing setting", "nshield", func(p *v1alpha1.HsmProfile) { delete(p.Settings, "esn") }, "settings"},
		{"bad filesRef", "nshield", func(p *v1alpha1.HsmProfile) { p.FilesRef = "Files Secret" }, "filesRef"},
		// The sidecar names the mounted Secret "secret-" + filesRef, which must stay a valid name.
		{"long filesRef", "nshield", func(p *v1alpha1.HsmProfile) { p.FilesRef = strings.Repeat("f", 57) }, "filesRef"},
		{"with node", "nshield", func(p *v1alpha1.HsmProfile) { p.Node = "n1.example.com" }, "node"},
	} {
		p := vendorProfile(tc.vendor)
		tc.change(&p)
		var invalid *hsm.InvalidProfile
		if err := hsm.Validate(spec(p), nil); !errors.As(err, &invalid) || invalid.Field != tc.field {
			t.Errorf("%s: error %v, want the field %s refused", tc.name, err, tc.field)
		}
	}
}

func TestReleasePinnedVendorsTakeNoVendorFields(t *testing.T) {
	for _, base := range []v1alpha1.HsmProfile{usb("a", "n1.example.com"), network("a", "")} {
		for field, change := range map[string]func(p *v1alpha1.HsmProfile){
			"image":    func(p *v1alpha1.HsmProfile) { p.Image = "registry.example.com/sidecar" + digest },
			"settings": func(p *v1alpha1.HsmProfile) { p.Settings = map[string]string{"host": "x"} },
			"filesRef": func(p *v1alpha1.HsmProfile) { p.FilesRef = "hsm-a-files" },
		} {
			p := base
			change(&p)
			var invalid *hsm.InvalidProfile
			if err := hsm.Validate(spec(p), nil); !errors.As(err, &invalid) || invalid.Field != field {
				t.Errorf("%s with %s: error %v, want the field refused", base.Vendor, field, err)
			}
		}
	}
}

func serialUSB(name, node, serial string) v1alpha1.HsmProfile {
	p := usb(name, node)
	p.Serial = serial
	return p
}

func TestUSBSerialsOfStoredProfiles(t *testing.T) {
	pair := []v1alpha1.HsmProfile{usb("a", "n1.example.com"), usb("b", "n1.example.com")}
	for _, tc := range []struct {
		name     string
		profiles []v1alpha1.HsmProfile
		index    int
	}{
		{"stored pair without serials, unchanged", pair, -1},
		{"stored pair, one gets a serial", []v1alpha1.HsmProfile{serialUSB("a", "n1.example.com", "0012345678"), usb("b", "n1.example.com")}, 1},
		{"stored pair, both get serials", []v1alpha1.HsmProfile{
			serialUSB("a", "n1.example.com", "0012345678"), serialUSB("b", "n1.example.com", "0012345679")}, -1},
		{"stored pair, a new profile on its node with all serials", []v1alpha1.HsmProfile{serialUSB("a", "n1.example.com", "0012345678"),
			serialUSB("b", "n1.example.com", "0012345679"), serialUSB("c", "n1.example.com", "0012345680")}, -1},
		{"stored pair, another profile on its node without serials", append(slices.Clone(pair), serialUSB("c", "n1.example.com", "0012345679")), 0},
		{"stored pair, one replaced by a new profile", []v1alpha1.HsmProfile{usb("a", "n1.example.com"), usb("c", "n1.example.com")}, 0},
		{"stored pair, a new pair on another node", append(slices.Clone(pair), usb("c", "n2.example.com"), usb("d", "n2.example.com")), 2},
		{"stored pair, duplicate serial", []v1alpha1.HsmProfile{serialUSB("a", "n1.example.com", "0012345678"), serialUSB("b", "n1.example.com", "0012345678")}, 0},
		{"stored pair, serial with a dash", []v1alpha1.HsmProfile{serialUSB("a", "n1.example.com", "0012-345678"), usb("b", "n1.example.com")}, 0},
	} {
		err := hsm.Validate(spec(tc.profiles...), pair)
		if tc.index < 0 {
			if err != nil {
				t.Errorf("%s: valid profiles refused: %v", tc.name, err)
			}
			continue
		}
		var invalid *hsm.InvalidProfile
		if !errors.As(err, &invalid) || invalid.Index != tc.index || invalid.Field != "serial" {
			t.Errorf("%s: error %#v, want profile %d field serial", tc.name, err, tc.index)
		}
	}
}

func TestUSBSerialStaysOnceSet(t *testing.T) {
	stored := []v1alpha1.HsmProfile{serialUSB("a", "n1.example.com", "0012345678"), serialUSB("b", "n1.example.com", "0012345679")}
	for _, tc := range []struct {
		name     string
		profiles []v1alpha1.HsmProfile
		index    int
	}{
		{"pair with serials, unchanged", stored, -1},
		{"pair with serials, one serial cleared", []v1alpha1.HsmProfile{usb("a", "n1.example.com"), stored[1]}, 0},
		{"pair with serials, both serials cleared", []v1alpha1.HsmProfile{usb("a", "n1.example.com"), usb("b", "n1.example.com")}, -1},
		{"pair with serials, both cleared and a new profile on its node", []v1alpha1.HsmProfile{
			usb("a", "n1.example.com"), usb("b", "n1.example.com"), usb("c", "n1.example.com")}, 0},
		{"single profile, serial cleared", []v1alpha1.HsmProfile{usb("a", "n1.example.com")}, -1},
	} {
		err := hsm.Validate(spec(tc.profiles...), stored)
		if tc.index < 0 {
			if err != nil {
				t.Errorf("%s: valid profiles refused: %v", tc.name, err)
			}
			continue
		}
		var invalid *hsm.InvalidProfile
		if !errors.As(err, &invalid) || invalid.Index != tc.index || invalid.Field != "serial" {
			t.Errorf("%s: error %#v, want profile %d field serial", tc.name, err, tc.index)
		}
	}
}

func TestUSBSerials(t *testing.T) {
	for _, tc := range []struct {
		name     string
		profiles []v1alpha1.HsmProfile
		index    int
		field    string
	}{
		{"one profile without serial", []v1alpha1.HsmProfile{usb("a", "n1.example.com")}, -1, ""},
		{"one profile with serial", []v1alpha1.HsmProfile{serialUSB("a", "n1.example.com", "0012345678")}, -1, ""},
		{"one profile per node", []v1alpha1.HsmProfile{usb("a", "n1.example.com"), usb("b", "n2.example.com")}, -1, ""},
		{"two serials on a node", []v1alpha1.HsmProfile{
			serialUSB("a", "n1.example.com", "0012345678"), serialUSB("b", "n1.example.com", "0012345679")}, -1, ""},
		{"two on a node without serials", []v1alpha1.HsmProfile{usb("a", "n1.example.com"), usb("b", "n1.example.com")}, 0, "serial"},
		{"two on a node, one without serial", []v1alpha1.HsmProfile{
			serialUSB("a", "n1.example.com", "0012345678"), usb("b", "n1.example.com")}, 1, "serial"},
		{"duplicate serial on a node", []v1alpha1.HsmProfile{
			serialUSB("a", "n1.example.com", "0012345678"), serialUSB("b", "n1.example.com", "0012345678")}, 0, "serial"},
		{"duplicate serial on two nodes", []v1alpha1.HsmProfile{
			serialUSB("a", "n1.example.com", "0012345678"), serialUSB("b", "n2.example.com", "0012345678")}, 0, "serial"},
		{"duplicate serial but for leading zeros", []v1alpha1.HsmProfile{
			serialUSB("a", "n1.example.com", "0012345678"), serialUSB("b", "n1.example.com", "12345678")}, 0, "serial"},
		{"duplicate all-zero serial", []v1alpha1.HsmProfile{
			serialUSB("a", "n1.example.com", "0"), serialUSB("b", "n1.example.com", "000")}, 0, "serial"},
		{"serial with a dash", []v1alpha1.HsmProfile{serialUSB("a", "n1.example.com", "0012-345678")}, 0, "serial"},
		{"serial with a space", []v1alpha1.HsmProfile{serialUSB("a", "n1.example.com", "0012 345678")}, 0, "serial"},
		{"serial with upper-case letters", []v1alpha1.HsmProfile{serialUSB("a", "n1.example.com", "0012ABC")}, 0, "serial"},
		{"serial with lower-case letters", []v1alpha1.HsmProfile{serialUSB("a", "n1.example.com", "0012abc")}, 0, "serial"},
		{"serial too long", []v1alpha1.HsmProfile{serialUSB("a", "n1.example.com", strings.Repeat("1", 33))}, 0, "serial"},
		{"network with serial", []v1alpha1.HsmProfile{{Name: "a", Kind: "network", Vendor: "softhsm", Serial: "0012345678"}}, 0, "serial"},
	} {
		err := hsm.Validate(spec(tc.profiles...), nil)
		if tc.index < 0 {
			if err != nil {
				t.Errorf("%s: valid profiles refused: %v", tc.name, err)
			}
			continue
		}
		var invalid *hsm.InvalidProfile
		if !errors.As(err, &invalid) || invalid.Index != tc.index || invalid.Field != tc.field || invalid.Reason == "" {
			t.Errorf("%s: error %#v, want profile %d field %s", tc.name, err, tc.index, tc.field)
		}
	}
}
