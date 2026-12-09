package hsm_test

import (
	"errors"
	"reflect"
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
	if err := hsm.Validate(spec(usb("a", "n1.example.com"))); err != nil {
		t.Fatalf("valid profile refused: %v", err)
	}
	for name, p := range map[string]v1alpha1.HsmProfile{
		"no node":      usb("a", ""),
		"unknown node": usb("a", "n9.example.com"),
		"with tag":     {Name: "a", Kind: "usb", Vendor: "yubihsm", Node: "n1.example.com", NodeTag: "hsm"},
		"wrong vendor": {Name: "a", Kind: "usb", Vendor: "softhsm", Node: "n1.example.com"},
	} {
		if err := hsm.Validate(spec(p)); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
}

func TestNetworkProfileTagMustExist(t *testing.T) {
	for _, tag := range []string{"", "hsm"} {
		if err := hsm.Validate(spec(network("a", tag))); err != nil {
			t.Errorf("tag %q: %v", tag, err)
		}
	}
	for name, p := range map[string]v1alpha1.HsmProfile{
		"unknown tag":  network("a", "other"),
		"with node":    {Name: "a", Kind: "network", Vendor: "softhsm", Node: "n1.example.com"},
		"wrong vendor": {Name: "a", Kind: "network", Vendor: "yubihsm"},
		"unknown kind": {Name: "a", Kind: "serial", Vendor: "softhsm"},
	} {
		if err := hsm.Validate(spec(p)); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
}

func TestDuplicateNamesRefused(t *testing.T) {
	err := hsm.Validate(spec(usb("a", "n1.example.com"), network("a", "")))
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
	if err := hsm.Validate(spec(p)); err == nil {
		t.Error("a secretRef that is not a Secret name was accepted")
	}
	p.SecretRef = "hsm-a-pin"
	if err := hsm.Validate(spec(p)); err != nil {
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
		err := hsm.Validate(spec(tc.profiles...))
		if !errors.As(err, &invalid) || invalid.Index != tc.index || invalid.Field != tc.field || invalid.Reason == "" {
			t.Errorf("%s: error %#v, want profile %d field %s", tc.name, err, tc.index, tc.field)
		}
	}
}

func TestProviderReservedNamesRefused(t *testing.T) {
	for _, name := range []string{"liveness", "readiness"} {
		var invalid *hsm.InvalidProfile
		if err := hsm.Validate(spec(network(name, ""))); !errors.As(err, &invalid) || invalid.Field != "name" {
			t.Errorf("profile %s: error %v, want the name refused", name, err)
		}
	}
	if err := hsm.Validate(spec(network("liveness-1", ""))); err != nil {
		t.Errorf("a name starting with a reserved one was refused: %v", err)
	}
}
