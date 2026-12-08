package talos

import (
	"errors"
	"slices"

	configdoc "github.com/siderolabs/talos/pkg/machinery/config/config"
	"github.com/siderolabs/talos/pkg/machinery/config/types/block"
	"github.com/siderolabs/talos/pkg/machinery/constants"
)

// How a node's volumes are protected, as VolumeEncryption names it.
const (
	// EncryptionTPM seals the volumes to the node's TPM.
	EncryptionTPM = "tpm"
	// EncryptionNodeKey seals them with a key derived from the node's identity, which a copy of the virtual disk
	// does not protect against.
	EncryptionNodeKey = "node-key"
	// EncryptionNone leaves the volumes unencrypted.
	EncryptionNone = "none"
)

// VolumeEncryption returns how the STATE volume of docs, a node's running volume documents, is protected: by a TPM
// key only when that is the key of its configuration. A STATE volume with a key of another kind is an error, never
// reported as a TPM.
func VolumeEncryption(docs []configdoc.Document) (string, error) {
	for _, doc := range docs {
		state, ok := doc.(*block.VolumeConfigV1Alpha1)
		if !ok || state.MetaName != constants.StatePartitionLabel {
			continue
		}
		return keyEncryption(state.EncryptionSpec.EncryptionKeys)
	}
	return EncryptionNone, nil
}

// keyEncryption returns how the STATE volume with keys is protected: a TPM key in slot 0 wins over a node key there.
func keyEncryption(keys []block.EncryptionKey) (string, error) {
	if len(keys) == 0 {
		return EncryptionNone, nil
	}
	if slices.ContainsFunc(keys, func(k block.EncryptionKey) bool { return k.KeySlot == 0 && k.KeyTPM != nil }) {
		return EncryptionTPM, nil
	}
	if slices.ContainsFunc(keys, func(k block.EncryptionKey) bool { return k.KeySlot == 0 && k.KeyNodeID != nil }) {
		return EncryptionNodeKey, nil
	}
	return "", errors.New("the STATE volume is sealed with a key that is neither a TPM nor a node key")
}
