// Package appliance holds the release manifest and the bundle signing key the appliance binaries are built with.
package appliance

import (
	"bytes"
	// embed is imported for the go:embed directives below.
	_ "embed"
	"fmt"

	"filippo.io/age"
)

// ReleaseManifest is the content of release.yaml.
//
//go:embed release.yaml
var ReleaseManifest []byte

// CosignPublicKey is the content of cosign.pub, the public key update bundles are signed with.
//
//go:embed cosign.pub
var CosignPublicKey []byte

// SupportPublicKey is the content of support.age.pub, the age X25519 key support bundles are encrypted to.
//
//go:embed support.age.pub
var SupportPublicKey []byte

// SupportRecipient returns the recipient support bundles are encrypted to; nil, nil when support.age.pub is empty.
func SupportRecipient() (age.Recipient, error) {
	return parseSupportRecipient(SupportPublicKey)
}

func parseSupportRecipient(data []byte) (age.Recipient, error) {
	key := string(bytes.TrimSpace(data))
	if key == "" {
		return nil, nil
	}
	r, err := age.ParseX25519Recipient(key) //nolint:staticcheck // the support key uses the X25519 format
	if err != nil {
		return nil, fmt.Errorf("parse support.age.pub: %w", err)
	}
	return r, nil
}
