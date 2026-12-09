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
// only when every key that can unlock it is a TPM key. A STATE volume with a key that is neither a TPM nor a node key
// is an error, never reported as a TPM.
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

// keyEncryption returns how the STATE volume with keys is protected, by its weakest key: one node key among them
// unlocks the volume without the TPM.
func keyEncryption(keys []block.EncryptionKey) (string, error) {
	if len(keys) == 0 {
		return EncryptionNone, nil
	}
	// Talos unlocks with a slot's static or KMS key before its TPM, so a TPM in the same slot does not count.
	if slices.ContainsFunc(keys, func(k block.EncryptionKey) bool {
		return k.KeyStatic != nil || k.KeyKMS != nil || (k.KeyTPM == nil && k.KeyNodeID == nil)
	}) {
		return "", errors.New("the STATE volume has a key that is neither a TPM nor a node key")
	}
	if slices.ContainsFunc(keys, func(k block.EncryptionKey) bool { return k.KeyNodeID != nil }) {
		return EncryptionNodeKey, nil
	}
	return EncryptionTPM, nil
}
