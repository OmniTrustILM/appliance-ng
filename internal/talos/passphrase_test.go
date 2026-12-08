package talos

import (
	"strings"
	"testing"

	configdoc "github.com/siderolabs/talos/pkg/machinery/config/config"
	"github.com/siderolabs/talos/pkg/machinery/config/configloader"
	"github.com/siderolabs/talos/pkg/machinery/config/types/block"

	"github.com/OmniTrustILM/appliance-ng/internal/diskkey"
	"github.com/OmniTrustILM/appliance-ng/internal/machineconfig"
)

// volumeDocuments returns the volume documents of a configuration generated with p.
func volumeDocuments(t *testing.T, p diskkey.Passphrase) []configdoc.Document {
	t.Helper()
	return volumeDocumentsWith(t, machineconfig.Input{Passphrase: p})
}

// volumeDocumentsWith returns the volume documents of a configuration generated with in.
func volumeDocumentsWith(t *testing.T, in machineconfig.Input) []configdoc.Document {
	t.Helper()
	in.ClusterName, in.NodeIP, in.InstallerImage = "ilm", "10.0.2.15", "installer:v1"
	out, err := machineconfig.Generate(in)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := configloader.NewFromBytes(out)
	if err != nil {
		t.Fatal(err)
	}
	var docs []configdoc.Document
	for _, doc := range cfg.Documents() {
		if doc.Kind() == block.VolumeConfigKind || doc.Kind() == block.UserVolumeConfigKind {
			docs = append(docs, doc)
		}
	}
	return docs
}

func TestRecoveryPassphraseReadsTheGeneratedSlot(t *testing.T) {
	p, err := diskkey.New()
	if err != nil {
		t.Fatal(err)
	}
	got, err := RecoveryPassphrase(volumeDocuments(t, p))
	if err != nil || got.Reveal() != p.Reveal() {
		t.Fatalf("RecoveryPassphrase = %v, %v; want the generated passphrase", got, err)
	}
}

func TestRecoveryPassphraseOfAnUnencryptedNode(t *testing.T) {
	ephemeral := block.NewVolumeConfigV1Alpha1()
	ephemeral.MetaName = "EPHEMERAL"
	data := block.NewUserVolumeConfigV1Alpha1()
	data.MetaName = "data"
	got, err := RecoveryPassphrase([]configdoc.Document{ephemeral, data})
	if err != nil || !got.IsZero() {
		t.Errorf("RecoveryPassphrase = %v, %v; want none", got, err)
	}
}

func TestRecoveryPassphraseRefusesMismatchedSlots(t *testing.T) {
	p, err := diskkey.New()
	if err != nil {
		t.Fatal(err)
	}
	docs := volumeDocuments(t, p)
	for _, doc := range docs {
		if d, ok := doc.(*block.UserVolumeConfigV1Alpha1); ok {
			d.EncryptionSpec.EncryptionKeys = d.EncryptionSpec.EncryptionKeys[:1]
		}
	}
	if _, err := RecoveryPassphrase(docs); err == nil {
		t.Error("a data volume without the EPHEMERAL volume's passphrase was accepted")
	}

	other := volumeDocuments(t, p)
	for _, doc := range other {
		if d, ok := doc.(*block.UserVolumeConfigV1Alpha1); ok {
			d.EncryptionSpec.EncryptionKeys[1].KeyStatic.KeyData = "not-a-passphrase"
		}
	}
	_, err = RecoveryPassphrase(other)
	if err == nil || strings.Contains(err.Error(), p.Reveal()) || strings.Contains(err.Error(), "not-a-passphrase") {
		t.Errorf("mismatched passphrases: %v", err)
	}
}
