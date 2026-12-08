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
		"generated with a TPM":        {generated(true), EncryptionTPM},
		"generated without a TPM":     {generated(false), EncryptionNodeKey},
		"no STATE document":           {nil, EncryptionNone},
		"STATE without encryption":    {stateWith(), EncryptionNone},
		"the recovery slot is no key": {stateWith(block.EncryptionKey{KeySlot: 0, KeyNodeID: &block.EncryptionKeyNodeID{}}, block.EncryptionKey{KeySlot: diskkey.Slot, KeyStatic: &block.EncryptionKeyStatic{KeyData: "x"}}), EncryptionNodeKey},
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
	for name, key := range map[string]block.EncryptionKey{
		"static": {KeySlot: 0, KeyStatic: &block.EncryptionKeyStatic{KeyData: "x"}},
		"kms":    {KeySlot: 0, KeyKMS: &block.EncryptionKeyKMS{}},
		"empty":  {KeySlot: 0},
	} {
		t.Run(name, func(t *testing.T) {
			if got, err := VolumeEncryption(stateWith(key)); err == nil {
				t.Errorf("VolumeEncryption = %q, nil; want an error for a key that is neither TPM nor node key", got)
			}
		})
	}
}
