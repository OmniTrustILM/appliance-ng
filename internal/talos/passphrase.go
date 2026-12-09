package talos

import (
	"errors"

	configdoc "github.com/siderolabs/talos/pkg/machinery/config/config"
	"github.com/siderolabs/talos/pkg/machinery/config/types/block"
	"github.com/siderolabs/talos/pkg/machinery/constants"

	"github.com/OmniTrustILM/appliance-ng/internal/diskkey"
)

// VolumeKinds are the kinds of the documents RecoveryPassphrase reads.
var VolumeKinds = []string{block.VolumeConfigKind, block.UserVolumeConfigKind}

// RecoveryPassphrase returns the recovery passphrase in key slot diskkey.Slot of the EPHEMERAL and data volumes of
// docs, a node's running volume documents, which must agree; the zero Passphrase when neither holds one, as on a node
// installed before its volumes were encrypted. No error quotes the documents.
func RecoveryPassphrase(docs []configdoc.Document) (diskkey.Passphrase, error) {
	var ephemeral, data string
	for _, doc := range docs {
		switch d := doc.(type) {
		case *block.VolumeConfigV1Alpha1:
			if d.MetaName == constants.EphemeralPartitionLabel {
				ephemeral = recoveryKey(d.EncryptionSpec)
			}
		case *block.UserVolumeConfigV1Alpha1:
			if d.MetaName == dataVolumeName {
				data = recoveryKey(d.EncryptionSpec)
			}
		}
	}
	switch {
	case ephemeral == "" && data == "":
		return diskkey.Passphrase{}, nil
	case ephemeral != data:
		return diskkey.Passphrase{}, errors.New("the EPHEMERAL and data volumes do not hold the same recovery passphrase")
	}
	return diskkey.Parse(ephemeral)
}

// recoveryKey returns the static key in the recovery slot of spec, "" without one.
func recoveryKey(spec block.EncryptionSpec) string {
	for _, key := range spec.EncryptionKeys {
		if key.KeySlot == diskkey.Slot && key.KeyStatic != nil {
			return key.KeyStatic.KeyData
		}
	}
	return ""
}
