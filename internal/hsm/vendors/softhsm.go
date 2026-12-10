package vendors

import v1alpha1 "github.com/OmniTrustILM/appliance-ng/api/v1alpha1"

// softHSM is the software token for tests: its release-pinned image needs no files, settings or endpoint.
var softHSM = Vendor{
	Name:       v1alpha1.HsmVendorSoftHSM,
	ModulePath: ModulePath,
}
