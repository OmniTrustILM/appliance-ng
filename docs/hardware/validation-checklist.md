# Hardware validation checklist

This checklist decides whether a physical server can run the ILM appliance. It checks the requirements of the
[reference hardware specification](reference-specification.md) (R1, R2, ...) on one server. A server is validated
when no step that checks a "must" requirement fails, and the results are added to the specification's
[validated servers](reference-specification.md#validated-servers) table. A step that checks only "should"
requirements, or needs equipment you do not have (a second and third server, an HSM), may be recorded as "not tested"
with a note. The refusal of an image signed by another key (R10, item 2) must be tested.

No server has been validated yet. Items 1 to 3 have been run in virtual machines; each of them has an "On a VM" part
that someone new to the project can run to see the expected results before touching real hardware. The other items
need real hardware and have not been run on any yet.

Each item has a stable number, its purpose with the requirement IDs it checks, its prerequisites, and numbered steps.
Every step has an action or a command and the result to expect. Write down what you see in the
[results](#results) table; anything that differs from the expected result is a finding.

## Before you start

You need:

- The server, with a local display and keyboard or a remote console (R18), and a network segment you trust, with a
  DHCP server (R15). Until a node is set up, its Talos API on port 50000 accepts a configuration from anyone who can
  reach it ([README](../../README.md#first-boot)).
- A workstation with a browser, `talosctl` **v1.14.5**, `age`, `curl`, `openssl` and `jq`. The `talosctl` client must
  be exactly the Talos version of the release ([release.yaml](../../release.yaml)); other versions may fail to read
  the node. Check it:

  ```bash
  talosctl version --client --short
  ```

  Expected: the output names `v1.14.5`.
- `kubectl` for items 7 and 8.
- The Secure Boot ISO, see below.
- For items 9 and 10, two more servers of the same architecture that each meet R3 to R5 (R2, R7). They need not be
  validated, but a cluster of the server under test is best.
- For item 7, a YubiHSM 2 reset to its factory state. For item 8, a network HSM (Utimaco or nShield) you may use.

Placeholders: `<node-ip>` is the node's address, `<version>` the appliance version in
[release.yaml](../../release.yaml). The **Cluster access** page downloads `talosconfig.yaml` (roles **Reader** and
**Admin**) and `kubeconfig-<name>.yaml` (roles **View** and **Cluster admin**). Rename the kubeconfig to
`kubeconfig.yaml` (`mv kubeconfig-<name>.yaml kubeconfig.yaml`); the commands below use these file names.
Never write a PIN, passphrase, password or key into the results.

### The Secure Boot ISO

Releases carry no ISO ([README](../../README.md#vm-images)): build it from the release tag (or the commit under test)
on a machine with the prerequisites of [Build](../../README.md#build), plus Node.js 24 or newer with npm
([web/package.json](../../web/package.json)), `osslsigncode` ([build/installer.sh](../../build/installer.sh)) and
credentials for the private ILM registry, whose HSM connector images the image cache holds
([.github/workflows/images.yaml](../../.github/workflows/images.yaml)). Without these, ask the release signer for the
media. The Secure Boot media are signed with the keys in `SECUREBOOT_KEY_DIR` ([build/lib.sh](../../build/lib.sh)).
For a test, make throw-away keys with `talosctl`, as CI does; for a production server use the release signing key.

```bash
docker run -d --name appliance-registry -p 5005:5000 registry:2
umask 077
KEYS="$(mktemp -d)"
talosctl gen secureboot uki --output "$KEYS"
talosctl gen secureboot pcr --output "$KEYS"
SECUREBOOT_KEY_DIR="$KEYS" make images ARCH=amd64
```

Expected: `out/amd64/ilm-appliance-<version>-amd64-secureboot.iso` exists, and the build log prints the line
`Secure Boot certificate <fingerprint>, PCR key <fingerprint>`. Note both fingerprints: items 2 and 3 compare them.
`build/secureboot.sh fingerprint cert "$KEYS/uki-signing-cert.pem"` and
`build/secureboot.sh fingerprint pcr "$KEYS/pcr-signing-key.pem"` print them again. Keep `$KEYS` private, and keep
it until item 10 is done: the update must be signed with the same keys.

#### Media for the rolling update (item 10)

A node installed from these media accepts only a system update signed with the same Secure Boot and PCR keys, in a
bundle signed with a key its manager trusts ([internal/update/rolling.go](../../internal/update/rolling.go)). If you
will run item 10, install the nodes from media built as an earlier version that trusts a throw-away bundle key, and
build the system bundle of the checkout with the same `$KEYS`, as the system update test does
([test/boot/previous.sh](../../test/boot/previous.sh), [test/boot/bundle.sh](../../test/boot/bundle.sh)). This
also needs `cosign` v3 and `oras` 1.4 or newer:

```bash
BUNDLE_KEY="$(mktemp -d)"
(cd "$BUNDLE_KEY" && COSIGN_PASSWORD='' cosign generate-key-pair)
export BUNDLE_TEST_KEY="$(base64 <"$BUNDLE_KEY/cosign.pub" | tr -d '\n')" SECUREBOOT_KEY_DIR="$KEYS"
sed -i.orig 's/^version: .*/version: 0.0.0-test/' release.yaml
make images ARCH=amd64
mv release.yaml.orig release.yaml
mkdir -p out/install && cp out/amd64/ilm-appliance-0.0.0-test-amd64-secureboot.iso out/install/
make images ARCH=amd64
KIND=system COSIGN_PASSWORD='' test/boot/bundle.sh amd64 "$BUNDLE_KEY/cosign.key" out/amd64/system-update.tar
```

Expected: `out/install/ilm-appliance-0.0.0-test-amd64-secureboot.iso` (install every node from it) and
`out/amd64/system-update.tar` (item 10 uploads it) exist, and `git status` shows `release.yaml` unchanged. With media
signed by the release signing key, the system bundle of a newer release matches instead.

### A test VM (for the "On a VM" parts)

The VM is amd64 with OVMF Secure Boot firmware in setup mode (an empty variable store), a TPM 2.0 emulated by
`swtpm`, and a virtio random number device, as the boot test's [test/boot/vm.sh](../../test/boot/vm.sh) runs it.
Only amd64 firmware enforces Secure Boot in these VMs.

Hosts and packages:

- **Linux on amd64 with KVM** (the reference): `sudo apt-get install qemu-system-x86 ovmf swtpm python3-virt-firmware
  uuid-runtime` on Debian or Ubuntu. Your user must be able to write `/dev/kvm` (usually through the `kvm` group).
- **macOS on Apple silicon**: `brew install qemu swtpm coreutils`, and `virt-fw-vars` for item 2's refusal step.
  Install it in a virtual environment, because the system `pip` may refuse to install into an externally managed
  Python:
  `python3 -m venv "$HOME/ilm-venv" && "$HOME/ilm-venv/bin/pip" install virt-firmware && export PATH="$HOME/ilm-venv/bin:$PATH"`.
  There is no KVM: the amd64 VM runs under software emulation (TCG) and is slow. Recent macOS has `timeout`; on older
  versions use `gtimeout` from `coreutils` where a step says `timeout`.

Run the following in `bash` (on macOS, start `bash` first: zsh does not split `$ACCEL`). Run all "On a VM" parts in
the same `bash` session: the variables and `start_vm` exist only there. Or put the blocks below in a file and source
it in each new session. Set the firmware for your host with one of these two blocks, not both.

Linux with KVM (files of the ovmf package; the VARS file without "ms" is the empty one):

```bash
CODE=/usr/share/OVMF/OVMF_CODE_4M.secboot.fd
VARS=/usr/share/OVMF/OVMF_VARS_4M.fd
ACCEL="-accel kvm -cpu host"
```

macOS with Homebrew's qemu:

```bash
CODE="$(brew --prefix qemu)/share/qemu/edk2-x86_64-secure-code.fd"
VARS="$(brew --prefix qemu)/share/qemu/edk2-i386-vars.fd"
ACCEL="-accel tcg -cpu max"
```

Expected: `ls -l "$CODE" "$VARS"` lists both files.

Then prepare a fresh VM directory and define `start_vm`, which starts `swtpm` and QEMU with the variable store it is
given. Replace `<version>` with the version of your ISO:

```bash
ISO="$PWD/out/amd64/ilm-appliance-<version>-amd64-secureboot.iso"
VMDIR="$(mktemp -d)"
FIRST_VMDIR="$VMDIR"
export VMDIR FIRST_VMDIR
echo "$VMDIR"   # a second terminal needs this value: export VMDIR=<it>
mkdir -p "$VMDIR/tpm"
cp "$VARS" "$VMDIR/vars.fd"
qemu-img create -f qcow2 "$VMDIR/disk.qcow2" 50G
uuidgen >"$VMDIR/uuid"

start_vm() { # start_vm <vars file>: runs the VM in a window until you close it
  swtpm socket --tpm2 --tpmstate dir="$VMDIR/tpm" --ctrl type=unixio,path="$VMDIR/swtpm.sock" \
    --terminate --daemon
  qemu-system-x86_64 -name ilm-validation \
    -machine q35,smm=on $ACCEL -global driver=cfi.pflash01,property=secure,value=on \
    -smp 4 -m 12G \
    -drive if=pflash,format=raw,readonly=on,file="$CODE" \
    -drive if=pflash,format=raw,file="$1" \
    -drive if=none,id=hd0,file="$VMDIR/disk.qcow2",format=qcow2 \
    -device virtio-blk-pci,drive=hd0,bootindex=0,serial=ilm-system \
    -drive if=none,id=cd0,file="$ISO",media=cdrom,readonly=on \
    -device virtio-scsi-pci,id=scsi0 -device scsi-cd,drive=cd0,bootindex=1 \
    -netdev user,id=n0,restrict=on,hostfwd=tcp:127.0.0.1:18443-:8443,hostfwd=tcp:127.0.0.1:18444-:8444,hostfwd=tcp:127.0.0.1:15000-:50000 \
    -device virtio-net-pci,netdev=n0 \
    -device virtio-rng-pci \
    -uuid "$(cat "$VMDIR/uuid")" \
    -chardev socket,id=chrtpm,path="$VMDIR/swtpm.sock" -tpmdev emulator,id=tpm0,chardev=chrtpm \
    -device tpm-tis,tpmdev=tpm0 \
    -serial file:"$VMDIR/serial.log"
}
```

Expected: `ls "$ISO" "$VMDIR"` lists the ISO and the VM's new files.

What the options do:

- `-machine q35,smm=on` and the secure pflash: the Secure Boot firmware needs system management mode and a flash
  that only that mode can write. The first pflash is the firmware, read-only; the second is the VM's own copy of the
  empty variable store, so the firmware starts in setup mode.
- The blank disk boots first (`bootindex=0`), then the ISO: once the node is installed, the disk boots.
- `restrict=on`: the VM has no route out. The host reaches the setup wizard and console at `127.0.0.1:18443`, the
  node's status at `127.0.0.1:18444` and its Talos API at `127.0.0.1:15000`.
- `-uuid`: a unique SMBIOS system UUID (R12); QEMU's default is all zeros.
- `virtio-rng-pci`: a random number source (R21).
- The firmware writes its messages to `$VMDIR/serial.log`; the node's own output is on the VM's screen.

QEMU opens a window with the VM's screen; closing it powers the VM off. `start_vm` runs in the foreground: run the
commands of the steps in a second terminal (with the same variables), or start the VM in the background.

To run the VM without a window (on a host without a desktop, or from a script), add this line to the QEMU
command in `start_vm`, before the `-serial` line, and define `start_vm` again:

```bash
    -display vnc=127.0.0.1:0 -monitor unix:"$VMDIR/mon.sock",server,nowait -pidfile "$VMDIR/qemu.pid" \
```

Then start the VM in the background; QEMU writes its process ID to `$VMDIR/qemu.pid`:

```bash
start_vm "$VMDIR/vars.fd" &
```

Open the screen with a VNC viewer on `127.0.0.1:5900`, or take a picture of it through the QEMU monitor:

```bash
echo "screendump $VMDIR/screen.ppm" | nc -U "$VMDIR/mon.sock"
sips -s format png "$VMDIR/screen.ppm" --out "$VMDIR/screen.png"   # macOS; any image viewer opens the PPM on Linux
```

The pictures show the setup code: keep them private and out of the results. Send a key the same way, for example
`echo "sendkey alt-f1" | nc -U "$VMDIR/mon.sock"`. Power the VM off with `kill "$(cat "$VMDIR/qemu.pid")"` wherever
a step says to close its window.

Expected: the screen picture shows the VM's screen, and after the `kill` QEMU and `swtpm` are gone. Kernel
messages cover the setup lines most of the time and the lines are redrawn about once a minute, so take a picture
every few seconds for about 70 seconds and keep the one that shows them.

The VM takes 12 GB of the host's memory and 4 CPUs. Under TCG on a Mac with little memory, `-smp 2 -m 3G` was enough to reach maintenance mode (items 1 and 2), not to install.

Time: under TCG the ISO needs about 90 seconds to reach maintenance mode. Under KVM it is faster; the boot test
gives the node 3 minutes to answer. Installing and setting up the node under TCG is far slower and was not timed:
run the install part of item 3 under KVM.

To start again from scratch, power the VM off, delete `$VMDIR` and prepare a fresh one as above.

## 1. Firmware setup

**Purpose:** set the firmware up for the appliance and record what it is. Checks R1, R8, R11 (enabled), R13, R17.

**Prerequisites:** the server, its firmware setup password if one is set, the Secure Boot ISO on a USB stick or
virtual media.

1. Power on and open the firmware setup. Record the server vendor and model, the firmware (BIOS/UEFI) version and
   date, the BMC version if there is one, the CPU model and thread count, and the installed memory.
   Expected: the firmware version is shown. The CPU is amd64 (Intel or AMD 64-bit) (R1). The installed memory is at
   least 12 GiB (R4).
2. Set the boot mode to UEFI only and turn legacy boot (CSM) off.
   Expected: the setting is saved; no legacy boot option is left (R8).
3. Turn the TPM on, as TPM 2.0. Record whether it is a discrete TPM or a firmware TPM (Intel PTT, AMD fTPM) and its
   firmware version if shown.
   Expected: the TPM is enabled and shown as TPM 2.0 (R11). If the firmware offers only TPM 1.2, the item fails.
4. Set the power-on behaviour after power loss to "power on" (often called "AC power recovery" or "restore on AC
   power loss").
   Expected: the setting is saved (R13). If no such setting exists, record it as a finding.
5. Set the boot order: the internal system disk first, then the USB stick or virtual media with the ISO. Use the
   one-time boot menu to boot the ISO when an item asks for it.
   Expected: the order is saved. An installed node boots from its disk without a key press.
6. Record which disks, network ports and add-in cards the firmware lists. Do not move cards or add new ones after the
   install (R17).
   Expected: the system disk, any second disk for data (R6) and the network port to use are listed.

### On a VM

OVMF is UEFI only; QEMU sets the boot order with `bootindex`; the TPM is `swtpm`.

1. Prepare the VM as in [A test VM](#a-test-vm-for-the-on-a-vm-parts), then record the firmware's version:
   `dpkg -s ovmf | grep '^Version'` on Linux; on macOS, `brew list --versions qemu` gives the version of the qemu
   package, which carries the firmware.
   Expected: a version is printed; write it as the firmware version (on macOS, as "qemu package <version>").
2. Start the VM with a spare copy of the empty store, so that the real one stays in setup mode for item 2:
   `cp "$VARS" "$VMDIR/vars-spare.fd" && start_vm "$VMDIR/vars-spare.fd"`, and look at the window.
   Expected: the TianoCore logo shows briefly, then the ISO starts from the CD (the blank disk has nothing to boot).
   It first enrols its keys into this spare store (the serial log shows `Enrolling secure boot keys from directory:
   \loader\keys\auto`, then "Custom Secure Boot keys successfully enrolled, rebooting") and the VM restarts by
   itself; then it shows the boot menu "Talos (v1.14.5)" with a 10-second countdown. The enrolment is expected, and
   the reason for the spare store. There is no legacy boot: OVMF has no CSM (R8).
3. In a second terminal, check that the TPM emulator runs: `pgrep -lx swtpm` (`pgrep -fl swtpm` also matches QEMU,
   whose arguments name `swtpm.sock`).
   Expected: one `swtpm` process (R11).
4. Power the VM off by closing its window, and delete the spare store: `rm "$VMDIR/vars-spare.fd"`. Keep the rest
   of `$VMDIR` for item 2.
   Expected: QEMU exits and `swtpm` ends with it (`pgrep swtpm` prints nothing).

Power-on after power loss (step 4 above) has no VM equivalent.

## 2. Secure Boot key enrolment

**Purpose:** make the firmware trust the appliance's signing certificate, and only signed images. Checks R9, R10.
See [Key enrolment](reference-specification.md#key-enrolment) for what the build sets.

**Prerequisites:** item 1 done; the Secure Boot ISO; for the manual way, the certificate `EFI/keys/uki-signing-cert.der`
from the ISO, or `uki-signing-cert.pem` from the build's key directory, on a FAT-formatted USB stick; for the refusal
step, a second ISO built with other throw-away keys (see "Then, for both ways", step 4).

The build leaves the boot loader's enrolment mode at `if-safe`: it enrols the keys by itself only in a virtual
machine. On a physical server, use one of the two ways below and record which one you used.

**A. Automatic enrolment in setup mode**

Way A replaces the firmware's own keys with the appliance's certificate: boot media and firmware on add-in cards
signed by another key may no longer load. Before you start, find out how the firmware restores its default keys.

1. In the firmware setup, under Secure Boot, delete the platform key or choose "reset to setup mode" (the wording
   varies by vendor).
   Expected: the firmware reports setup mode, or Secure Boot as not active because no keys are enrolled.
2. Boot the ISO from the one-time boot menu.
   Expected: the ISO's boot menu (systemd-boot) appears and offers an entry to enrol the Secure Boot keys. If it
   does not, record it as a finding, restore the firmware's default keys, and use way B.
3. Choose the enrolment entry.
   Expected: the keys are enrolled and the server restarts.
4. In the firmware setup, turn Secure Boot on if it is not on already.
   Expected: Secure Boot is shown as enabled, in user mode.

**B. Manual enrolment**

1. Check the certificate's fingerprint on the workstation and compare it with the `Secure Boot certificate`
   fingerprint the build printed (or the `secureBoot.signingKeyFingerprint` of the release, when
   [release.yaml](../../release.yaml) names one):

   ```bash
   openssl x509 -inform DER -in uki-signing-cert.der -noout -fingerprint -sha256   # the file from the ISO
   openssl x509 -in uki-signing-cert.pem -noout -fingerprint -sha256               # the file from the key directory
   ```

   Expected: the fingerprints match.
2. In the firmware's Secure Boot key management, add the certificate from the USB stick to the signature database
   (db).
   Expected: the firmware lists the new db entry.
3. Turn Secure Boot on.
   Expected: Secure Boot is shown as enabled.

**Then, for both ways**

1. Boot the ISO and wait for the setup lines on the first virtual console (see item 3, step 1).
   Expected: the ISO boots; the firmware raises no security violation.
2. Read the security state from the workstation:

   ```bash
   talosctl get securitystate --insecure --nodes <node-ip> -o yaml
   ```

   Expected: `secureBoot: true` and `bootedWithUKI: true` (R9).
3. Check that the firmware still lists every disk and network port that item 1, step 6 recorded.
   Expected: nothing is missing. After way A, firmware on an add-in card signed by another key may fail to load; a
   missing disk controller or network card is a finding.
4. Build a second ISO with other throw-away keys: in a separate clone of the repository, run the commands of
   [The Secure Boot ISO](#the-secure-boot-iso) with a new `KEYS` directory (the build writes the same file name, so
   keep the clones apart). Boot it from the one-time boot menu. After way A, a Linux installer signed by Microsoft's
   UEFI CA also serves.
   Expected: the firmware refuses to start it, with a security violation or "Access Denied" message (R10). If it
   boots, the item fails.

### On a VM

In a VM whose firmware is in setup mode, the ISO enrols its keys by itself (`if-safe`).

1. Start the VM with the empty store prepared in item 1: `start_vm "$VMDIR/vars.fd"`.
   Expected: the boot loader enrols the appliance's certificate and the VM restarts by itself; it may show a short
   countdown in which a key press cancels the enrolment (do not press a key). The ISO then boots to maintenance mode
   and the screen shows the setup lines of item 3 (wait up to a minute: kernel messages cover them between redraws).
2. Read the security state:

   ```bash
   talosctl get securitystate --insecure --nodes 127.0.0.1:15000 -o yaml
   ```

   Expected: `secureBoot: true` and `bootedWithUKI: true`. Under TCG the node answers about 70 to 90 seconds after
   the start; until then the command fails to connect.
3. Power the VM off by closing its window: its store keeps the enrolled keys, and its disk is still blank. To check
   the refusal, use a second, fresh VM directory: make a certificate for an unrelated key and enrol it as the only
   trusted key in a fresh store (as `SECUREBOOT_ENROL` in [test/boot/vm.sh](../../test/boot/vm.sh) does):

   ```bash
   VMDIR="$(mktemp -d)"
   mkdir -p "$VMDIR/tpm"
   qemu-img create -f qcow2 "$VMDIR/disk.qcow2" 50G
   uuidgen >"$VMDIR/uuid"
   openssl req -x509 -newkey rsa:2048 -nodes -days 1 -subj /CN=unrelated-test-key -keyout /dev/null \
     -out "$VMDIR/other-cert.pem"
   cp "$VARS" "$VMDIR/vars.fd"
   OWNER=11111111-2222-3333-4444-555555555555
   virt-fw-vars --inplace "$VMDIR/vars.fd" --set-pk "$OWNER" "$VMDIR/other-cert.pem" \
     --add-kek "$OWNER" "$VMDIR/other-cert.pem" --add-db "$OWNER" "$VMDIR/other-cert.pem" --sb
   ```

   Expected: `virt-fw-vars` exits without an error. Its private key was written to `/dev/null`, so nothing can sign
   with it.
4. Run `start_vm "$VMDIR/vars.fd"`. In a second terminal (with the same `VMDIR`), repeat
   `grep -a -A1 "Access Denied" "$VMDIR/serial.log"` every few seconds, for up to 2 minutes, until it prints the
   lines below. Then try the node: `timeout 30 talosctl get securitystate --insecure --nodes 127.0.0.1:15000`.
   Expected: the lines `BdsDxe: failed to load Boot0001 "UEFI QEMU QEMU CD-ROM " ...: Access Denied` and
   `BdsDxe: No bootable option or device was found.`: the firmware refuses the CD and finds nothing else to boot.
   `talosctl` gets no answer and ends with a connection, handshake or deadline error (R10).
5. Power this VM off, delete its directory (`rm -rf "$VMDIR"`) and set `VMDIR="$FIRST_VMDIR"` again. Start the first
   VM again with `start_vm "$VMDIR/vars.fd"` for item 3.
   Expected: it boots to maintenance mode without enrolling again, because its store keeps the enrolled keys, and
   the screen shows the setup lines.

## 3. Install from the ISO

**Purpose:** install the node with Secure Boot and its volumes sealed to the TPM. Checks R3, R4, R5, R6, R9, R11,
R12, R14, R15, R18.

**Prerequisites:** item 2 done; the PCR key fingerprint from the build; a free IPv4 address for the node, or a DHCP
reservation (R15); the [setup wizard](../../README.md#setup-wizard) answers: host name, address, gateway, DNS and NTP
servers.

1. Boot the ISO and watch the first virtual console (tty1).
   Expected: within a few minutes the console shows the logo and the setup lines (R18):

   ```text
   OmniTrust ILM Appliance <version>
   Open https://<address>:8443/appliance/setup/
   Certificate SHA-256 <fingerprint>
   Setup code XXXXX-XXXXX
   ```

   The fingerprint is long and wraps over two lines. Kernel messages (for example DNS or time errors on a network
   without access to those servers) may scroll the setup lines away within seconds. Alt+F1 does not bring them back,
   and the Talos dashboard on Alt+F2 does not show them: wait, the console draws them again about every 60 seconds.
   The address comes from DHCP (R15), so the network card works with the stock kernel (R14).
2. Read the security state in maintenance mode:

   ```bash
   talosctl get securitystate --insecure --nodes <node-ip> -o yaml
   ```

   Expected: `secureBoot: true`, `bootedWithUKI: true`, and `pcrSigningKeyFingerprint` equal to the PCR key
   fingerprint of the build (its log, or `build/secureboot.sh fingerprint pcr "$KEYS/pcr-signing-key.pem"`), or to
   the release's `secureBoot.pcrKeyFingerprint`. Record the fingerprint.
3. Check the node's status, its disks, and the certificate's SHA-256 fingerprint from the workstation:

   ```bash
   curl -s http://<node-ip>:8444/status
   talosctl get disks --insecure --nodes <node-ip>
   openssl s_client -connect <node-ip>:8443 </dev/null 2>/dev/null | openssl x509 -noout -fingerprint -sha256
   ```

   Expected: the status JSON has `"state":"setup"` and `"message":"waiting for wizard part 1"` (beside `step` and
   `since`). The disks list the internal system disk with at least 50 GB (R5) and, if you use one, the empty second
   disk of at least 20 GB with a serial number or WWID (R6). The fingerprint matches the console's.
4. Open the address in a browser. Before you accept the browser's warning, open the certificate the browser shows
   and compare its SHA-256 fingerprint with the console's. Enter the setup code and answer wizard part 1 (New
   appliance) as the [README](../../README.md#setup-wizard) describes.
   Expected: the fingerprints match; the Review page lists your answers.
5. Before **Apply**: the installer takes the first writable, non-USB disk of 45 GB or more, even if it holds data.
   Disconnect any other such disk that holds data you need. Then apply.
   Expected: the node installs to its internal disk and reboots from it. After about five minutes the sign-in page
   answers at the console address: the static address if you chose one, otherwise the DHCP address.
6. Sign in and complete wizard part 2.
   Expected: the appliance reports ready; the last page shows the ILM address.
7. Open the **Cluster** page.
   Expected: the node's **Secure Boot** column reads **Enabled** and its **Encryption** column reads **TPM** (R9, R11).
   "Node key" means the node did not seal its volumes to the TPM (no TPM, no Secure Boot, or an unreadable security
   state): the item fails. The node's size shows at least 4 CPUs (R3). The memory shown is what Kubernetes can use,
   which is somewhat less than the installed memory: check R4 against the installed memory the firmware reported in
   item 1 and record the Cluster page value beside it.
8. On the **Cluster access** page, issue a talosconfig with the role **Reader**, and read the node's system UUID and
   where the data volume went:

   ```bash
   talosctl --talosconfig talosconfig.yaml -n <node-ip> get systeminformation -o yaml
   talosctl --talosconfig talosconfig.yaml -n <node-ip> get volumestatus u-data -o yaml
   ```

   Expected: a `uuid` that is not empty and in which no single character makes up more than half (R12); in a
   cluster, each node's UUID differs. The data volume's `parentLocation` is the second disk of step 3 if you used one,
   otherwise the system disk (R6). Keep the talosconfig for the next items while it is valid (up to 8 hours); issue a
   new one when it expires.
9. In ILM, create a marker object (for example a group named `validation-marker`). On the **Recovery kit** page,
   issue the recovery kit, store it and its passphrase apart, and confirm. On the **Backups** page, add a backup
   target off the node (S3, SFTP or NFS) and choose **Back up now**.
   Expected: a new local backup is listed. **Back up now** keeps it on the node; the target gets a copy on its own
   schedule. Before items 5 and 6, download this backup onto separate storage, or wait until the page shows the
   target's copy newer than it. Items 5 and 6 need the kit and this backup.

### On a VM

Continue with the VM of item 2, started again in its last step and running in maintenance mode.

1. Look at the VM's screen.
   Expected: the logo and the setup lines of step 1 above, with the address
   `https://10.0.2.15:8443/appliance/setup/` (QEMU's user network gives the guest 10.0.2.15). Kernel messages about
   DNS and NTS errors (the network has no route out) scroll them away within seconds; wait up to a minute until the
   console draws them again.
2. Read the security state:

   ```bash
   talosctl get securitystate --insecure --nodes 127.0.0.1:15000 -o yaml
   ```

   Expected: `secureBoot: true`, `bootedWithUKI: true`, and the PCR key fingerprint of the build. Record it.
3. Check the status and the certificate fingerprint on the host:

   ```bash
   curl -s http://127.0.0.1:18444/status
   openssl s_client -connect 127.0.0.1:18443 </dev/null 2>/dev/null | openssl x509 -noout -fingerprint -sha256
   ```

   Expected: JSON with `"state":"setup"` and `"message":"waiting for wizard part 1"`, and the fingerprint of the
   screen.
4. Open `https://127.0.0.1:18443/appliance/setup/` in a browser on the host, compare the certificate the browser
   shows with the screen's fingerprint, accept the warning and enter the setup code. In part 1, give the node a
   static address: `10.0.2.15` with the prefix the form offers for it (/24), gateway `10.0.2.2` and DNS server
   `10.0.2.3` (the restricted user network hands out neither by DHCP), no NTP server (Talos then uses its default),
   and a host name such as `ilm.appliance.internal`.
   Expected: the Review page lists these answers, without an NTP row.
5. Apply.
   Expected: the screen shows the install, the VM reboots and boots from its disk. Under KVM, after about five
   minutes, `https://127.0.0.1:18443/appliance/` shows the sign-in page. Under TCG this takes much longer.
6. Optional, under KVM: sign in, complete part 2 and open the Cluster page.
   Expected: Secure Boot **Enabled**, Encryption **TPM**, as the boot test checks with `SECUREBOOT=1 TPM=1`
   ([test/boot/run.sh](../../test/boot/run.sh)). The boot test allows 25 minutes to ready.

## 4. TPM seal after a firmware update

**Purpose:** show that a firmware update does not lock the node out. The volumes are sealed to the signed PCR 11
policy only ([encryption.yaml](../../internal/machineconfig/patches/encryption.yaml), `pcrs: []`). Checks
[TPM behaviour](reference-specification.md#tpm-behaviour), R9, R11.

**Prerequisites:** item 3 done; a firmware update for the server (a newer version, or the same version re-flashed if
no newer one exists); a talosconfig.

1. Record the current firmware version, the node's state on the Cluster page, and its PCR key fingerprint:

   ```bash
   talosctl --talosconfig talosconfig.yaml -n <node-ip> get securitystate -o yaml
   ```

   Expected: Secure Boot Enabled, Encryption TPM, the node ready; `secureBoot: true` and a
   `pcrSigningKeyFingerprint`, which you record.
2. Shut the node down from the **System** page (single node) or the **Cluster** page, and apply the firmware update
   with the vendor's tool or the BMC.
   Expected: the update completes; record the new version.
3. Open the firmware setup and check Secure Boot, the TPM and the boot order.
   Expected: Secure Boot is still on with the appliance's key, the TPM is on and not cleared, the disk boots first.
   Some vendors reset these on an update: record what was reset, set it back (repeat item 2 if the keys are gone),
   and never clear the TPM.
4. Boot the node.
   Expected: it boots from its disk without a prompt, opens its volumes and becomes ready; the Cluster page shows
   Secure Boot Enabled and Encryption TPM again.
5. Read the security state as in step 1.
   Expected: `secureBoot: true` and the same `pcrSigningKeyFingerprint` as in step 1.

If the node does not open its volumes after the update, do not clear the TPM. Record the finding with a photo of the
console, the output of `curl -s http://<node-ip>:8444/status`, and the firmware's Secure Boot and TPM settings.

## 5. Recovery by backup after a TPM clear

**Purpose:** show that a cleared TPM locks the node for good and that the recovery kit plus a backup restore it.
Checks [TPM behaviour](reference-specification.md#tpm-behaviour), R11. Destructive: run it on a test installation.

**Prerequisites:** item 3 done, with the Cluster page showing Encryption **TPM** for the node (a "Node key" node does
not depend on the TPM); the recovery kit, its passphrase, the marker object and the backup of item 3, step 9, off the
node; the ILM version of the backup equal to the one in the ISO. In a cluster, the recovery of a voting node is the
Replace action instead (step 6).

1. Shut the node down and, in the firmware setup, clear the TPM. Turn the TPM on again if clearing turned it off.
   Expected: the firmware reports the TPM cleared and enabled.
2. Boot the node from its disk. Once its status answers, check it and the Talos API every 10 seconds or so for at
   least 2 minutes:

   ```bash
   date; curl -s --max-time 5 http://<node-ip>:8444/status
   date; talosctl --talosconfig talosconfig.yaml -n <node-ip> version
   ```

   Expected: the status keeps saying `"message":"node stage booting"` the whole time, and `talosctl` never gets an
   answer (a timeout or connection error), because the STATE volume cannot be opened. This is the expected lock-out,
   not a failure. If the node gets no address, read the console screen instead.
3. Boot a rescue system (for example a Linux live USB stick). It must be signed by a key the firmware trusts; after
   way A of item 2 the firmware trusts only the appliance's key, so turn Secure Boot off for this boot (change nothing
   else) and turn it back on in step 4.
   Expected: the rescue system boots.
4. As root, identify the system disk and the data disk by size and serial (`lsblk -o NAME,SIZE,SERIAL,WWN`), then
   remove their partition tables so that the installer sees empty disks (`wipefs -a "$disk"` with
   `disk=/dev/<name>` for each; this does not erase the encrypted data). Turn Secure Boot back on if you turned it
   off, then boot the ISO.
   Expected: the firmware shows Secure Boot enabled, and the ISO reaches the setup lines of item 3, step 1.
5. In wizard part 1 choose **Restore from a backup**, answer it as for a new appliance and, after the reboot, sign
   in. On the restore page give the backup (uploaded or from the target) and the recovery kit with its passphrase. If
   the backup used an external database or message broker, choose a separate, disposable one, or the restore
   replaces the content of the original.
   Expected: the restore verifies the backup, shows what it holds and completes. The marker object is back in ILM,
   and the Cluster page shows Encryption TPM: the new install sealed its volumes to the cleared TPM. Issue the
   recovery kit again, as the console asks.
6. In a cluster with three voting nodes, instead of steps 3 to 5: on the Cluster page, choose **Replace** for the
   locked node, wipe its disks as in step 4, boot it from the ISO and add it again in the Add node dialog that opens.
   Replace needs the node down and the other voting nodes healthy, and is refused for the node that holds the only
   database instance or the CBOM store on the appliance ([Node actions](../../README.md#node-actions)).
   Expected: the replacement joins and the cluster is sized for three voting nodes again.

## 6. Recovery passphrase unlock (offline, best effort)

**Purpose:** show that a node's recovery passphrase opens its EPHEMERAL and data volumes offline, and that STATE has
no passphrase. This is best effort, not the recovery path. Checks
[TPM behaviour](reference-specification.md#tpm-behaviour).

**Prerequisites:** an installed node and a recovery kit issued after that node was installed or joined, with its
passphrase; a Linux live USB stick with `cryptsetup` that the firmware trusts, or Secure Boot turned off for its boot
(as in item 5, step 3); `age` and `jq` on the workstation.

1. On the workstation, show only this node's entry of the kit, without writing the decrypted kit to disk:

   ```bash
   age -d ilm-appliance-recovery-kit.tar.age | tar -xOf - disk-passphrases.json | jq '.[] | select(.node == "<host name>")'
   ```

   Expected: age asks for the kit passphrase and prints one entry with the node's host name, its `passphrase` and a
   `check` value. Read the passphrase off the screen; do not save it. No entry means the kit predates the node:
   issue the kit again.
2. Shut the node down and boot the live USB stick. Open a root shell (`sudo -i`) and list the partitions:

   ```bash
   lsblk -o NAME,SIZE,PARTLABEL,FSTYPE
   ```

   Expected: partitions labelled `STATE`, `EPHEMERAL` and `u-data` (the data volume), each of type `crypto_LUKS`.
3. Set the three partitions from that list (replace the example names), then open each read-only with the node's
   passphrase, typed at a hidden prompt, never on the command line:

   ```bash
   eph="/dev/sda5"; data="/dev/sdb1"; state="/dev/sda4"   # examples: use the names lsblk printed
   read -rs p
   printf %s "$p" | cryptsetup open --readonly --key-file=- "$eph" ephemeral
   printf %s "$p" | cryptsetup open --readonly --key-file=- "$data" data
   printf %s "$p" | cryptsetup open --readonly --key-file=- "$state" state-test
   unset p
   ```

   Expected: EPHEMERAL and data open. STATE does not open ("No key available with this passphrase"): it has no
   passphrase slot by design. `mount -o ro /dev/mapper/data /mnt && ls /mnt` lists the data volume's files (the
   audit log is in `appliance/`).
4. Unmount, close (`umount /mnt; cryptsetup close data; cryptsetup close ephemeral`), remove the stick, turn Secure
   Boot back on if you turned it off, and boot the node from its disk.
   Expected: the node boots and becomes ready as before.

## 7. USB HSM re-plug on amd64

**Purpose:** check how a re-plugged YubiHSM 2 behaves on amd64: it gets a new USB device number, the running HSM pod
cannot use it, and the manager recreates the pod by itself
([internal/hsm/controller.go](../../internal/hsm/controller.go)). This was seen on arm64 only. Checks R14, R19, R20
and [YubiHSM 2](reference-specification.md#yubihsm-2).

**Prerequisites:** an installed node; a YubiHSM 2 reset to its factory state, with no keys you need, used only for
this test; a talosconfig (Reader) and a kubeconfig (View) from the **Cluster access** page.

Use only the YubiHSM 2's factory-default credential (authentication key 1 with its default password, formed as the
HSM form's hint says) and never write it into the results.

1. Plug the YubiHSM 2 into a USB port of the node on an xHCI controller (R19). Read the kernel log:

   ```bash
   talosctl --talosconfig talosconfig.yaml -n <node-ip> dmesg | grep -iE "new .*USB device number|idVendor=1050"
   ```

   Expected: a line `new full-speed USB device number <n> using xhci_hcd` followed by `idVendor=1050,
   idProduct=0030`. Record `<n>` as the device number before.
2. On the **HSM** page, add a profile: a **Name**, **Kind** "USB device (YubiHSM)", the **Node**, the factory-default
   PIN, then **Add the profile**.
   Expected: the profile becomes **Available** with "Device present: yes".
3. On the profile, tick **Also generate a key, sign and destroy it**, then choose **Test**.
   Expected: a result that starts with "The token is UP." The self test generated a key pair, signed with it and
   destroyed it.
4. Record the HSM pod and the profile's **Last recovery** (none yet, or a time):

   ```bash
   kubectl --kubeconfig kubeconfig.yaml -n ilm-hsm get pods -o wide
   ```

   Expected: one running pod for the profile, on the node. Record its name.
5. Unplug the YubiHSM 2 and wait until the profile shows "Device present: no" (up to a few minutes).
   Expected: the profile becomes **Unavailable** with "The device is not plugged in or not seen by the node." and
   "Device present: no".
6. Plug it into the same port again and read the kernel log as in step 1.
   Expected: a new line with a different device number `<m>`. Record it as the device number after. If it is the same
   number, record that as a finding: the amd64 kernel behaves differently from arm64.
7. Wait up to five minutes and list the pods as in step 4.
   Expected: a new pod with another name has replaced the old one; the profile shows a **Last recovery** time later
   than the one recorded in step 4, and is **Available** again.
8. Tick **Also generate a key, sign and destroy it** and choose **Test** again.
   Expected: a result that starts with "The token is UP." The new pod can open the new device: the device access
   rules (the device cgroup) follow the device the device plugin hands to the new pod. If the test fails, record the
   profile's message and the pod's events (`kubectl --kubeconfig kubeconfig.yaml -n ilm-hsm describe pod <pod>`) as a
   finding.
9. Remove the profile on the HSM page and unplug the device.
   Expected: the profile and its pod are gone.

## 8. Network HSM reachability from the node

**Purpose:** check that the nodes reach a network HSM over TCP and that nShield key data pins its node. Checks R23
and [nShield](reference-specification.md#nshield).

**Prerequisites:** an installed node (a cluster for step 5); a kubeconfig (View); a Utimaco or nShield HSM you may
use, with what its profile needs: the vendor sidecar image by digest in a registry the node can pull from, and the PIN.
Utimaco needs its library configuration `cs_pkcs11_R3.cfg`, with an `[HSMCluster]` block and `Devices = <port>@<host>`
([utimaco.go](../../internal/hsm/vendors/utimaco.go)). nShield needs the Security World file `world` and the module
file `module_<ESN>`, and the settings host, port, ESN and KNETI hash, taken from the front panel or a trusted client
([nshield.go](../../internal/hsm/vendors/nshield.go)). For an nShield, its administrator must have permitted each node
address that may run the connector as an unprivileged client, and the firewall must allow node to HSM on TCP 9004 (or
the estate's port). Keep all of these out of the results.

1. On the **Registries** page, add the registry of the sidecar image with a user that can pull it.
   Expected: the registry is listed.
2. On the **HSM** page, add a profile: a **Name**, **Kind** "Network", the **Vendor**, the image, the settings, the
   files and the PIN. In a cluster, choose a node tag that only the server under test carries (set it on the
   **Cluster** page first), so the connector cannot run on another server; on a single node, no tag.
   Expected: for an nShield the form says that the key data stays on the node and is not in backups. The pre-flight
   check passes when the profile is saved. A warning that the manager cannot reach the HSM is not a failure (the
   connector runs on its own node), but record it.
3. Wait until the profile is **Available**.
   Expected: the connector's pod runs on the server under test
   (`kubectl --kubeconfig kubeconfig.yaml -n ilm-hsm get pods -o wide`), an amd64 node (R1, R23), and the token is
   UP. If it runs elsewhere, fix the tag before going on.
4. Choose **Test** on the profile.
   Expected: a result that starts with "The token is UP." The node reached the HSM over TCP from its own address.
5. nShield only, in a cluster: find the node the connector runs on
   (`kubectl --kubeconfig kubeconfig.yaml -n ilm-hsm get pods -o wide`). Make sure the node is otherwise eligible for
   removal (three healthy voting nodes, and it holds neither the only database instance nor the CBOM store), so that
   only the key data can refuse it, and use a node you can afford to lose. Choose **Remove** for it on the
   **Cluster** page.
   Expected: the removal is refused with "The node holds the key data of an nShield HSM profile, which backups do not
   include and which would be lost with it. To go on, remove the nShield profile first, giving up its key data."
   Nothing is removed.
6. Remove the profile on the HSM page if you no longer need it.
   Expected: the profile and its pod are gone. For an nShield, the dialog says the key data stays on the claim
   `hsm-<name>-kmdata` on its node: the claim is kept, but no longer stops the node's removal, which then loses it.

## 9. Three-node cluster

**Purpose:** form a cluster with a virtual address and survive the loss of one voting node. Checks R2, R7, R13, R16,
R22 and [Power loss](reference-specification.md#power-loss).

**Prerequisites:** the node of item 3 set up and ready; two more servers prepared with items 1 to 2 on the same
IPv4 subnet and layer-2 segment; two free host addresses in that subnet (R16); DNS names for ILM (pointing at the
virtual address) and for the console (pointing at the console address), as the
[README](../../README.md#cluster-address) says; the ILM administrator credential.

1. On the **Cluster** page, under **Cluster address**, choose **Virtual address** and first enter an address outside
   the nodes' subnet.
   Expected: it is refused.
2. Enter the two free addresses as the virtual address and the console address.
   Expected: the change is accepted; the API servers restart once, for about 40 seconds.
3. Boot the two new servers from the ISO and do not set them up. On the Cluster page choose **Add node**, enter each
   setup address, compare the fingerprint, enter its setup code, a host name and an address
   ([Adding nodes](../../README.md#adding-nodes)).
   Expected: both join one after another. No size warning appears (R7). When the third voting node is ready, the
   platform is resized to three copies; ILM pauses for about a minute.
4. Check the Cluster page.
   Expected: three voting nodes, all ready, each with Secure Boot Enabled and Encryption TPM. The cluster address card
   names the node that holds the virtual address and the node that holds the console address. ILM answers on
   `https://<ILM host name>/` (port 443) and the console on `https://<console host name>:8443/appliance/`.
5. Create a marker object in ILM (for example a group named `validation-marker-9`). Start two loops that log a time
   stamp and the result once a second: one reads ILM's health `https://<ILM host name>/api/v1/health` with the ILM
   administrator credential, the other reads the console's `https://<console host name>:8443/healthz`.
   Expected: both loops succeed.
6. Pull the power of the node that holds the console address; if one node holds both addresses, choose that one.
   Record which addresses it held. Do not shut it down from the console.
   Expected: from the loop logs, ILM answers again within 60 seconds and the console within 30 seconds of the cut
   (the README's bounds, measured in VM tests). The marker object is still there. The Cluster page shows the node
   not ready. Sign in to the console again if it asks.
7. Restore the node's power.
   Expected: the server powers on by itself (R13), boots from its disk and rejoins; the Cluster page shows it ready
   again and the cluster catches up.

## 10. Rolling update

**Purpose:** update a cluster node by node within the availability the README states. Checks R22 and the
[Updates](../../README.md#updates) behaviour on hardware.

**Prerequisites:** the cluster of item 9, installed from media that match the update (see
[Media for the rolling update](#media-for-the-rolling-update-item-10)), all nodes ready; the matching system bundle;
the two loops of item 9, step 5, running.

1. On the **Updates** page, load the system bundle: under **Upload a bundle**, Kind **System**, choose the file and
   **Upload** (or, for a release, **Check now**, then **Fetch** on the bundle under **Available**).
   Expected: the bundle is listed under **Loaded** as installable.
2. Before you install: once every node has passed its check, Kubernetes is upgraded and never downgraded; the only
   way back is a fresh install and a restore. Choose **Install** on the bundle, confirm, and follow each node's step.
   Expected: the nodes are updated one at a time (workers first, if there are any), then the voting nodes, the
   leader's node last. Each node is drained, then installed, power-cycled and checked within 10 minutes.
3. Per node, from the loop logs and the Updates page, record the time from its reboot until it is ready, the longest
   run of failed ILM requests and their total, and the console's outage after the leader changes.
   Expected: every node comes back by itself. No run of failed ILM requests lasts longer than 10 seconds, the
   failures add up to at most 30 seconds per node, and the console is back within 30 seconds of a change of manager
   leader. A node that hangs is a finding.
4. When the update ends, check the Cluster page.
   Expected: every node runs the new versions, is ready, and shows Secure Boot Enabled and Encryption TPM.

## 11. Power cut

**Purpose:** check the [power-loss](reference-specification.md#power-loss) behaviour on hardware. Checks R13, R22.

**Prerequisites:** the cluster of item 9 with its loops running; then a single-node appliance (for example a fresh
install) with a backup off the node (item 3, step 9).

1. In the cluster, pull the power cord (all cords of a server with two supplies) of one voting node that holds
   neither address, and put it back after two minutes.
   Expected: ILM and the console keep answering, within the bounds of item 9, step 6. The server powers on by itself
   when power returns (R13), boots from its disk and rejoins.
2. On the single-node appliance, create a marker object in ILM and wait a minute. Then, while ILM is in use, pull the
   power cord and put it back after one minute.
   Expected: the server powers on by itself, boots from its disk, opens its volumes and becomes ready; the marker
   object is there and the ILM UI answers. Data written in the last moments before the cut may be lost; the guarantee
   on a single node is the last backup. A node that does not come back, or whose ILM does not become ready, is a
   finding: restore the backup as in item 5, step 5.

Cutting the power of the whole cluster stops it until enough voting nodes are back; it is not part of this item.

## 12. Reboot stress

**Purpose:** show that the server reboots reliably, and that Talos does not use kexec on it. With Secure Boot on,
Talos v1.14.5 skips kexec and reboots through the firmware. Checks R9 and [kexec](reference-specification.md#kexec).

**Prerequisites:** an installed node; for the rolling-update cycles, the cluster and the matching system bundle of
item 10; a way to watch the node's screen (or serial console) during each reboot.

On a single node, every cycle is a **Restart** on the **System** page. In a cluster, use **Reboot** on the **Cluster**
page, spread over the nodes, plus at least one rolling update (item 10; each node it reboots counts as one cycle). If
no cluster is available, record the rolling update as "not tested".

1. Choose **Restart** (single node) or **Reboot** for a node (cluster) and watch the node's screen. Record the time
   from the action until the node is ready again.
   Expected: shortly before the restart, the screen shows the kernel line `[talos] kexec skipped as secure boot is
   enabled` (it is printed after the Talos API has stopped, so no `talosctl` command shows it; take a photo). The
   firmware's start-up screen then appears, and the node becomes ready. If the screen shows no kernel messages,
   record that; the firmware's start-up screen on every cycle shows the same.
2. Repeat step 1 until there are at least 20 cycles, and record each in the cycle log below.
   Expected: every cycle ends with the node ready.
3. In a cluster, run at least one rolling update (item 10) during the series and record its reboots as cycles.
   Expected: as in item 10.
4. Judge the series.
   Expected: no cycle froze or failed to come back. A cycle in which the screen stops and the node never becomes ready
   until it is power-cycled is a finding.

A frozen node: wait 10 minutes, take a photo or screenshot of its screen, then power-cycle it and record the cycle as
frozen.

Cycle log:

| Cycle | Date and time | Node | Action (Restart, Reboot or update) | kexec skipped line seen (yes/no) | Seconds to ready | Froze (yes/no) | Notes |
|---|---|---|---|---|---|---|---|
| 1 | | | | | | | |
| 2 | | | | | | | |
| ... | | | | | | | |
| 20 | | | | | | | |

## 13. Entropy at first boot

**Purpose:** check that the first boot does not wait for entropy. In VMs without a random number device the first
boot stalled waiting for entropy, so every test VM has one. Checks R21.

**Prerequisites:** a server that boots the ISO for the first time, before it is installed (item 2, "Then, for both
ways", step 1, or item 3, step 1, is the moment); a stopwatch.

1. Start the stopwatch when you power the server on, note the time when the firmware hands over to the ISO's boot
   menu, and stop it when the setup lines appear on the console. Record both the total time and the time from the boot
   menu.
   Expected: the setup lines appear without a long pause on a blank or unchanging screen. A pause of more than about
   30 seconds after the kernel starts, with no visible activity, is a finding.
2. On the same boot, still in maintenance mode, read when the kernel's random number generator became ready:

   ```bash
   talosctl dmesg --insecure --nodes <node-ip> | grep -i "crng init done"
   ```

   Expected: one line whose time stamp is a few seconds after boot. Record the time stamp. A time stamp of more than
   about 30 seconds is a finding (R21).

## Results

Fill in one results section per server. Keep PINs, passphrases, passwords, keys and addresses out of it.

| Field | Value |
|---|---|
| Server vendor | |
| Server model | |
| Firmware (BIOS/UEFI) version and date | |
| BMC version, if any | |
| CPU model, threads, memory, disks, network card | |
| TPM (discrete or firmware) and its version | |
| Appliance version and Talos version | |
| Enrolment way used (A automatic, B manual) | |
| Tester | |
| Date | |

| Item | Result (pass, finding, not tested) | Finding or note |
|---|---|---|
| 1. Firmware setup | | |
| 2. Secure Boot key enrolment | | |
| 3. Install from the ISO | | |
| 4. TPM seal after a firmware update | | |
| 5. Recovery by backup after a TPM clear | | |
| 6. Recovery passphrase unlock | | |
| 7. USB HSM re-plug (device number before / after) | | |
| 8. Network HSM reachability | | |
| 9. Three-node cluster | | |
| 10. Rolling update | | |
| 11. Power cut | | |
| 12. Reboot stress (cycles; frozen cycles; kexec skipped line seen) | | |
| 13. Entropy at first boot (seconds) | | |

### Adding the server to the specification

When no step that checks a "must" requirement has failed:

1. Save the filled results section as a file next to this checklist, named
   `validation-<vendor>-<model>-<date>.md`.
   Expected: the file holds the results tables and no PIN, passphrase, password, key or address.
2. Add a row to the [validated servers](reference-specification.md#validated-servers) table: vendor, model, firmware
   version, date, and in the result column "passed" or "passed with recorded issues", linked to the results file.
   Expected: the link opens the results file.
3. If a finding changes a requirement (for example item 12 shows a frozen reboot, or item 13 a long entropy wait),
   update the requirement in the specification in the same change.
   Expected: the specification and the results file agree.
