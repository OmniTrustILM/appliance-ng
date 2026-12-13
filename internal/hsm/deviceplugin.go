package hsm

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	v1alpha1 "github.com/OmniTrustILM/appliance-ng/api/v1alpha1"
	"github.com/OmniTrustILM/appliance-ng/internal/addons"
)

// The YubiHSM 2's USB vendor and product IDs, as the generic device plugin takes them.
const (
	yubiHSMVendor  = "1050"
	yubiHSMProduct = "0030"
)

// usbSerialWidth is the digits of a YubiHSM serial over USB: it reports the serial on its label as ten zero-padded digits.
const usbSerialWidth = 10

// usbSerial is the serial as the YubiHSM reports it over USB.
func usbSerial(serial string) string {
	digits := trimZeros(serial)
	return strings.Repeat("0", max(0, usbSerialWidth-len(digits))) + digits
}

// pluginDevice is a device of the generic device plugin's --device argument.
type pluginDevice struct {
	Name   string        `json:"name"`
	Groups []pluginGroup `json:"groups"`
}

type pluginGroup struct {
	Count int         `json:"count"`
	USB   []pluginUSB `json:"usb"`
}

type pluginUSB struct {
	Vendor  string `json:"vendor"`
	Product string `json:"product"`
	Serial  string `json:"serial"`
}

// DevicePluginPatches returns the patch that adds to the generic device plugin, besides the add-on's device of any
// YubiHSM, the device of each serial the USB profiles name, which only the YubiHSM of that serial matches by the
// zero-padded serial it reports over USB; none when they name no serial. A change of the serials rolls the plugin out.
func DevicePluginPatches(profiles []v1alpha1.HsmProfile) []addons.Patch {
	var serials []string
	for _, p := range profiles {
		if p.Kind == v1alpha1.HsmKindUSB && p.Serial != "" {
			serials = append(serials, p.Serial)
		}
	}
	if len(serials) == 0 {
		return nil
	}
	slices.Sort(serials)
	serials = slices.Compact(serials)
	return []addons.Patch{{Kind: "DaemonSet", Namespace: "kube-system", Name: "generic-device-plugin", Apply: func(obj map[string]any) error {
		return addDevices(obj, serials)
	}}}
}

// addDevices adds a --device argument for each serial to the plugin container of the DaemonSet obj.
func addDevices(obj map[string]any, serials []string) error {
	containers, _, err := unstructured.NestedSlice(obj, "spec", "template", "spec", "containers")
	if err != nil {
		return err
	}
	if len(containers) != 1 {
		return fmt.Errorf("%d containers, want the plugin alone", len(containers))
	}
	plugin, ok := containers[0].(map[string]any)
	if !ok {
		return errors.New("the plugin container is not an object")
	}
	args, _, err := unstructured.NestedStringSlice(plugin, "args")
	if err != nil {
		return err
	}
	for _, serial := range serials {
		// A device of strings and numbers always marshals.
		device, _ := json.Marshal(pluginDevice{Name: serialDevice(serial), Groups: []pluginGroup{{
			Count: 1, USB: []pluginUSB{{Vendor: yubiHSMVendor, Product: yubiHSMProduct, Serial: usbSerial(serial)}},
		}}})
		args = append(args, "--device", string(device))
	}
	// args is a field of plugin itself, which takes it without an error.
	_ = unstructured.SetNestedStringSlice(plugin, args, "args")
	return unstructured.SetNestedSlice(obj, containers, "spec", "template", "spec", "containers")
}
