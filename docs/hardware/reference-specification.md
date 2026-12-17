# Reference hardware specification

This document says what a physical server needs to run the ILM appliance. The appliance is Talos Linux v1.14.8 with
Kubernetes v1.37.1 ([release.yaml](../../release.yaml)), installed from a Secure Boot ISO. It runs as one node or as a
cluster of up to seven nodes, of which up to three are voting nodes.

Each requirement has a stable ID (R1, R2, ...), says "must" or "should", gives its reason in one sentence and links to
the code or test in this repository that it rests on, where one exists.

## Status

- **No server is validated yet.** The requirements were tested in virtual machines (QEMU with OVMF firmware, an
  emulated TPM and passed-through USB). Where a requirement has not been checked on real hardware, it says so.
- A server becomes validated when someone runs the [validation checklist](validation-checklist.md) on it and no
  "must" requirement fails. The server is then added to the table below.

### Validated servers

| Vendor | Model | Firmware version | Date | Checklist result |
|---|---|---|---|---|

## Processor

**R1. The CPU must be 64-bit x86 (amd64).**
amd64 is the reference architecture: only amd64 firmware was seen to enforce Secure Boot in testing, and the network
Utimaco and nShield sidecars, which the operator supplies, run on amd64 only. Evidence: [test/boot/vm.sh](../../test/boot/vm.sh) (Secure Boot refused on arm64),
[internal/hsm/vendors/nshield.go](../../internal/hsm/vendors/nshield.go),
[internal/hsm/vendors/utimaco.go](../../internal/hsm/vendors/utimaco.go).

The repository also builds arm64 images and boot-tests them in VMs without Secure Boot. arm64 is not a reference
architecture for physical servers. CPU virtualization extensions (Intel VT-x, AMD-V) are not needed: the appliance
runs containers, not virtual machines. The repository names no other CPU feature.

**R2. All nodes of a cluster must have the same CPU architecture.**
A node of another architecture cannot run the cluster's installer and images, so adding it is refused. Evidence:
[internal/cluster/join.go](../../internal/cluster/join.go) (`archMismatch`).

## Size

The numbers below are the size the whole platform was tested at in VMs: 4 virtual CPUs, 12 GiB of memory and a 50 GiB
disk (QEMU's `12G` and `50G`). Nothing smaller ran the whole platform, so treat them as the minimum. No larger
recommended size is measured yet: size the disk for your data.

**R3. A node must have at least 4 CPU threads.**
One node with 4 virtual CPUs ran the whole platform. Evidence: the boot test
runs every VM, alone and in a cluster, with `CPUS=4` ([test/boot/run.sh](../../test/boot/run.sh),
[test/boot/vm.sh](../../test/boot/vm.sh)).

**R4. A node must have at least 12 GiB of memory.**
One node with 12 GiB ran the whole platform. Evidence: `MEM=12G` in
[test/boot/run.sh](../../test/boot/run.sh).

**R5. The system disk must be an internal, writable disk of at least 50 GB.**
The node keeps up to 24 GiB for its own use and 8 GiB for the image cache, and the data volume takes the rest. The
installer takes the first writable disk of at least 45 GB that is not USB and not a CD-ROM, even if it holds data.
Evidence:
[internal/machineconfig/generate.go](../../internal/machineconfig/generate.go) (`InstallDiskSelector`),
[internal/machineconfig/patches/volumes.yaml](../../internal/machineconfig/patches/volumes.yaml),
[README.md](../../README.md#disk).

The repository sets no disk technology (SSD, NVMe or spinning disk) and no measured disk speed. The data volume
holds the database, the local backups and the audit log; its growth with real certificate volumes is not measured.

**R6. A second internal disk for the data volume should be empty, at least 20 GB, and have its own serial number or
WWID.**
At installation the largest such disk takes the data volume, so the system disk keeps only the node; a disk without a
unique ID, or a USB disk, is not used. Evidence: [internal/talos/datadisk.go](../../internal/talos/datadisk.go).

**R7. In a cluster, each node must meet R3 to R5, and the nodes should be of similar size.**
With three voting nodes, each holds a copy of the database, the message broker and the connection pooler, and two of
them hold a copy of Keycloak; with fewer, one copy of each runs. The Add node dialog warns when a node has fewer CPUs,
less memory or a smaller data volume than the smallest voting node; it does not check the system disk. Evidence:
[internal/cluster/sizing.go](../../internal/cluster/sizing.go),
[web/src/console/cluster/NodeSteps.tsx](../../web/src/console/cluster/NodeSteps.tsx). The three-node boot test
gives every node 4 CPUs, 12 GiB and a 50 GiB disk ([test/boot/run.sh](../../test/boot/run.sh)); no smaller cluster
node was tested.

## Firmware

**R8. The firmware must boot in UEFI mode, with legacy (CSM) boot off.**
The media boot through a signed systemd-boot loader and a signed unified kernel image, which only UEFI loads.
Evidence: [build/lib.sh](../../build/lib.sh) (`secureboot-*` imager presets),
[build/media.sh](../../build/media.sh).

**R9. UEFI Secure Boot must accept custom keys: the firmware must offer setup mode (clearing its keys), or let the
administrator add a certificate to its signature database.**
The appliance is signed with its own key, not with a key the firmware trusts out of the box. Evidence:
[build/lib.sh](../../build/lib.sh), [build/secureboot.sh](../../build/secureboot.sh). See [Key enrolment](#key-enrolment).

**R10. With Secure Boot on, the firmware must refuse a boot image not signed by an enrolled key.**
Disk encryption and the update check rely on the firmware enforcing the signature; in testing, OVMF refused a wrongly
signed ISO with "Access Denied". Evidence: `SECUREBOOT=wrongkey` in [test/boot/run.sh](../../test/boot/run.sh). Each
node's Secure Boot state is shown on the Cluster page ([internal/secureboot/state.go](../../internal/secureboot/state.go)).

**R11. The server must have a TPM 2.0, enabled in the firmware and visible to Linux as `/dev/tpmrm0`.**
A discrete TPM and a firmware TPM both qualify: the first boot only checks that the device exists. The node seals its
disk volumes to the TPM only when it has a TPM 2.0, booted the signed unified kernel image with Secure Boot on and a
PCR signing key, and could read that state; otherwise it uses a key derived from the machine identity, and the Cluster
page shows "Node key". Evidence:
[internal/firstboot/run.go](../../internal/firstboot/run.go) (`TPMPresent`, `SealingKey`),
[internal/talos/encryption.go](../../internal/talos/encryption.go). Tested with an emulated TPM only; real TPM
hardware is not verified.

**R12. The firmware should report a unique SMBIOS system UUID.**
Without TPM sealing, the disk key is derived from this UUID, and the first boot refuses an empty UUID or one in which
a single character makes up more than half. Evidence: [internal/firstboot/run.go](../../internal/firstboot/run.go) (`usableMachineUUID`).

**R13. The firmware should power the server on when power returns after a cut.**
The appliance cannot switch a server on by itself (it has no out-of-band management integration), so a node that
stays off needs someone on site or a BMC to power it on. See [Power loss](#power-loss).

## Drivers

**R14. The network card, the disk controller and the USB controller must work with the stock Talos kernel.**
The image adds no Talos system extension besides the appliance's own, so no extra driver or device firmware is
loaded. Evidence: [build/lib.sh](../../build/lib.sh) (the imager gets one `--system-extension-image`),
[build/extension.sh](../../build/extension.sh).

## Network

**R15. A node must have at least one Ethernet port with IPv4.**
The node takes its first address from DHCP, or without DHCP from the Talos dashboard
([README](../../README.md#network-without-dhcp)); setup then keeps that address (reserve it in the DHCP server) or sets
a static IPv4 address on one link. The validation checklist uses DHCP. Evidence:
[internal/machineconfig/generate.go](../../internal/machineconfig/generate.go) (`Link`, `Address`),
[README.md](../../README.md#setup-wizard). The appliance configures one link; bonds and VLANs are not configured.

**R16. For a cluster with a virtual address, the voting nodes must share one IPv4 subnet on one layer-2 segment,
with two free addresses that are host addresses of every voting node's subnet, and the switches must let a node answer ARP for those addresses.**
A voting node announces the cluster and console addresses on its own link (Cilium layer-2 announcements) and another
takes over when it fails; an address outside every voting node's subnet is refused. Evidence:
[internal/cluster/announce.go](../../internal/cluster/announce.go) (`checkSegment`). Routed networks use an external
name instead, of a load balancer or of round-robin DNS ([README.md](../../README.md#cluster-address)).

**R17. The PCI layout of a node should not change after installation.**
Network interface names follow the device's PCI position, so adding a card in front of the network card can rename it
and lose its static address. Evidence: the `EXTRA_DISK` and `USB_HOST` notes in
[test/boot/vm.sh](../../test/boot/vm.sh).

Use a trusted network segment for the first boot: until setup has installed the node, the Talos API on port 50000
accepts a configuration from anyone who can reach it ([README.md](../../README.md#first-boot)).

## Local console

**R18. A node must have a local display and keyboard, or a remote console that shows the screen, for its first
boot.**
The setup address, the certificate fingerprint and the setup code are shown only on the first virtual console.
Evidence: [README.md](../../README.md#first-boot).

## USB

**R19. The node that holds a YubiHSM 2 should give it a free USB port on an xHCI controller.**
The only tested path passes the YubiHSM 2 to the node through an xHCI controller. Evidence: `USB_HOST` in
[test/boot/vm.sh](../../test/boot/vm.sh). Not verified on a physical server.

**R20. A node should hold at most one YubiHSM 2.**
The device plugin offers every YubiHSM 2 of a node under one resource name and does not tell them apart by serial
number; several on one node were not tested. Evidence:
[addons/generic-device-plugin.yaml](../../addons/generic-device-plugin.yaml).

## Random numbers

**R21. The server should have a hardware random number source that the Linux kernel uses at boot.**
In VMs without a random number device, the first boot stalled waiting for entropy, so every test VM has one. Evidence: `virtio-rng-pci` in [test/boot/vm.sh](../../test/boot/vm.sh). Entropy at
first boot on bare metal is not verified; the checklist measures it.

## Out-of-band management

**R22. The appliance must not depend on out-of-band management.**
The appliance has no BMC or Redfish integration: it reboots and power-cycles nodes through the Talos API. Evidence:
[internal/talos/client.go](../../internal/talos/client.go) (`Reboot`, `RebootPowercycle`). A BMC's remote console can
serve R18.

## Network HSMs

**R23. Nodes that may run a Utimaco or nShield connector should be amd64 and reach the HSM over TCP.**
These vendor sidecars run on amd64 only (the SoftHSM test token also runs on arm64), and the connector's traffic leaves through the node's own address (an nShield
listens on port 9004 unless the estate changed it). Evidence:
[internal/hsm/vendors/nshield.go](../../internal/hsm/vendors/nshield.go),
[internal/hsm/vendors/utimaco.go](../../internal/hsm/vendors/utimaco.go).

## TPM behaviour

- **Firmware updates.** The volumes are sealed to the signed PCR 11 policy only, which follows the signed boot image
  and not the firmware, so a firmware update does not lock the node out. Evidence:
  [internal/machineconfig/patches/encryption.yaml](../../internal/machineconfig/patches/encryption.yaml) (`pcrs: []`).
  Not verified with a real firmware update.
- **TPM cleared or replaced.** If the TPM of a node whose Encryption is TPM is cleared in the firmware, or the TPM (or
  the main board of a firmware TPM) is replaced, the node's STATE volume can never be opened again. A "Node key" node
  does not depend on the TPM. Do not clear the TPM of an installed node. The recovery is the recovery kit
  plus a backup restored onto a fresh install, or, in a cluster, the Replace action. Evidence: `TPM_LOSS=1` in
  [test/boot/run.sh](../../test/boot/run.sh).
- **Recovery passphrase.** Each node has its own recovery passphrase in the recovery kit. It opens the EPHEMERAL and
  data volumes only, never STATE, and only offline; this is best effort, not the recovery path. Evidence:
  [internal/machineconfig/patches/encryption.yaml](../../internal/machineconfig/patches/encryption.yaml),
  [internal/diskkey](../../internal/diskkey).

## Power loss

What the firmware should do: power the server on when power returns (R13), and boot the installed disk first.

What the appliance guarantees:

- **Three voting nodes, one node loses power.** ILM answers again within 60 seconds and the console within 30
  seconds, and no acknowledged ILM write is lost: the database commits each write to a standby on another node before
  it acknowledges it. These are the README's bounds; the cluster boot test checks them by cutting a VM's power, and
  they are the acceptance criteria on hardware. Evidence:
  [README.md](../../README.md#failures), [test/boot/run.sh](../../test/boot/run.sh) (`CLUSTER=1`).
- **The whole cluster, or two of three voting nodes, lose power.** The cluster stops until enough voting nodes are
  back. A power cut of the whole cluster is not tested.
- **A single node.** The boot tests power-cycle a single node after an update and check that it comes back ready
  with data written before. A power cut in the middle of writes is not tested on a single node; the guarantee there is
  the last backup.

Not verified on physical hardware.

## Key enrolment

The Secure Boot media are built with the appliance's own signing certificate. What the build sets
([build/lib.sh](../../build/lib.sh)):

- The imager's `secureboot-iso`, `secureboot-installer` and `secureboot-metal` presets sign systemd-boot and the
  unified kernel image with the key in `SECUREBOOT_KEY_DIR`.
- The ISO carries the public certificate at `EFI/keys/uki-signing-cert.der`. From the three key files the build
  takes, the imager also makes enrolment files that set this one certificate as the platform key, the key exchange
  key and the only signature database entry. The build adds no
  well-known (Microsoft) certificates.
- The build leaves the imager's enrolment mode at its default, `if-safe`: the boot loader enrols the keys by itself
  only in a virtual machine whose firmware is in setup mode.

On a physical server, use one of the two ways below. Both are tested in VMs only.

### Automatic enrolment in setup mode

This replaces the firmware's own keys with the appliance's certificate. Boot media and firmware on add-in cards that
are signed by another key may then fail to load; the checklist checks this on each server. Find out first how the
firmware restores its default keys.

1. In the firmware setup, turn legacy (CSM) boot off.
2. Under Secure Boot, delete the platform keys or choose "reset to setup mode". The firmware is then in setup mode.
3. Boot the ISO. On a physical machine the boot loader does not enrol by itself under `if-safe`; per systemd-boot's
   documented behaviour it offers the enrolment as an entry in its boot menu. Choose that entry. If there is no such
   entry, restore the firmware's default keys before you use the manual way.
4. Make sure Secure Boot is on in the firmware setup, then boot the ISO again.
5. When setup is complete, check that the Cluster page shows Secure Boot enabled for the node.

### Manual enrolment

1. Copy `EFI/keys/uki-signing-cert.der` from the ISO to a FAT-formatted USB stick.
2. Check its fingerprint and compare it with the `Secure Boot certificate` line of the build log, or the
   `secureBoot.signingKeyFingerprint` of the release, when the release names one:

   ```bash
   openssl x509 -inform DER -in uki-signing-cert.der -noout -fingerprint -sha256
   ```

   For the PEM file of the build's key directory, `uki-signing-cert.pem`, leave out `-inform DER`.

3. In the firmware setup, turn legacy (CSM) boot off and open the Secure Boot key management.
4. Add the certificate to the signature database (db) from the USB stick.
5. Turn Secure Boot on, boot the ISO and check the Cluster page as above.

In the VM tests the certificate was enrolled as platform key, key exchange key and signature database entry
([test/boot/vm.sh](../../test/boot/vm.sh), `SECUREBOOT_ENROL`). Adding it to the signature database beside the
firmware's own keys is not verified.

## HSMs on physical hardware

### YubiHSM 2

A re-plugged USB device gets a new device number, which the running HSM pod never sees. The manager recreates the HSM
pod by itself when the device leaves and returns, when the pod cannot open its USB device, or when the token is
missing ([internal/hsm/controller.go](../../internal/hsm/controller.go)). The device-number change was seen on arm64
only. The amd64 re-test (device-number change, device access rules) is a checklist item, and the automatic recreation
has not yet run with a real device (`HSM_REPLUG=1` in [test/boot/run.sh](../../test/boot/run.sh)).

### nShield

The nShield key data (`kmdata`) sits on a node-local `local-path` volume. It is not in backups, and it pins the
connector to the node it first ran on. Removing or replacing that node is refused while the nShield profile exists
and its key data claim is bound to the node. Removing the profile keeps the claim and its key data but lifts the
refusal: a later removal or replacement of that node loses the key data.
Evidence: [internal/hsm/render_network.go](../../internal/hsm/render_network.go),
[internal/cluster/actions.go](../../internal/cluster/actions.go) (`hsmKeyDataOnNode`).

## kexec

Talos can reboot through kexec, which starts the new kernel without going through the firmware. Talos v1.14.5 skips
kexec when the node booted with Secure Boot on, and for a power-cycle reboot (`KexecPrepare` logs "kexec skipped as
secure boot is enabled"). So on the reference configuration (R9, R10) a node never reboots through kexec: neither
the Reboot action on the Cluster page nor the power-cycle reboot of the system update
([internal/talos/client.go](../../internal/talos/client.go)).

kexec is used only by nodes that boot without Secure Boot, such as VMs and nodes installed from unsigned media. No
setting in this repository changes it. Whether to keep it, or to turn it off in the machine configuration, for those
nodes is still open. In VMs on Apple's hypervisor (HVF), the ISO install sometimes freezes after kexec, and the boot
test power-cycles the VM (`unfreeze` in [test/boot/run.sh](../../test/boot/run.sh)); Linux KVM is the reference for
test results. On each server, the checklist's reboot stress test confirms that Talos skips kexec.
