package hsm_test

import (
	"io/fs"
	"reflect"
	"testing"
	"testing/fstest"

	appsv1 "k8s.io/api/apps/v1"
	"sigs.k8s.io/yaml"

	"github.com/OmniTrustILM/appliance-ng/addons"
	v1alpha1 "github.com/OmniTrustILM/appliance-ng/api/v1alpha1"
	addonpass "github.com/OmniTrustILM/appliance-ng/internal/addons"
	"github.com/OmniTrustILM/appliance-ng/internal/hsm"
)

// pluginArgs returns the arguments of the generic device plugin as the add-on pass applies it with the profiles.
func pluginArgs(t *testing.T, profiles ...v1alpha1.HsmProfile) []string {
	t.Helper()
	data, err := fs.ReadFile(addonpass.Patched(addons.FS, hsm.DevicePluginPatches(profiles)), "generic-device-plugin.yaml")
	if err != nil {
		t.Fatal(err)
	}
	ds := &appsv1.DaemonSet{}
	if err := yaml.Unmarshal(data, ds); err != nil {
		t.Fatal(err)
	}
	return ds.Spec.Template.Spec.Containers[0].Args
}

const genericDevice = `name: yubihsm
groups:
  - count: 1
    usb:
      - vendor: "1050"
        product: "0030"
`

func TestDevicePluginWithoutSerialsIsTheAddon(t *testing.T) {
	want := []string{"--device", genericDevice}
	for _, profiles := range [][]v1alpha1.HsmProfile{nil, {usb("a", "n1.example.com"), network("b", "")}} {
		if patches := hsm.DevicePluginPatches(profiles); patches != nil {
			t.Errorf("profiles %v: patches %v, want none", profiles, patches)
		}
		if got := pluginArgs(t, profiles...); !reflect.DeepEqual(got, want) {
			t.Errorf("profiles %v: args %q, want %q", profiles, got, want)
		}
	}
}

func TestDevicePluginOffersADevicePerSerial(t *testing.T) {
	got := pluginArgs(t, serialUSB("b", "n1.example.com", "0012345679"), network("c", ""),
		serialUSB("a", "n1.example.com", "0012345678"), serialUSB("d", "n2.example.com", "0012345678"))
	want := []string{
		"--device", genericDevice,
		"--device", `{"name":"yubihsm-0012345678","groups":[{"count":1,"usb":[{"vendor":"1050","product":"0030","serial":"0012345678"}]}]}`,
		"--device", `{"name":"yubihsm-0012345679","groups":[{"count":1,"usb":[{"vendor":"1050","product":"0030","serial":"0012345679"}]}]}`,
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("args %q, want %q", got, want)
	}
}

// TestDevicePluginMatchesTheZeroPaddedUSBSerial matches a YubiHSM by the ten digits it reports over USB, while the
// resource keeps the serial as entered.
func TestDevicePluginMatchesTheZeroPaddedUSBSerial(t *testing.T) {
	got := pluginArgs(t, serialUSB("a", "n1.example.com", "39220263"), serialUSB("b", "n2.example.com", "123456789012"),
		serialUSB("c", "n3.example.com", "00039220263"))
	want := []string{
		"--device", genericDevice,
		"--device", `{"name":"yubihsm-00039220263","groups":[{"count":1,"usb":[{"vendor":"1050","product":"0030","serial":"0039220263"}]}]}`,
		"--device", `{"name":"yubihsm-123456789012","groups":[{"count":1,"usb":[{"vendor":"1050","product":"0030","serial":"123456789012"}]}]}`,
		"--device", `{"name":"yubihsm-39220263","groups":[{"count":1,"usb":[{"vendor":"1050","product":"0030","serial":"0039220263"}]}]}`,
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("args %q, want %q", got, want)
	}
}

// TestDevicePluginPatchRefusesAnotherPod fails the add-on rather than guess which container is the plugin.
func TestDevicePluginPatchRefusesAnotherPod(t *testing.T) {
	patches := hsm.DevicePluginPatches([]v1alpha1.HsmProfile{serialUSB("a", "n1.example.com", "0012345678")})
	for name, containers := range map[string]string{
		"two containers":      "[{name: a}, {name: b}]",
		"container a string":  "[a]",
		"args not strings":    "[{name: plugin, args: [{a: b}]}]",
		"containers a string": "plugin",
	} {
		files := fstest.MapFS{"a.yaml": {Data: []byte("apiVersion: apps/v1\nkind: DaemonSet\nmetadata: {name: generic-device-plugin, namespace: kube-system}\n" +
			"spec: {template: {spec: {containers: " + containers + "}}}\n")}}
		if _, err := fs.ReadFile(addonpass.Patched(files, patches), "a.yaml"); err == nil {
			t.Errorf("%s: patched, want an error", name)
		}
	}
}
