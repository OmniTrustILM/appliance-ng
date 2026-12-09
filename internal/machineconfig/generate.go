// Package machineconfig generates the Talos machine configuration of the appliance node.
package machineconfig

import (
	"bytes"
	"embed"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"text/template"

	"github.com/siderolabs/talos/pkg/machinery/config"
	"github.com/siderolabs/talos/pkg/machinery/config/configloader"
	"github.com/siderolabs/talos/pkg/machinery/config/configpatcher"
	"github.com/siderolabs/talos/pkg/machinery/config/container"
	"github.com/siderolabs/talos/pkg/machinery/config/generate"
	"github.com/siderolabs/talos/pkg/machinery/config/generate/secrets"
	"github.com/siderolabs/talos/pkg/machinery/config/machine"
	"github.com/siderolabs/talos/pkg/machinery/config/types/block"
	"github.com/siderolabs/talos/pkg/machinery/constants"

	"github.com/OmniTrustILM/appliance-ng/internal/diskkey"
	"github.com/OmniTrustILM/appliance-ng/internal/nodeconfig"
)

// kubernetesVersion is the Kubernetes version of the generated cluster.
const kubernetesVersion = constants.DefaultKubernetesVersion

// InstallDiskSelector matches the disks the node may install to: writable, not a CD-ROM, not USB, at least 45 GB.
// The installer takes the first disk it matches.
const InstallDiskSelector = `!disk.readonly && !disk.cdrom && disk.transport != "usb" && disk.size >= 45u * GB`

//go:embed patches/*.yaml
var patchFS embed.FS

var patchTemplates = template.Must(template.ParseFS(patchFS, "patches/*.yaml"))

// Input describes the node to generate the configuration for. Handover and Passphrase carry secrets: an Input is never
// logged.
type Input struct {
	ClusterName    string
	NodeIP         string
	InstallerImage string
	// HostName is the fully qualified host name of the node; empty keeps the name Talos chooses.
	HostName string
	// Link is the interface that holds the node address; it gets the static address.
	Link string
	// Address is the static node address; the zero Prefix keeps the address DHCP delivers. NodeIP must be its address.
	Address netip.Prefix
	// Gateway is the default gateway of the static address.
	Gateway netip.Addr
	// DNS lists the name servers; empty keeps the ones Talos uses.
	DNS []netip.Addr
	// NTP lists the time servers, host names or addresses; empty keeps the Talos default.
	NTP []string
	// Proxy is the outbound HTTP proxy, if any.
	Proxy *Proxy
	// Mirrors are the addresses of the voting nodes, whose zot the node reaches past the proxy.
	Mirrors []netip.Addr
	// DataDisk is the serial, else the WWID, of the empty disk that holds the data volume; empty puts the data volume
	// on the system disk, behind the other volumes.
	DataDisk string
	// Encryption is how the node seals its volumes; Generate always encrypts them.
	Encryption Encryption
	// Passphrase is the node's recovery passphrase, generated on the node, which opens its EPHEMERAL and data volumes
	// offline; Generate requires it.
	Passphrase diskkey.Passphrase
	// Handover is the content of the hand-over file mounted into the firstboot service, if any.
	Handover []byte
	// Join is a cluster's configuration for the node, with the join request; when set, Generate returns it with the
	// node's volume encryption and the other fields but Encryption and Passphrase are unused.
	Join []byte
}

// Encryption chooses the key that seals the STATE, EPHEMERAL and data volumes of a new node.
type Encryption struct {
	// TPM seals the volumes to the TPM under the signed PCR policy; otherwise a key derived from the node identity
	// seals them.
	TPM bool
}

// The modes an Encryption is recorded in.
const (
	ModeTPM     = "tpm"
	ModeNodeKey = "node-key"
)

// Mode returns the name of the encryption mode.
func (e Encryption) Mode() string {
	if e.TPM {
		return ModeTPM
	}
	return ModeNodeKey
}

// Proxy is the outbound HTTP proxy of the node and its services.
type Proxy = nodeconfig.Proxy

// apiServerPort is the port of the Kubernetes API server on every voting node and on the cluster address.
const apiServerPort = "6443"

// Endpoint returns the cluster endpoint at host, an address or a DNS name: the URL of the Kubernetes API server.
func Endpoint(host string) string {
	return "https://" + net.JoinHostPort(host, apiServerPort)
}

// metalMode is the validation mode of a bare-metal node that installs itself to disk.
type metalMode struct{}

func (metalMode) String() string        { return constants.PlatformMetal }
func (metalMode) RequiresInstall() bool { return true }
func (metalMode) InContainer() bool     { return false }

// Generate returns a new single-node control-plane machine configuration with fresh secrets, or with Join set the
// cluster's configuration of a joining node; either seals the node's volumes.
func Generate(in Input) ([]byte, error) {
	if in.Passphrase.IsZero() {
		return nil, errors.New("the recovery passphrase is required")
	}

	if in.Join != nil {
		return encryptJoin(in)
	}

	addr, err := netip.ParseAddr(in.NodeIP)
	if err != nil || !usableNodeAddress(addr) {
		return nil, fmt.Errorf("node address %q is not a global unicast IPv4 address", in.NodeIP)
	}

	if in.InstallerImage == "" {
		return nil, errors.New("installer image is required")
	}

	if err := checkNetwork(in, addr); err != nil {
		return nil, err
	}

	bundle, err := secrets.NewBundle(secrets.NewClock(), config.TalosVersionCurrent)
	if err != nil {
		return nil, fmt.Errorf("generate secrets: %w", err)
	}

	// The service-account issuer is set from this endpoint and stays when the endpoint moves to the cluster address.
	input, err := generate.NewInput(in.ClusterName, Endpoint(addr.String()), kubernetesVersion,
		generate.WithSecretsBundle(bundle),
		generate.WithAllowSchedulingOnControlPlanes(true),
	)
	if err != nil {
		return nil, fmt.Errorf("prepare input: %w", err)
	}

	base, err := input.Config(machine.TypeControlPlane)
	if err != nil {
		return nil, fmt.Errorf("generate configuration: %w", err)
	}

	patches, err := loadPatches(in, func(string) bool { return true })
	if err != nil {
		return nil, err
	}

	nodePatches, err := nodePatches(in)
	if err != nil {
		return nil, err
	}

	patches = append(patches, nodePatches...)

	// The node runs the control plane, so the patch holds the timings of the kubelet and the controller manager.
	timings, err := configpatcher.LoadPatch(nodeconfig.NodeDetectionPatch(base.Documents(), true))
	if err != nil {
		return nil, fmt.Errorf("load node detection patch: %w", err)
	}

	patches = append(patches, timings)

	patched, err := configpatcher.Apply(configpatcher.WithConfig(base), patches)
	if err != nil {
		return nil, fmt.Errorf("apply patches: %w", err)
	}

	cfg, err := patched.Config()
	if err != nil {
		return nil, fmt.Errorf("read patched configuration: %w", err)
	}

	out, err := encodeValid(cfg)
	if err != nil {
		return nil, err
	}

	slog.Info("generated machine configuration", "endpoint", Endpoint(addr.String()), "installer", in.InstallerImage)

	return out, nil
}

// loadPatches renders the embedded patches whose file name take accepts in file name order and loads them as
// strategic merge patches.
func loadPatches(in Input, take func(name string) bool) ([]configpatcher.Patch, error) {
	templates := slices.DeleteFunc(patchTemplates.Templates(), func(t *template.Template) bool { return !take(t.Name()) })
	slices.SortFunc(templates, func(a, b *template.Template) int { return strings.Compare(a.Name(), b.Name()) })

	params := struct {
		InstallerImage, DiskSelector, DataSelector, Passphrase string
		RecoverySlot                                           int
		TPM                                                    bool
	}{in.InstallerImage, InstallDiskSelector, dataSelector(in.DataDisk), in.Passphrase.Reveal(), diskkey.Slot, in.Encryption.TPM}
	patches := make([]configpatcher.Patch, 0, len(templates))

	for _, tmpl := range templates {
		var rendered bytes.Buffer
		if err := tmpl.Execute(&rendered, params); err != nil {
			return nil, fmt.Errorf("render patch %s: %w", tmpl.Name(), err)
		}

		patch, err := configpatcher.LoadPatch(rendered.Bytes())
		if err != nil {
			return nil, fmt.Errorf("load patch %s: %w", tmpl.Name(), err)
		}

		patches = append(patches, patch)
	}

	return patches, nil
}

// encryptJoin returns the cluster's configuration in.Join with the encryption of the joining node's volumes. No error
// quotes the configuration, which holds the cluster's secrets.
func encryptJoin(in Input) ([]byte, error) {
	cfg, err := configloader.NewFromBytes(in.Join)
	if err != nil {
		return nil, errors.New("the join configuration does not load")
	}

	cleared, err := withoutVolumeEncryption(cfg)
	if err != nil {
		return nil, errors.New("the join configuration does not take the volume encryption")
	}

	patches, err := loadPatches(in, func(name string) bool { return slices.Contains(newNodeTemplates, name) })
	if err != nil {
		return nil, err
	}

	patched, err := configpatcher.Apply(configpatcher.WithConfig(cleared), patches)
	if err != nil {
		return nil, errors.New("the join configuration does not take the volume encryption")
	}

	out, err := patched.Config()
	if err != nil {
		return nil, errors.New("the join configuration does not take the volume encryption")
	}

	return encodeValid(out)
}

// withoutVolumeEncryption returns a copy of cfg without the encryption of the STATE, EPHEMERAL and data volumes and
// with their provisioning kept. The encryption patch merges key lists, so keys left in place would survive it.
func withoutVolumeEncryption(cfg config.Provider) (config.Provider, error) {
	docs := cfg.Clone().Documents()
	for _, doc := range docs {
		switch d := doc.(type) {
		case *block.VolumeConfigV1Alpha1:
			if d.MetaName == constants.StatePartitionLabel || d.MetaName == constants.EphemeralPartitionLabel {
				d.EncryptionSpec = block.EncryptionSpec{}
			}
		case *block.UserVolumeConfigV1Alpha1:
			if d.MetaName == "data" {
				d.EncryptionSpec = block.EncryptionSpec{}
			}
		}
	}

	return container.New(docs...)
}

// dataSelector returns the YAML value of the disk selector of the data volume: the system disk, or the non-system
// disk whose serial or WWID is id.
func dataSelector(id string) string {
	if id == "" {
		return "system_disk"
	}

	quoted := strconv.Quote(id)

	return strconv.Quote(fmt.Sprintf("!system_disk && (disk.serial == %s || disk.wwid == %s)", quoted, quoted))
}
