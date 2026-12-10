package vendors

import (
	"net"

	v1alpha1 "github.com/OmniTrustILM/appliance-ng/api/v1alpha1"
)

const (
	nShieldModulePrefix = "module_"
	nShieldDefaultPort  = "9004"
)

// nShield is the Entrust nShield Connect: the client enrols with the appliance at host:port, authenticated by its
// pinned ESN and KNETI hash, using the uploaded Security World files.
var nShield = Vendor{
	Name: v1alpha1.HsmVendorNShield,
	Files: []FileSpec{
		{Name: "world", Required: true, Description: "The Security World file."},
		{Name: nShieldModulePrefix + "<ESN>", Prefix: nShieldModulePrefix, Required: true,
			Description: "The module file of the appliance, named after its ESN."},
		{Name: "softcard_<hash>", Prefix: "softcard_", Description: "A softcard file, one per softcard the provider uses."},
		{Name: "cardlist", Description: "The list of operator cards the client accepts."},
	},
	Settings: []Setting{
		setting("host", "NSHIELD_HOST", true, hostPattern, "the host name or IPv4 address of the appliance"),
		withDefault(setting("port", "NSHIELD_PORT", false, portPattern, "a TCP port from 1 to 65535"), nShieldDefaultPort),
		setting("esn", "NSHIELD_ESN", true, `^[0-9A-F]{4}-[0-9A-F]{4}-[0-9A-F]{4}$`,
			"the electronic serial number of the appliance, such as 1234-ABCD-5678"),
		setting("knetiHash", "NSHIELD_KNETI_HASH", true, `^[0-9a-fA-F]{40}$`,
			"the KNETI hash of the appliance, 40 hexadecimal digits"),
	},
	ModulePath:    ModulePath,
	ImageRequired: true,
	Arch:          "amd64",
	endpoints:     nShieldAppliance,
}

// nShieldAppliance requires the module file of the appliance the ESN setting names and returns the appliance.
func nShieldAppliance(files map[string][]byte, settings map[string]string) ([]endpoint, error) {
	module := nShieldModulePrefix + settings["esn"]
	if len(files[module]) == 0 {
		return nil, fileError(module, "is required: the module file of the appliance with the ESN %s", settings["esn"])
	}
	port := settings["port"]
	if port == "" {
		port = nShieldDefaultPort
	}
	return []endpoint{{address: net.JoinHostPort(settings["host"], port), label: "the nShield at the host and port settings"}}, nil
}

func withDefault(s Setting, value string) Setting {
	s.Default = value
	return s
}
