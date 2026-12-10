package release

import (
	"fmt"
	"strings"
)

// brokerImageMarker is in the repository of every image that contains the otpki PKCS#11 broker.
const brokerImageMarker = "pkcs11-sidecar-"

// CheckBrokerLicence fails when m ships an image with the otpki PKCS#11 broker and declares no licence for it; a blank
// declaration is none.
func CheckBrokerLicence(m *Manifest) error {
	if m.Hsm != nil && strings.TrimSpace(m.Hsm.BrokerLicense) != "" {
		return nil
	}
	var broker []string
	for _, img := range m.Images {
		repository, _, _ := strings.Cut(img.Ref, "@")
		if i := strings.LastIndex(repository, ":"); i > strings.LastIndex(repository, "/") {
			repository = repository[:i]
		}
		if strings.Contains(repository, brokerImageMarker) {
			broker = append(broker, repository)
		}
	}
	if len(broker) == 0 {
		return nil
	}
	return fmt.Errorf("the release ships %s, which contain the otpki PKCS#11 broker, and declares no licence for it: set hsm.brokerLicense to its licence file or SPDX identifier",
		strings.Join(broker, ", "))
}
