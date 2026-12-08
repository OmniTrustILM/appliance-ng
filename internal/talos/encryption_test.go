package talos

import (
	"testing"

	configdoc "github.com/siderolabs/talos/pkg/machinery/config/config"
	"github.com/siderolabs/talos/pkg/machinery/config/types/block"

	"github.com/OmniTrustILM/appliance-ng/internal/diskkey"
	"github.com/OmniTrustILM/appliance-ng/internal/machineconfig"
)

func stateWith(keys ...block.EncryptionKey) []configdoc.Document {
	state := block.NewVolumeConfigV1Alpha1()
	state.MetaName = "STATE"
	state.EncryptionSpec.EncryptionKeys = keys
	return []configdoc.Document{state}
}

var tpmKey = block.EncryptionKey{KeySlot: 0, KeyTPM: &block.EncryptionKeyTPM{}}

func TestVolumeEncryptionFollowsTheStateKey(t *testing.T) {
	p, err := diskkey.New()
	if err != nil {
		t.Fatal(err)
	}
	generated := func(tpm bool) []configdoc.Document {
		return volumeDocumentsWith(t, machineconfig.Input{Passphrase: p, Encryption: machineconfig.Encryption{TPM: tpm}})
	}
	for name, tc := range map[string]struct {
		docs []configdoc.Document
		want string
	}{
		"generated with a TPM":             {generated(true), EncryptionTPM},
		"generated without a TPM":          {generated(false), EncryptionNodeKey},
		"no STATE document":                {nil, EncryptionNone},
		"STATE without encryption":         {stateWith(), EncryptionNone},
		"a TPM and a node key":             {stateWith(tpmKey, block.EncryptionKey{KeySlot: 1, KeyNodeID: &block.EncryptionKeyNodeID{}}), EncryptionNodeKey},
		"a node key and a TPM":             {stateWith(block.EncryptionKey{KeySlot: 0, KeyNodeID: &block.EncryptionKeyNodeID{}}, block.EncryptionKey{KeySlot: 1, KeyTPM: &block.EncryptionKeyTPM{}}), EncryptionNodeKey},
		"a node key and a TPM in one slot": {stateWith(block.EncryptionKey{KeySlot: 0, KeyNodeID: &block.EncryptionKeyNodeID{}, KeyTPM: &block.EncryptionKeyTPM{}}), EncryptionNodeKey},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := VolumeEncryption(tc.docs)
			if err != nil || got != tc.want {
				t.Errorf("VolumeEncryption = %q, %v; want %q", got, err, tc.want)
			}
		})
	}
}

func TestVolumeEncryptionNeverClaimsATPMForAnotherKey(t *testing.T) {
	for name, keys := range map[string][]block.EncryptionKey{
		"static":                             {{KeySlot: 0, KeyStatic: &block.EncryptionKeyStatic{KeyData: "x"}}},
		"kms":                                {{KeySlot: 0, KeyKMS: &block.EncryptionKeyKMS{}}},
		"empty":                              {{KeySlot: 0}},
		"a TPM and a static key":             {tpmKey, {KeySlot: diskkey.Slot, KeyStatic: &block.EncryptionKeyStatic{KeyData: "x"}}},
		"a TPM and a static key in one slot": {{KeySlot: 0, KeyTPM: &block.EncryptionKeyTPM{}, KeyStatic: &block.EncryptionKeyStatic{KeyData: "x"}}},
		"a TPM and a KMS key in one slot":    {{KeySlot: 0, KeyTPM: &block.EncryptionKeyTPM{}, KeyKMS: &block.EncryptionKeyKMS{}}},
	} {
		t.Run(name, func(t *testing.T) {
			if got, err := VolumeEncryption(stateWith(keys...)); err == nil {
				t.Errorf("VolumeEncryption = %q, nil; want an error for a key that is neither TPM nor node key", got)
			}
		})
	}
}
