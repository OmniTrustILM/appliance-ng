package machineconfig

import (
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/OmniTrustILM/appliance-ng/internal/diskkey"
	"github.com/OmniTrustILM/appliance-ng/internal/release"
	blockapi "github.com/siderolabs/talos/pkg/machinery/api/resource/definitions/block"
	"github.com/siderolabs/talos/pkg/machinery/cel"
	"github.com/siderolabs/talos/pkg/machinery/cel/celenv"
	"github.com/siderolabs/talos/pkg/machinery/config/configloader"
	"github.com/siderolabs/talos/pkg/machinery/config/configpatcher"
	"github.com/siderolabs/talos/pkg/machinery/config/types/block"
	"github.com/siderolabs/talos/pkg/machinery/config/types/cri"
	"github.com/siderolabs/talos/pkg/machinery/config/types/k8s"
	"github.com/siderolabs/talos/pkg/machinery/config/types/network"
	"github.com/siderolabs/talos/pkg/machinery/config/types/runtime"
	"github.com/siderolabs/talos/pkg/machinery/config/types/runtime/extensions"

	"github.com/OmniTrustILM/appliance-ng/api/v1alpha1"
)

const testInstaller = "registry.example/installer:v1.14.5"

// testPassphrase is the recovery passphrase of the generated test configurations.
var testPassphrase = func() diskkey.Passphrase {
	p, err := diskkey.Parse("7K3QM-ABCDE-FGHJK-MNPQR-STVWX-YZ012")
	if err != nil {
		panic(err)
	}
	return p
}()

func testInput() Input {
	return Input{ClusterName: "ilm", NodeIP: "10.0.2.15", InstallerImage: testInstaller, HostName: "ilm-node", Passphrase: testPassphrase}
}

// mustGenerate generates the configuration of in, with testPassphrase unless in names one.
func mustGenerate(t *testing.T, in Input) []byte {
	t.Helper()

	if in.Passphrase.IsZero() {
		in.Passphrase = testPassphrase
	}

	out, err := Generate(in)
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}

	return out
}

func TestGenerateIsUniquePerCall(t *testing.T) {
	load := func() (k8sCA, osCA string) {
		cfg, err := configloader.NewFromBytes(mustGenerate(t, testInput()))
		if err != nil {
			t.Fatal(err)
		}

		for _, doc := range cfg.Documents() {
			if ca, ok := doc.(*k8s.KubeAPIServerCAConfigV1Alpha1); ok {
				k8sCA = string(ca.IssuingCA().Crt)
			}
		}

		return k8sCA, string(cfg.Machine().Security().IssuingCA().Crt)
	}

	k1, o1 := load()
	k2, o2 := load()

	if k1 == "" || o1 == "" {
		t.Fatal("empty CA")
	}

	if k1 == k2 {
		t.Error("Kubernetes CA is reused between calls")
	}

	if o1 == o2 {
		t.Error("OS CA is reused between calls")
	}
}

func TestGenerateContainsApplianceDocuments(t *testing.T) {
	cfg, err := configloader.NewFromBytes(mustGenerate(t, testInput()))
	if err != nil {
		t.Fatal(err)
	}

	found := map[string]bool{}
	volumeMax, volumeMin := map[string]uint64{}, map[string]uint64{}

	for _, doc := range cfg.Documents() {
		found[doc.Kind()] = true

		switch d := doc.(type) {
		case *runtime.UnattendedInstallConfigV1Alpha1:
			if d.Installer.Image != testInstaller {
				t.Errorf("installer image = %q", d.Installer.Image)
			}
		case *k8s.KubeProxyConfigV1Alpha1:
			if d.Enabled() {
				t.Error("kube-proxy must be disabled")
			}
		case *k8s.KubeNodeConfigV1Alpha1:
			if _, ok := d.Labels()["node-role.kubernetes.io/control-plane"]; !ok {
				t.Error("control-plane role label missing")
			}

			if len(d.Taints()) != 0 {
				t.Errorf("unexpected taints %v", d.Taints())
			}
		case *k8s.KubeClusterConfigV1Alpha1:
			if got := d.ClusterEndpointConfig.String(); got != "https://10.0.2.15:6443" {
				t.Errorf("endpoint = %s", got)
			}
		case *network.TimeSyncConfigV1Alpha1:
			if d.TimeBootTimeout != 30*time.Second {
				t.Errorf("time sync boot timeout = %s", d.TimeBootTimeout)
			}
		case *cri.ImageCacheConfigV1Alpha1:
			if d.LocalConfig.ConfigEnabled == nil || !*d.LocalConfig.ConfigEnabled {
				t.Error("local image cache must be enabled")
			}
		case *block.VolumeConfigV1Alpha1:
			volumeMax[d.MetaName] = d.ProvisioningSpec.ProvisioningMaxSize.Value()
			volumeMin[d.MetaName] = d.ProvisioningSpec.ProvisioningMinSize.Value()
		case *block.UserVolumeConfigV1Alpha1:
			volumeMax[d.MetaName] = d.ProvisioningSpec.ProvisioningMaxSize.Value()
			volumeMin[d.MetaName] = d.ProvisioningSpec.ProvisioningMinSize.Value()
		}
	}

	for _, kind := range []string{
		"TimeSyncConfig", "ImageCacheConfig", "UnattendedInstallConfig", "UserVolumeConfig", "KubeProxyConfig", "KubeClusterConfig",
	} {
		if !found[kind] {
			t.Errorf("document %s missing", kind)
		}
	}

	const gib = 1 << 30

	for name, want := range map[string][2]uint64{
		"EPHEMERAL":  {0, 24 * gib},
		"IMAGECACHE": {8 * gib, 8 * gib},
		"data":       {8 * gib, 0},
	} {
		if volumeMin[name] != want[0] || volumeMax[name] != want[1] {
			t.Errorf("volume %s min/max = %d/%d, want %d/%d", name, volumeMin[name], volumeMax[name], want[0], want[1])
		}
	}

	if found["KubeFlannelCNIConfig"] {
		t.Error("KubeFlannelCNIConfig must be removed")
	}

	if !cfg.Machine().Type().IsControlPlane() {
		t.Error("not a control plane")
	}
}

func TestGenerateKeepsDefaultPodSubnet(t *testing.T) {
	cfg, err := configloader.NewFromBytes(mustGenerate(t, testInput()))
	if err != nil {
		t.Fatal(err)
	}

	for _, doc := range cfg.Documents() {
		if d, ok := doc.(*k8s.KubeNetworkConfigV1Alpha1); ok {
			if len(d.NetworkPodSubnets) != 1 || d.NetworkPodSubnets[0].String() != "10.244.0.0/16" {
				t.Errorf("pod subnets = %v", d.NetworkPodSubnets)
			}

			return
		}
	}

	t.Error("KubeNetworkConfig missing")
}

func TestGenerateSyncsImageLayers(t *testing.T) {
	cfg, err := configloader.NewFromBytes(mustGenerate(t, testInput()))
	if err != nil {
		t.Fatal(err)
	}

	for _, doc := range cfg.Documents() {
		if d, ok := doc.(*cri.CRICustomizationConfigV1Alpha1); ok {
			content := d.Content()
			if !strings.Contains(content, `[plugins."io.containerd.cri.v1.images"]`) ||
				!strings.Contains(content, "image_pull_with_sync_fs = true") {
				t.Errorf("CRI customization %q does not sync image layers:\n%s", d.Name(), content)
			}

			return
		}
	}

	t.Error("CRICustomizationConfig missing")
}

func TestGenerateEnablesTalosAPIAccess(t *testing.T) {
	out := mustGenerate(t, testInput())

	if strings.Contains(string(out), "kubernetesTalosAPIAccess") {
		t.Error("machine.features.kubernetesTalosAPIAccess conflicts with KubeTalosAPIAccessConfig")
	}

	cfg, err := configloader.NewFromBytes(out)
	if err != nil {
		t.Fatal(err)
	}

	access := cfg.K8sTalosAPIAccessConfig()
	if access == nil {
		t.Fatal("KubeTalosAPIAccessConfig missing")
	}

	if got := access.AllowedRoles(); !slices.Equal(got, []string{"os:admin"}) {
		t.Errorf("allowed roles = %v", got)
	}

	if got := access.AllowedKubernetesNamespaces(); !slices.Equal(got, []string{"appliance-system"}) {
		t.Errorf("allowed namespaces = %v", got)
	}
}

func TestGenerateRejectsUnusableNodeIP(t *testing.T) {
	for _, ip := range []string{"169.254.3.3", "127.0.0.1", "0.0.0.0", "fd00::1", "2001:db8::5", "not-an-ip", ""} {
		in := testInput()
		in.NodeIP = ip

		if _, err := Generate(in); err == nil {
			t.Errorf("NodeIP %q accepted", ip)
		}
	}
}

func TestGenerateRequiresInstallerImage(t *testing.T) {
	in := testInput()
	in.InstallerImage = ""

	if _, err := Generate(in); err == nil {
		t.Error("empty installer image accepted")
	}
}

func TestDiskSelectorMatchesFirstSuitableDisk(t *testing.T) {
	const gb = 1000 * 1000 * 1000

	tests := []struct {
		name string
		disk *blockapi.DiskSpec
		want bool
	}{
		{"virtio 50GB", disk("/dev/vda", 50*gb, "virtio", false, false), true},
		{"sata 100GB", disk("/dev/sda", 100*gb, "sata", true, false), true},
		{"nvme 512GB", disk("/dev/nvme0n1", 512*gb, "nvme", false, false), true},
		{"too small", disk("/dev/vdb", 40*gb, "virtio", false, false), false},
		{"usb", disk("/dev/sdb", 64*gb, "usb", false, false), false},
		{"read-only", disk("/dev/sdc", 64*gb, "sata", false, true), false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := diskSelectorMatches(tt.disk)
			if err != nil {
				t.Fatal(err)
			}

			if got != tt.want {
				t.Errorf("match = %v, want %v", got, tt.want)
			}
		})
	}
}

func disk(path string, size uint64, transport string, rotational, readonly bool) *blockapi.DiskSpec {
	return &blockapi.DiskSpec{DevPath: path, Size: size, Transport: transport, Rotational: rotational, Readonly: readonly}
}

func TestGenerateQuotesInstallerImage(t *testing.T) {
	in := testInput()
	in.InstallerImage = `registry.example/inst"aller: x:v1`

	cfg, err := configloader.NewFromBytes(mustGenerate(t, in))
	if err != nil {
		t.Fatal(err)
	}

	for _, doc := range cfg.Documents() {
		if d, ok := doc.(*runtime.UnattendedInstallConfigV1Alpha1); ok && d.Installer.Image != in.InstallerImage {
			t.Errorf("installer image = %q", d.Installer.Image)
		}
	}
}

func TestMetalMode(t *testing.T) {
	var mode metalMode

	if mode.String() != "metal" || !mode.RequiresInstall() || mode.InContainer() {
		t.Errorf("unexpected mode %s", mode)
	}
}

// TestWriteSample writes one generated configuration with a static network for validation with talosctl, only
// when asked to.
func TestWriteSample(t *testing.T) {
	path := os.Getenv("MACHINECONFIG_OUT")
	if path == "" {
		t.Skip("MACHINECONFIG_OUT not set")
	}

	if err := os.WriteFile(path, mustGenerate(t, staticInput()), 0o600); err != nil {
		t.Fatal(err)
	}
}

// diskSelectorMatches evaluates the install disk selector against one disk.
func diskSelectorMatches(disk *blockapi.DiskSpec) (bool, error) {
	expr := cel.Expression{}
	if err := expr.UnmarshalText([]byte(InstallDiskSelector)); err != nil {
		return false, err
	}

	return expr.EvalBool(celenv.DiskLocator(), map[string]any{"disk": disk, "system_disk": false})
}

func TestKubernetesVersionMatchesRelease(t *testing.T) {
	m, err := release.Load("../../release.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if got, want := strings.TrimPrefix(kubernetesVersion, "v"), strings.TrimPrefix(m.Talos.Kubernetes, "v"); got != want {
		t.Errorf("Generate uses Kubernetes %s, release.yaml pins %s", got, want)
	}
}

func TestControlPlaneImagesAreInRelease(t *testing.T) {
	m, err := release.Load("../../release.yaml")
	if err != nil {
		t.Fatal(err)
	}

	pinned := map[string]bool{}
	for _, img := range m.Images {
		pinned[img.Ref] = true
	}

	cfg, err := configloader.NewFromBytes(mustGenerate(t, testInput()))
	if err != nil {
		t.Fatal(err)
	}

	for name, ref := range map[string]string{
		"kube-apiserver":          cfg.K8sAPIServerConfig().Image(),
		"kube-controller-manager": cfg.K8sControllerManagerConfig().Image(),
		"kube-scheduler":          cfg.K8sSchedulerConfig().Image(),
		"kubelet":                 cfg.K8sKubeletConfig().Image(),
		"etcd":                    cfg.Cluster().Etcd().Image(),
		"coredns":                 cfg.K8sCoreDNSConfig().Image(),
	} {
		if !pinned[ref] {
			t.Errorf("%s image %q is not in release.yaml", name, ref)
		}
	}
}

// dataVolume returns the "data" user volume of a generated configuration.
func dataVolume(t *testing.T, in Input) *block.UserVolumeConfigV1Alpha1 {
	t.Helper()

	cfg, err := configloader.NewFromBytes(mustGenerate(t, in))
	if err != nil {
		t.Fatal(err)
	}

	for _, doc := range cfg.Documents() {
		if d, ok := doc.(*block.UserVolumeConfigV1Alpha1); ok && d.MetaName == "data" {
			return d
		}
	}

	t.Fatal("data volume missing")

	return nil
}

func dataVolumeMatches(t *testing.T, vol *block.UserVolumeConfigV1Alpha1, d *blockapi.DiskSpec, system bool) bool {
	t.Helper()

	got, err := vol.ProvisioningSpec.DiskSelectorSpec.Match.EvalBool(celenv.DiskLocator(),
		map[string]any{"disk": d, "system_disk": system})
	if err != nil {
		t.Fatal(err)
	}

	return got
}

func TestGenerateDataVolumeUncapped(t *testing.T) {
	vol := dataVolume(t, testInput())
	spec := vol.ProvisioningSpec

	if spec.ProvisioningMaxSize.Value() != 0 {
		t.Errorf("data volume maxSize = %d, want none", spec.ProvisioningMaxSize.Value())
	}

	if spec.ProvisioningMinSize.Value() != 8<<30 {
		t.Errorf("data volume minSize = %d, want 8GiB", spec.ProvisioningMinSize.Value())
	}

	if spec.ProvisioningGrow == nil || !*spec.ProvisioningGrow {
		t.Error("data volume must grow")
	}

	if !dataVolumeMatches(t, vol, disk("/dev/vda", 50<<30, "virtio", false, false), true) {
		t.Error("selector must match the system disk")
	}

	if dataVolumeMatches(t, vol, disk("/dev/vdb", 50<<30, "virtio", false, false), false) {
		t.Error("selector must not match another disk")
	}
}

func TestGenerateDataVolumeOnSecondDisk(t *testing.T) {
	in := testInput()
	in.DataDisk = "ilm-data"
	vol := dataVolume(t, in)

	bySerial := &blockapi.DiskSpec{DevPath: "/dev/vdb", Serial: "ilm-data"}
	byWWID := &blockapi.DiskSpec{DevPath: "/dev/sdb", Wwid: "ilm-data"}
	other := &blockapi.DiskSpec{DevPath: "/dev/vdc", Serial: "other"}

	for name, tt := range map[string]struct {
		disk   *blockapi.DiskSpec
		system bool
		want   bool
	}{
		"serial":      {bySerial, false, true},
		"wwid":        {byWWID, false, true},
		"other disk":  {other, false, false},
		"system disk": {bySerial, true, false},
	} {
		if got := dataVolumeMatches(t, vol, tt.disk, tt.system); got != tt.want {
			t.Errorf("%s: match = %v, want %v", name, got, tt.want)
		}
	}

	if vol.ProvisioningSpec.ProvisioningMaxSize.Value() != 0 {
		t.Error("data volume must not be capped")
	}
}

func TestGenerateQuotesDataDisk(t *testing.T) {
	in := testInput()
	in.DataDisk = `se"rial' x\`
	vol := dataVolume(t, in)

	if !dataVolumeMatches(t, vol, &blockapi.DiskSpec{Serial: in.DataDisk}, false) {
		t.Error("selector does not match the quoted ID")
	}
}

func TestNoLayer2VIPConfig(t *testing.T) {
	cfg, err := configloader.NewFromBytes(mustGenerate(t, testInput()))
	if err != nil {
		t.Fatal(err)
	}
	for _, doc := range cfg.Documents() {
		if doc.Kind() == network.Layer2VIPKind {
			t.Errorf("generated configuration has a %s; the shared address is Cilium's", doc.Kind())
		}
	}
	var endpoint, issuer string
	for _, doc := range cfg.Documents() {
		switch d := doc.(type) {
		case *k8s.KubeClusterConfigV1Alpha1:
			endpoint = d.ClusterEndpoint().String()
		case *k8s.KubeServiceAccountConfigV1Alpha1:
			issuer = d.IssuerURL()
		}
	}
	if want := Endpoint("10.0.2.15"); endpoint != want || issuer != want {
		t.Errorf("endpoint %s, issuer %s, want %s for both; an address change keeps the issuer", endpoint, issuer, want)
	}
}

// volumeEncryption returns the encryption of the STATE, EPHEMERAL and data volumes of the configuration by name.
func volumeEncryption(t *testing.T, out []byte) map[string]block.EncryptionSpec {
	t.Helper()

	cfg, err := configloader.NewFromBytes(out)
	if err != nil {
		t.Fatal(err)
	}

	specs := map[string]block.EncryptionSpec{}

	for _, doc := range cfg.Documents() {
		switch d := doc.(type) {
		case *block.VolumeConfigV1Alpha1:
			if !d.EncryptionSpec.IsZero() {
				specs[d.MetaName] = d.EncryptionSpec
			}
		case *block.UserVolumeConfigV1Alpha1:
			if !d.EncryptionSpec.IsZero() {
				specs[d.MetaName] = d.EncryptionSpec
			}
		}
	}

	return specs
}

// recoverySlot is the key slot of the recovery passphrase.
const recoverySlot = diskkey.Slot

// checkSealed reports how the volumes of out are not sealed in the mode of tpm, with the slot-0 key locked to STATE
// on EPHEMERAL and data, and the recovery passphrase p in slot 7 on EPHEMERAL and data only.
func checkSealed(t *testing.T, out []byte, tpm bool, p diskkey.Passphrase) {
	t.Helper()

	specs := volumeEncryption(t, out)
	if len(specs) != 3 {
		t.Fatalf("%d encrypted volumes, want STATE, EPHEMERAL and data", len(specs))
	}

	for name, lock := range map[string]bool{"STATE": false, "EPHEMERAL": true, "data": true} {
		keys := specs[name].Keys()
		want := 2
		if name == "STATE" {
			want = 1
		}
		if len(keys) != want {
			t.Fatalf("%s has %d keys, want %d", name, len(keys), want)
		}

		key := keys[0]
		if key.Slot() != 0 || key.Static() != nil || (key.TPM() != nil) != tpm || (key.NodeID() != nil) == tpm {
			t.Errorf("%s slot 0 key is not the key of TPM=%v", name, tpm)
		}
		if key.LockToSTATE() != lock {
			t.Errorf("%s lockToState = %v, want %v", name, key.LockToSTATE(), lock)
		}

		if tpm {
			// Omitted options bind PCR 7 too, so an empty list is what leaves the signed PCR 11 policy alone.
			if len(key.TPM().PCRs()) != 0 {
				t.Errorf("%s PCRs = %v, want the signed PCR 11 policy only", name, key.TPM().PCRs())
			}
			if !key.TPM().CheckSecurebootOnEnroll() {
				t.Errorf("%s TPM key does not check Secure Boot on enroll", name)
			}
		}

		if name == "STATE" {
			continue
		}

		// The recovery slot opens the volume offline with the passphrase alone, so it is not locked to STATE.
		recovery := keys[1]
		if recovery.Slot() != recoverySlot || recovery.Static() == nil || recovery.TPM() != nil || recovery.NodeID() != nil ||
			recovery.LockToSTATE() {
			t.Errorf("%s has no recovery passphrase in slot %d", name, recoverySlot)
		} else if string(recovery.Static().Key()) != p.Reveal() {
			t.Errorf("%s recovery slot does not hold the node's passphrase", name)
		}
	}

	// The passphrase is in the two recovery slots and nowhere else.
	if n := strings.Count(string(out), p.Reveal()); n != 2 {
		t.Errorf("the passphrase appears %d times, want 2", n)
	}
}

func TestGenerateSealsStateEphemeralAndDataToTPM(t *testing.T) {
	in := testInput()
	in.Encryption = Encryption{TPM: true}
	checkSealed(t, mustGenerate(t, in), true, in.Passphrase)

	if got := volumeEncryptionKept(t, in); got != "" {
		t.Error(got)
	}
}

// volumeEncryptionKept reports provisioning settings the encryption patch must not lose.
func volumeEncryptionKept(t *testing.T, in Input) string {
	t.Helper()

	vol := dataVolume(t, in)
	if vol.ProvisioningSpec.ProvisioningMinSize.Value() != 8<<30 || vol.ProvisioningSpec.ProvisioningGrow == nil {
		return "data volume lost its provisioning"
	}

	return ""
}

func TestGenerateFallsBackToNodeKeyWithoutTPM(t *testing.T) {
	in := testInput()
	checkSealed(t, mustGenerate(t, in), false, in.Passphrase)
}

// TestGenerateNeverEmbedsKeyMaterial: the only key material is the recovery passphrase, in slot 7 of EPHEMERAL and
// data; STATE, whose key configuration Talos copies in plaintext to META, never holds a static key.
func TestGenerateNeverEmbedsKeyMaterial(t *testing.T) {
	for _, tpm := range []bool{true, false} {
		in := testInput()
		in.Encryption = Encryption{TPM: tpm}
		out := mustGenerate(t, in)

		if n := strings.Count(string(out), "static:"); n != 2 {
			t.Errorf("TPM=%v: %d static keys, want the two recovery slots", tpm, n)
		}

		for name, spec := range volumeEncryption(t, out) {
			for _, key := range spec.Keys() {
				if key.Static() != nil && (name == "STATE" || key.Slot() != recoverySlot) {
					t.Errorf("TPM=%v: %s holds a static key in slot %d", tpm, name, key.Slot())
				}
			}
		}
	}
}

func TestGenerateRequiresPassphrase(t *testing.T) {
	in := testInput()
	in.Passphrase = diskkey.Passphrase{}

	if _, err := Generate(in); err == nil {
		t.Error("a configuration without the recovery passphrase was generated")
	}
}

func TestGeneratePassphraseUniquePerNode(t *testing.T) {
	seen := map[string]bool{}
	for range 2 {
		p, err := diskkey.New()
		if err != nil {
			t.Fatal(err)
		}
		in := testInput()
		in.Passphrase = p
		specs := volumeEncryption(t, mustGenerate(t, in))
		got := string(specs["data"].Keys()[1].Static().Key())
		if seen[got] {
			t.Error("two nodes share a recovery passphrase")
		}
		seen[got] = true
	}
}

// TestGenerateEncryptsJoinConfiguration: a joining node seals its volumes in the cluster's configuration in its own
// mode, with its own passphrase, and keeps the rest of the configuration.
func TestGenerateEncryptsJoinConfiguration(t *testing.T) {
	_, bundle := firstNode(t)
	for _, role := range []v1alpha1.NodeRole{v1alpha1.NodeRoleVoting, v1alpha1.NodeRoleWorker} {
		for _, tpm := range []bool{true, false} {
			joined, err := Join(bundle, joinInput(role))
			if err != nil {
				t.Fatal(err)
			}
			marked, _, err := WithJoinRequest(joined)
			if err != nil {
				t.Fatal(err)
			}

			out, err := Generate(Input{Join: marked, Encryption: Encryption{TPM: tpm}, Passphrase: testPassphrase})
			if err != nil {
				t.Fatalf("%s TPM=%v: %v", role, tpm, err)
			}
			checkSealed(t, out, tpm, testPassphrase)

			cfg, err := configloader.NewFromBytes(out)
			if err != nil {
				t.Fatal(err)
			}
			if len(documents[*extensions.ServiceConfigV1Alpha1](cfg)) != 1 || cfg.Machine().Type().IsControlPlane() != (role == v1alpha1.NodeRoleVoting) {
				t.Errorf("%s TPM=%v: the join request or the role was lost", role, tpm)
			}
			if vol := documents[*block.UserVolumeConfigV1Alpha1](cfg); len(vol) != 1 || vol[0].ProvisioningSpec.ProvisioningGrow == nil {
				t.Errorf("%s TPM=%v: the data volume lost its provisioning", role, tpm)
			}
		}
	}
}

// joinWithForeignEncryption is a join configuration that already encrypts its volumes: a TPM key in a slot of its
// own on STATE, and a static key in slot 0 and the recovery slot on data.
const joinWithForeignEncryption = `apiVersion: v1alpha1
kind: VolumeConfig
name: STATE
encryption:
  provider: luks2
  keys:
    - slot: 3
      tpm: {}
---
apiVersion: v1alpha1
kind: UserVolumeConfig
name: data
encryption:
  provider: luks2
  keys:
    - slot: 0
      static:
        passphrase: foreign
    - slot: 7
      static:
        passphrase: foreign
`

// TestGenerateReplacesJoinEncryption: the joining node's encryption replaces whatever the join configuration
// carries, so a foreign TPM key never survives the node-key mode and no slot collides.
func TestGenerateReplacesJoinEncryption(t *testing.T) {
	_, bundle := firstNode(t)
	joined, err := Join(bundle, joinInput(v1alpha1.NodeRoleWorker))
	if err != nil {
		t.Fatal(err)
	}
	marked, _, err := WithJoinRequest(joined)
	if err != nil {
		t.Fatal(err)
	}
	foreign, err := configpatcher.LoadPatch([]byte(joinWithForeignEncryption))
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := configloader.NewFromBytes(marked)
	if err != nil {
		t.Fatal(err)
	}
	patched, err := configpatcher.Apply(configpatcher.WithConfig(cfg), []configpatcher.Patch{foreign})
	if err != nil {
		t.Fatal(err)
	}
	withForeign, err := patched.Bytes()
	if err != nil {
		t.Fatal(err)
	}

	for _, tpm := range []bool{true, false} {
		out, err := Generate(Input{Join: withForeign, Encryption: Encryption{TPM: tpm}, Passphrase: testPassphrase})
		if err != nil {
			t.Fatalf("TPM=%v: %v", tpm, err)
		}
		checkSealed(t, out, tpm, testPassphrase)
		if strings.Contains(string(out), "foreign") {
			t.Errorf("TPM=%v: the join configuration's keys survived", tpm)
		}
		loaded, err := configloader.NewFromBytes(out)
		if err != nil {
			t.Fatal(err)
		}
		if vol := documents[*block.UserVolumeConfigV1Alpha1](loaded); len(vol) != 1 || vol[0].ProvisioningSpec.ProvisioningGrow == nil {
			t.Errorf("TPM=%v: the data volume lost its provisioning", tpm)
		}
	}
}

func TestGenerateRefusesJoinConfigurationWithoutPassphraseOrNotLoading(t *testing.T) {
	_, bundle := firstNode(t)
	joined, err := Join(bundle, joinInput(v1alpha1.NodeRoleWorker))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Generate(Input{Join: joined}); err == nil {
		t.Error("a join configuration was encrypted without the recovery passphrase")
	}
	if _, err := Generate(Input{Join: []byte("secret: not a configuration"), Passphrase: testPassphrase}); err == nil ||
		strings.Contains(err.Error(), "secret") {
		t.Errorf("a configuration that does not load: %v", err)
	}
}

// TestJoinConfigDoesNotEncryptVolumes: the cluster's encryption patch stays out of a joining node's configuration,
// because the node adds the encryption of its own volumes.
func TestJoinConfigDoesNotEncryptVolumes(t *testing.T) {
	_, bundle := firstNode(t)
	for _, role := range []v1alpha1.NodeRole{v1alpha1.NodeRoleVoting, v1alpha1.NodeRoleWorker} {
		t.Run(string(role), func(t *testing.T) {
			cfg := mustJoin(t, bundle, joinInput(role))
			volumes := documents[*block.VolumeConfigV1Alpha1](cfg)
			userVolumes := documents[*block.UserVolumeConfigV1Alpha1](cfg)
			// Without these the loops below would pass on a configuration that lost its volumes.
			if !slices.ContainsFunc(volumes, func(v *block.VolumeConfigV1Alpha1) bool { return v.MetaName == "EPHEMERAL" }) {
				t.Error("the configuration has no EPHEMERAL volume to check")
			}
			if len(userVolumes) != 1 || userVolumes[0].MetaName != "data" {
				t.Errorf("%d user volumes, want the one data volume", len(userVolumes))
			}
			for _, vol := range volumes {
				if !vol.EncryptionSpec.IsZero() {
					t.Errorf("volume %s of a joining %s is encrypted", vol.MetaName, role)
				}
			}
			for _, vol := range userVolumes {
				if !vol.EncryptionSpec.IsZero() {
					t.Errorf("user volume %s of a joining %s is encrypted", vol.MetaName, role)
				}
			}
		})
	}
}
