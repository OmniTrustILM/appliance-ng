#!/usr/bin/env bash
# Boot test: boots the appliance offline, drives the onboarding wizard through its API and waits until it is ready.
#
#   [E2E=1] [RESTORE=1] [BUNDLE=1] [LOGSHIP=1] [PLATFORM_UPDATE=1] [SYSTEM_UPDATE=1 FROM=<tag|test>] [CLUSTER=1] [SECUREBOOT=1|wrongkey] [TPM=1 [TPM_LOSS=1]] [HSM=softhsm|yubihsm|utimaco [HSM_REPLUG=1] [HSM_REBOOT=1]] run.sh <iso|qcow2> <arch>
#
# The VM gets a random setup code preset through SMBIOS. While the node waits in maintenance mode, no resource Talos
# serves without credentials may show the preset. test/boot/drive then answers both wizard parts, checks the
# appliance, the recovery kit, a backup to an SFTP and an S3 server it runs on the host, and cluster access; see
# test/boot/drive for its checks. Passes when /status reports ready within 25 minutes, the ILM UI answers 200, every
# drive check passes and the serial log holds no key material, setup code, password, TOTP seed, preset, kit
# passphrase, target password or dump content. The passphrase and the target passwords are drawn per run and kept in
# files readable by the owner; the kit file and those files are deleted at the end.
# With E2E=1 the Playwright tests in test/e2e answer both wizard parts in Chromium instead of drive, and change
# settings in the console after the checks above, issuing the recovery kit that sign-in asks for; run npm ci and npx
# playwright install chromium in test/e2e first.
# With RESTORE=1 the first VM also turns the CBOM repository on and stores a CBOM through ILM before the backup, and a
# second VM restores the first one's backup under another ILM host name; see test/boot/drive for its checks. The leak check then also covers the second VM's serial log, the credential's password and the ILM client's
# secret.
# With BUNDLE=1 drive then uploads the signed platform bundle file BUNDLE_FILE (default
# out/<arch>/platform-test.tar, made by test/boot/bundle.sh with the key whose public key the images were built
# with as BUNDLE_TEST_KEY), waits until it is loaded, runs a pod from the bundle's curl image by the address of the
# appliance's registry and the digest the bundle lists for its arch, and checks that a copy with one changed byte is refused; see test/boot/drive.
# With PLATFORM_UPDATE=1 the images are those of make images ILM_VERSION=<old ILM> (ILM_VERSION, default 2.19.0),
# built trusting BUNDLE_TEST_KEY, and PLATFORM_BUNDLE_FILE (default out/<arch>/platform-update.tar) is the platform
# bundle of the branch, made by SAME_ILM=1 test/boot/bundle.sh with that key. Before the update drive downloads the
# ILM administrator's credential instead of check, which needs certificate sign-in through the ILM edge that ILM
# 2.19.0 refuses, and creates the ILM group restore-marker straight through ILM Core. It then loads and installs the
# bundle, checks the marker through the ILM edge, rolls the update back with the kit and checks the marker straight
# through ILM Core at ILM_VERSION again; see test/boot/drive.
# With SYSTEM_UPDATE=1 the VM boots the qcow2 of the release FROM in out/<arch>/previous/, a tag's, or with test this
# commit's stamped 0.0.0-test, which test/boot/previous.sh builds when it is missing, and SYSTEM_BUNDLE_FILE (default
# out/<arch>/system-update.tar) is the system bundle of the branch, made by KIND=system test/boot/bundle.sh with the
# key whose public key both builds trust as BUNDLE_TEST_KEY. After the checks drive creates the ILM group
# restore-marker, uploads the bundle, installs it and waits until the appliance runs the branch's versions; the marker
# must still be there. drive then power-cycles the node with nothing changed and checks that the node, zot and the
# branch's manager come back and that the update recorded no failure; the appliance must be ready again, the ILM UI
# answer and the marker be there.
# With CLUSTER=1 three VMs share one segment, vm.sh's segment: VM 1 boots the medium and is set up as above, without
# the backup, and creates the ILM group restore-marker; VM 2 boots the qcow2 and VM 3 the ISO with a blank disk, each
# with a setup code preset. drive sets the virtual cluster and console addresses and starts drive probe through them,
# adds VM 2 and VM 3 in one call and waits until the cluster is sized for three voting nodes. It then switches the
# PostgreSQL primary to the VM that announces the console address, and after 30 s more powers that VM off with SIGKILL
# for LOSS_SECONDS (default 150). The marker must be readable through the address meanwhile; the VM is then powered on
# and the cluster must catch up. drive probe report judges the growth and the switchover against the planned-work bar
# and the outage against the hard-loss bar, both in test/boot/drive/probe.go. drive then powers the same VM off again,
# replaces it, boots a fresh VM from the qcow2 in its place and adds it under the same host name; the cluster must be
# sized again with every quorum queue on three members, and the API server of every node must reach a pod on the
# replacement. drive then reboots a voting node whose manager does not lead, drained first, and the cluster must settle
# again. When the host has the memory for a fourth VM (FOURTH_VM_GIB, default 64 GiB), VM 4 boots the qcow2,
# joins as a worker and is removed again; otherwise that step is skipped with a message. drive then backs the cluster
# up to the SFTP and S3 servers and restores the backup in place; the marker must be readable through the address
# again. Last, drive removes the voting node whose manager leads: the platform shrinks to one copy of each, the leader
# hands the removal over, and the two voting nodes must settle with every quorum queue on the one broker member and
# the marker readable through the address; when that remove fails, the managers' logs since it started, every pod and
# the status of the database, the broker and the Appliance are kept in out/boot/<arch>-<media>-cluster/diag/. Shutting
# the whole cluster down is not tested. Prints "PASS <seconds>
# address <seconds> added <seconds> sized <seconds> caught up <seconds> replaced <seconds> rejoined <seconds> voting
# rebooted <seconds> worker <seconds|skipped> restored <seconds> shrunk <seconds>". The probe log is in
# out/boot/<arch>-<media>-cluster/probe/. The segment's gateway forwards SEGMENT_NET.2 to the host's SFTP and S3 ports,
# as HOST_ALIAS does for one VM. With CLUSTER_KEEP=1 the run stops once the cluster is sized for three voting nodes,
# prints "KEPT <seconds>" and leaves the VMs, the segment and, readable by the owner only, the kit, its passphrase, the
# administrator's password and TOTP seed, the ILM administrator's credential and the SFTP and S3 secrets in
# out/boot/<arch>-<media>-cluster/vm1/ for driving it by hand; stop the VMs and the segment with vm.sh and delete these
# files when done.
# With CLUSTER=1 SYSTEM_UPDATE=1 every VM boots the FROM qcow2 and the run stops once the cluster is sized: drive
# updates it to SYSTEM_BUNDLE_FILE node by node through the shared address and checks every node's versions, the
# marker must be readable, and drive probe report also judges each node's window and the console against nodeBars in
# test/boot/drive/probe.go. A failed update keeps the cluster's state in diag/. A VM frozen in a reboot under HVF (a CPU
# not brought up, the boot unfinished, serial quiet THAW_SECONDS, default 90, apid silent) is power-cycled and its log
# kept as serial-frozen-<k>.log. Prints "PASS <seconds> sized <seconds> system updated <seconds> power-cycled <count>".
# With SECUREBOOT=1 the VM boots the Secure Boot media of out/<arch>/ (make images with SECUREBOOT_KEY_DIR, files named
# ...-secureboot.*) under OVMF that enforces Secure Boot; the media enrol their own certificate at first boot. While the
# node waits in maintenance mode the run reads its security state, which must report secureBoot: true, so that a pass
# cannot come from firmware that does not enforce. It combines with every scenario; with SYSTEM_UPDATE=1 the FROM
# qcow2, the system bundle and its installer are signed by the same key (see test/boot/previous.sh and bundle.sh), with
# BUNDLE=1 and PLATFORM_UPDATE=1 the bundles are those of the Secure Boot build.
# Every node seals its volumes. Once the kit is checked the run waits until the Cluster status reports each node's
# encryption: tpm with TPM=1, else node-key; with E2E=1 the Cluster page must show it, for node-key with "disk not
# protected against theft of the virtual disk". A node of SYSTEM_UPDATE=1 from a tag is not checked: an older release
# may not seal its volumes. TPM=1, with SECUREBOOT=1 only, gives every VM a TPM (swtpm, see vm.sh).
# With TPM_LOSS=1 (with TPM=1) the TPM is lost: without CLUSTER=1 the run is RESTORE=1's, and before the restore the
# first VM is powered off, gets a new TPM and boots its disk again; its STATE volume must fail to open: the status
# shows a node in the booting stage without its configuration, stays so and apid does not answer for TPM_LOSS_GRACE
# seconds (default 120). The restore on a fresh install is the recovery. With CLUSTER=1, once the cluster is sized, a
# voting node whose manager does not lead loses its TPM the same way and is recovered by Replace on a fresh disk and
# TPM, as the cluster test replaces a node; drive probe report judges the cluster's availability from the loss until
# the node is locked out against the hard-loss bar, and the run then ends and prints "PASS <seconds> sized <seconds>
# replaced after TPM loss <seconds>".
# SECUREBOOT=wrongkey boots the ISO of a SECUREBOOT=1 build with an unrelated certificate, made for the run and
# deleted, enrolled as the only trusted key. It passes when the firmware refuses the ISO (the serial log holds "Access
# Denied") and neither the status nor apid of the node ever answers; it runs no other scenario. Only amd64 enforces
# Secure Boot: on Linux with KVM and, slowly under TCG, on macOS with Apple silicon (use PORT_OFFSET there and give
# the scenario time; the ISO needs about 90 s to its maintenance mode); see test/boot/vm.sh for the hosts and the
# firmware, and python3-virt-firmware for SECUREBOOT=wrongkey. Keys never enter the repository or a log.
# With HSM=softhsm drive then replaces the HSM profiles with a SoftHSM network profile, boot-softhsm, and a PIN drawn
# for the run, waits until the profile is available with its token UP and runs its self test, which generates a key
# pair on the token and signs with it; no answer of the HSM API, the audit log or the status may hold the PIN, and the
# leak check covers it. HSM=yubihsm does the same with a usb profile, boot-yubihsm, on the VM's node, for a YubiHSM 2
# the host passes to the VM with USB_HOST (see vm.sh) and the PIN in YUBIHSM_PIN, which the run refuses to go without
# and never prints. With HSM_REPLUG=1 (HSM=yubihsm only) drive then asks the person at the host to unplug the
# YubiHSM and plug it in again, and the manager must recreate the connector's pod by itself and the self test pass
# again. With HSM_REBOOT=1 the VM is then powered off and on, its serial log kept as serial-before-reboot.log; once
# the appliance is ready again the profile must be available and pass the self test with nothing saved again. HSM
# runs apart from CLUSTER=1, RESTORE=1, TPM_LOSS=1, PLATFORM_UPDATE=1 and SYSTEM_UPDATE=1, and prints
# "PASS <seconds> hsm <seconds>".
# HSM=utimaco runs the Utimaco CryptoServer simulator image UTIMACO_SIM_IMAGE in a container on the host, its token
# initialised with the user PIN in UTIMACO_PIN, and publishes its port 3001 at 127.0.0.1:3001+PORT_OFFSET. The VM gets
# EGRESS=1 (see vm.sh): it reaches that port at the gateway 10.0.2.2 and pulls the vendor sidecar image
# UTIMACO_SIDECAR_IMAGE, named by digest, from its registry with the credentials in CONTAINER_REGISTRY_USERNAME and
# CONTAINER_REGISTRY_PASSWORD. The run writes a cs_pkcs11_R3.cfg whose Devices is the simulator as the VM sees it;
# drive adds that registry with those credentials, runs the pre-flight, which must pass, saves the network profile
# boot-utimaco with the image and the file, waits until it is available and runs its self test as for HSM=softhsm. No
# answer may hold the PIN or the file's content, and the leak check covers the PIN, a marker line of the file and the
# registry password. The simulator is licensed and only runs on amd64 (its server is a 32-bit x86 program that hangs
# under emulation), so HSM=utimaco runs on an amd64 Linux host with KVM only and has no CI job: like HSM=yubihsm it is
# run by hand. The PIN and the password are never printed.
# With LOGSHIP=1 drive then runs a TLS syslog and an OTLP/HTTP receiver on the host (drive serve-logs), which the VM
# reaches at HOST_ALIAS ports 6514 and 4318 (plus PORT_OFFSET), adds a syslog destination with everything and an
# OTLP/HTTP one with the audit only and a bearer token drawn for the run, and checks what each receiver gets; it then
# stops the receivers, makes audit entries, starts them again and waits for those entries, and removes both
# destinations until the collector is gone. The leak check covers the token. "logship <seconds>" ends the PASS line.
# Prints "PASS <seconds to ready>" (with RESTORE=1 "PASS <seconds> restored <seconds>", with TPM_LOSS=1 "PASS <seconds>
# locked out <seconds> restored <seconds>", with PLATFORM_UPDATE=1 "PASS
# <seconds> updated <seconds> rolled back <seconds>", with SYSTEM_UPDATE=1 "PASS <seconds> system updated <seconds>
# rebooted <seconds>") or "FAIL <reason>"; exits 0 or 1. The VMs are always stopped.
# PORT_OFFSET is added to every host port, as in vm.sh, so that the VM runs beside others.
# VM state is kept in out/boot/<arch>-<media>/ (the second VM's in out/boot/<arch>-<media>-restore/, with CLUSTER=1
# each VM's in out/boot/<arch>-<media>-cluster/vm<n>/) and recreated on every run. TALOSCTL names the talosctl binary
# (default talosctl), which must match the Talos version of the release.
set -euo pipefail

REPO="$(cd "$(dirname "$0")/../.." && pwd)"
VM="$REPO/test/boot/vm.sh"
export PORT_OFFSET="${PORT_OFFSET:-0}"
CLUSTER="${CLUSTER:-0}"
# With CLUSTER=1 the VM under test is VM 1 of the segment, reached through the gateway's forwards for VM n at offset
# PORT_OFFSET+10n; the shared address's are at PORT_OFFSET.
vm_offset=$PORT_OFFSET
if [[ "$CLUSTER" == 1 ]]; then vm_offset=$((PORT_OFFSET + 10)); fi
STATUS_URL=http://127.0.0.1:$((18444 + vm_offset))/status
CONSOLE_URL=https://127.0.0.1:$((18443 + vm_offset))
APID=127.0.0.1:$((15000 + vm_offset))
UI_HOST=ilm.appliance.internal
UI_PORT=$((10443 + vm_offset))
UI_ADDR=127.0.0.1:$UI_PORT
# A public catalogue connector whose image is in the offline cache. The operator registers every connector as a v2
# connector, so it has to serve the v2 info, health and metrics interfaces.
COMPONENT=software-cryptography-provider
CONNECTOR_NAME='Software Cryptography Provider'
STATUS_TIMEOUT=180
# SECUREBOOT=wrongkey: seconds to the firmware's refusal (under TCG too) and how long the node must stay silent after.
WRONGKEY_TIMEOUT=600
WRONGKEY_GRACE=60
READY_TIMEOUT=1500
# The second VM of RESTORE=1 installs the platform during the restore.
RESTORE_READY_TIMEOUT=3000
# A node's disk passphrase, of any node and kit: six groups of five Crockford base32 characters (internal/diskkey).
DISK_PASSPHRASE='[0-9A-HJKMNP-TV-Z]{5}(-[0-9A-HJKMNP-TV-Z]{5}){5}'
LEAK_PATTERNS=('BEGIN ' 'PRIVATE KEY' 'client-key-data' 'AGE-SECRET-KEY-' 'INSERT INTO' 'COPY public.')
CODE_ALPHABET=23456789ABCDEFGHJKLMNPQRSTUVWXYZ
SECRET_ALPHABET=A-Za-z0-9
PRESET_KEY=io.otilm.appliance.setup-code-sha256=
ADMIN='admin'
# QEMU's user network with restrict=on offers no router or DNS server by DHCP; wizard part 1 sets these.
KUBE_API=127.0.0.1:$((16443 + vm_offset))
# The SFTP and S3 servers on the host, which the guest reaches at the same ports of HOST_ALIAS.
SFTP_ADDR=127.0.0.1:$((2222 + PORT_OFFSET))
S3_ADDR=127.0.0.1:$((9000 + PORT_OFFSET))
# An unused address of QEMU's user network at which the guest reaches the SFTP and S3 servers on the host (see vm.sh).
HOST_ALIAS=10.0.2.100
# The syslog and OTLP/HTTP receivers of LOGSHIP=1 on the host, reached by the guest at the same ports of HOST_ALIAS.
SYSLOG_ADDR=127.0.0.1:$((6514 + PORT_OFFSET))
OTLP_ADDR=127.0.0.1:$((4318 + PORT_OFFSET))
GATEWAY=10.0.2.2
DNS=10.0.2.3
E2E="${E2E:-0}"
RESTORE="${RESTORE:-0}"
BUNDLE="${BUNDLE:-0}"
LOGSHIP="${LOGSHIP:-0}"
PLATFORM_UPDATE="${PLATFORM_UPDATE:-0}"
SYSTEM_UPDATE="${SYSTEM_UPDATE:-0}"
FROM="${FROM:-}"
SECUREBOOT="${SECUREBOOT:-0}"
# vm.sh reads TPM.
export TPM="${TPM:-0}"
TPM_LOSS="${TPM_LOSS:-0}"
HSM="${HSM:-0}"
HSM_REPLUG="${HSM_REPLUG:-0}"
HSM_REBOOT="${HSM_REBOOT:-0}"
# TPM_LOSS=1: seconds to the failed open of STATE after the boot with a new TPM, and how long the node must stay silent.
TPM_LOSS_TIMEOUT=900
TPM_LOSS_GRACE="${TPM_LOSS_GRACE:-120}"
# How the nodes seal their volumes, as the Cluster status reports it.
encryption=node-key
if [[ "$TPM" == 1 ]]; then encryption=tpm; fi
# The suffix of the file names of the Secure Boot media, as build/lib.sh MEDIA_SUFFIX.
media_suffix=""
if [[ "$SECUREBOOT" != 0 ]]; then media_suffix=-secureboot; fi
ILM_VERSION="${ILM_VERSION:-2.19.0}"
# The second VM's node and ILM host name, which the restore sets instead of the backup's, and its administrator,
# whose name differs from the backup's account so that the restore adds that account instead of replacing this one.
RESTORE_HOST=restored.appliance.internal
RESTORE_ADMIN=restorer
TALOSCTL="${TALOSCTL:-talosctl}"
# The appliance's registry, by whose address the bundle's curl image is pulled by its digest, as a load creates no tag:
# the image cache holds the release's images under their upstream names only, so only a loaded bundle serves it.
ZOT=127.0.0.1:5443
# The cluster's segment (vm.sh), its shared and console addresses, the node host names by VM number and how long the
# lost VM is off.
SEGMENT_NET=10.0.1
SHARED_ADDRESS=$SEGMENT_NET.100
CONSOLE_ADDRESS=$SEGMENT_NET.101
SHARED_CONSOLE_URL=https://127.0.0.1:$((18443 + PORT_OFFSET))
SHARED_UI_PORT=$((10443 + PORT_OFFSET))
NODE_HOSTS=("" "$UI_HOST" ilm2.appliance.internal ilm3.appliance.internal ilm4.appliance.internal)
LOSS_SECONDS="${LOSS_SECONDS:-150}"
CLUSTER_KEEP="${CLUSTER_KEEP:-0}"
# The host memory, in GiB, the cluster test needs to run VM 4 beside the other three.
FOURTH_VM_GIB="${FOURTH_VM_GIB:-64}"
# Seconds a reboot's serial log stays quiet after a CPU failed to come up before the VM counts as frozen.
THAW_SECONDS="${THAW_SECONDS:-90}"
if [[ "$CLUSTER" == 1 ]]; then HOST_ALIAS=$SEGMENT_NET.2; fi
# Seconds of probing before the loss.
BASELINE_SECONDS=30
# HSM=utimaco: seconds the simulator has to initialise its token.
UTIMACO_TIMEOUT=300

usage() { sed -n '4p' "$0" >&2; exit 2; }
[[ $# -eq 2 ]] || usage
media="$1" arch="$2"
case "$media" in iso) mode=iso ;; qcow2) mode=disk ;; *) usage ;; esac
# With CLUSTER=1 VM 1 boots the medium, VM 2 the qcow2 and VM 3 the ISO with a blank disk, with SYSTEM_UPDATE=1 the
# qcow2 too; a replacement and VM 4 boot the qcow2.
vm_modes=("" "$mode" disk iso disk)
if [[ "$SYSTEM_UPDATE" == 1 ]]; then vm_modes[3]=disk; fi
bundle_file="${BUNDLE_FILE:-$REPO/out/$arch/platform-test.tar}"
bundle_image=""
platform_bundle="${PLATFORM_BUNDLE_FILE:-$REPO/out/$arch/platform-update.tar}"
updated="" rolled_back=""
system_bundle="${SYSTEM_BUNDLE_FILE:-$REPO/out/$arch/system-update.tar}"
system_updated="" rebooted="" power_cycled=""
hsm_tested="" hsm_pin=""
# HSM=utimaco: the simulator's container, its host port, the marker line of the cfg and the registry password.
utimaco_container="" utimaco_port=$((3001 + PORT_OFFSET)) utimaco_marker="" registry_password=""

export CPUS=4 MEM=12G DISK=50G
first_dir="$REPO/out/boot/$arch-$media"
cluster_dir="$first_dir-cluster"
if [[ "$CLUSTER" == 1 ]]; then first_dir="$cluster_dir/vm1"; fi
restore_dir="$REPO/out/boot/$arch-$media-restore"
segment_dir="$cluster_dir/segment"
probe_dir="$cluster_dir/probe"
# A failed remove of the leader's node keeps the cluster's state here.
diag_dir="$cluster_dir/diag"
node_codes=() probe_pid="" unfreeze_pid="" thaw_pids=()
address_set="" added="" sized="" caught_up="" probe_verdict=""
replaced="" rejoined="" voting_rebooted="" worker="" restored_in_place="" shrunk="" locked_out="" tpm_replaced=""
# first_node is the host name of the cluster's first node, which a backup names; a replaced node goes last.
first_node="$UI_HOST"
# dir, host and admin are those of the VM under test: the first one, then with RESTORE=1 the second one.
dir="$first_dir" host="$UI_HOST" admin="$ADMIN" setup_mode=new
drive="$dir/drive"
seed_file="$dir/totp.seed"
kit_file="$dir/recovery-kit.tar.age"
kit_passphrase_file="$dir/kit.passphrase"
setup_cert="$dir/setup-cert.pem"
# The ILM administrator's credential, kept for RESTORE=1, and the password it is encrypted with.
p12_file="$dir/admin.p12"
p12_password_file="$dir/admin.p12.password"
# The HSM profile's PIN, drawn for HSM=softhsm, YUBIHSM_PIN for HSM=yubihsm, UTIMACO_PIN for HSM=utimaco.
hsm_pin_file="$dir/hsm.pin"
# HSM=utimaco: the vendor file of the profile and the password of the sidecar image's registry.
utimaco_cfg="$dir/cs_pkcs11_R3.cfg"
registry_password_file="$dir/registry.password"
restored_kit_file="$restore_dir/recovery-kit.tar.age"
# A failed connector registration keeps the edge's state in registration_dir, read with view_kubeconfig.
registration_dir="$dir/registration" support_dir="$dir/support" view_kubeconfig="$dir/view.kubeconfig" registering="" restoring=""
client_secret_file="$restore_dir/oidc-client.secret"
backup_file=""
# serve-targets keeps the SFTP and S3 files and the CA of the S3 server's certificate in targets_dir.
targets_dir="$dir/targets"
sftp_password_file="$dir/sftp.password"
s3_secret_file="$dir/s3.secret"
targets_log="$dir/serve-targets.log"
targets_pid="" targets_fingerprint=""
# serve-logs keeps the receivers' CA and what they receive in logs_dir; the OTLP bearer token is drawn for the run.
logs_dir="$dir/logship" logs_log="$dir/serve-logs.log" logship_token_file="$dir/logship.token"
logs_pid="" logship_tested="" logship_token=""
status=""
code="" code_hash="" password="" seed="" kit_passphrase="" sftp_password="" s3_secret="" p12_password="" client_secret=""
# The wizard secrets of the first VM once the second one is under test, and the serial logs to search.
earlier=() serials=("$first_dir/serial.log")

log() { echo "[run] $*" >&2; }

random() { # random <characters> <length>: prints a random string of that length drawn from the characters
  local characters="$1" length="$2" out
  out="$(LC_ALL=C tr -dc "$characters" </dev/urandom | head -c "$length" || true)"
  [[ ${#out} -eq $length ]] && printf '%s' "$out"
}

sha256() { # sha256 <text>: prints the hex SHA-256 of text
  local text="$1"
  if command -v sha256sum >/dev/null; then printf '%s' "$text" | sha256sum; else printf '%s' "$text" | shasum -a 256; fi |
    cut -d' ' -f1
}

# leaked prints whether a serial log holds key material, dump content, a disk passphrase or a secret of the wizard, the
# kit, the targets, the ILM administrator's credential, the ILM client, the HSM PIN, the marker line of the Utimaco
# cfg or the registry password. The patterns go to grep in a file only the user reads, never on its command line;
# without that file every log counts as leaked.
leaked() {
  local patterns secret client="$client_secret" found=1
  # A check that failed after drive kept the ILM client's secret still has its serial logs scanned for it.
  if [[ -z "$client" && -s "$client_secret_file" ]]; then client="$(cat "$client_secret_file")"; fi
  patterns="$(umask 077 && mktemp)" || return 0
  for secret in "${LEAK_PATTERNS[@]}" "${earlier[@]}" "${node_codes[@]}" "$code" "$code_hash" "$password" "$seed" \
    "$kit_passphrase" "$sftp_password" "$s3_secret" "$p12_password" "$client" "$hsm_pin" "$utimaco_marker" \
    "$registry_password" "$logship_token"; do
    # The base64 encoding is searched too: the printed registration files mask only long base64 runs.
    if [[ -n "$secret" ]]; then
      { printf '%s\n' "$secret" && printf '%s' "$secret" | base64 | tr -d '\n' && echo; } >>"$patterns" ||
        { rm -f "$patterns"; return 0; }
    fi
  done
  if grep -qF -f "$patterns" "${serials[@]}" 2>/dev/null || grep -qaE "$DISK_PASSPHRASE" "${serials[@]}" 2>/dev/null; then
    found=0
  fi
  rm -f "$patterns"
  return "$found"
}

# diagnose_registration: saves into registration_dir the TLSOption of the ILM edge, the administrator Certificates, a
# summary of every pod and the logs of Traefik, cert-manager and the ILM operator, with a view kubeconfig drive issues,
# which is deleted again. It runs once; the files join the leak check.
diagnose_registration() {
  registering=""
  log "capturing the registration state into $registration_dir"
  local args=(--url "$CONSOLE_URL" --user "$admin" --password-file "$password_file" --seed-file "$seed_file"
    --host-name "$host" --kube-addr "$KUBE_API" --out "$view_kubeconfig" --dir "$registration_dir"
    --ca-file "$setup_cert")
  if [[ "$CLUSTER" == 1 ]]; then args+=(--server-name "$SEGMENT_NET.11"); fi
  "$drive" diag "${args[@]}" >&2 || log "could not capture the whole registration state"
  rm -f "$view_kubeconfig"
  serials+=("$registration_dir"/*)
}

# fail never prints or keeps a serial log that holds key material: the log is uploaded by CI. A failure from the
# connector registration check on, before the kit is issued, or during a restore first captures the cluster state.
fail() {
  if [[ -n "$registering" && ! -s "$kit_file" || -n "$restoring" ]]; then restoring="" && diagnose_registration; fi
  if leaked; then
    rm -f "${serials[@]}"
    echo "--- serial log contains key material; log removed ---" >&2
  else
    # Long base64 runs (certificates, tokens) and disk passphrases are masked so the public CI log never carries them.
    echo "--- last 100 serial lines (base64 runs and disk passphrases masked) ---" >&2
    tail -n 100 "$dir/serial.log" | sed -E -e 's#[A-Za-z0-9+/=]{40,}#<masked>#g' -e "s#$DISK_PASSPHRASE#<masked>#g" >&2 ||
      true
    # CI keeps only the test's output, so the registration state is printed, each file's last 300 lines masked alike.
    for file in "$registration_dir"/*; do
      [[ -f "$file" ]] || continue
      echo "--- registration state: ${file##*/}, last 300 lines (base64 runs and disk passphrases masked) ---"
      tail -n 300 "$file" | sed -E -e 's#[A-Za-z0-9+/=]{40,}#<masked>#g' -e "s#$DISK_PASSPHRASE#<masked>#g" || true
    done
  fi
  echo "--- last status: ${status:-none} ---" >&2
  echo "FAIL $*"
  exit 1
}

field() { # field <name>: prints a string field of $status
  local name="$1"
  sed -n "s/.*\"$name\":\"\([^\"]*\)\".*/\1/p" <<<"$status"
}

draw_wizard_secrets() { # draw_wizard_secrets: draws the setup code and the administrator's password of a new VM, kept in files for drive
  # The code is drawn from the setup code alphabet in upper case, so the appliance's normalisation keeps it intact.
  code="$(random "$CODE_ALPHABET" 32)" || fail "could not draw the setup code"
  code_hash="$(sha256 "$code")"
  password="$(random "$SECRET_ALPHABET" 24)" || fail "could not draw the password"
  code_file="$dir/setup.code" password_file="$dir/admin.password"
  mkdir -p "$dir" || fail "could not create $dir"
  (umask 077 && printf '%s' "$code" >"$code_file" && printf '%s' "$password" >"$password_file") ||
    fail "could not write the setup code and the password"
}

kit_passphrase="$(random "$SECRET_ALPHABET" 24)" || fail "could not draw the kit passphrase"
sftp_password="$(random "$SECRET_ALPHABET" 24)" || fail "could not draw the SFTP password"
s3_secret="$(random "$SECRET_ALPHABET" 40)" || fail "could not draw the S3 secret key"
p12_password="$(random "$SECRET_ALPHABET" 24)" || fail "could not draw the credential's password"
logship_token="$(random "$SECRET_ALPHABET" 40)" || fail "could not draw the OTLP bearer token"

# preset_hidden dumps every resource the node in maintenance mode serves without credentials and checks that none
# holds the preset key or the code's hash.
preset_hidden() {
  local flags=(--insecure --nodes "$APID") types type count=0
  types="$("$TALOSCTL" get resourcedefinitions "${flags[@]}" -o jsonpath='{.metadata.id}')" ||
    fail "talosctl could not list the resource definitions in maintenance mode"
  : >"$dir/maintenance-resources.yaml"
  for type in $types; do
    # Most types need credentials; maintenance mode refuses those.
    if "$TALOSCTL" get "$type" "${flags[@]}" -o yaml >>"$dir/maintenance-resources.yaml" 2>/dev/null; then
      count=$((count + 1))
    fi
  done
  log "dumped $count resource types readable in maintenance mode"
  [[ "$count" -gt 0 ]] || fail "no resource readable in maintenance mode"
  if grep -qiF -e "$PRESET_KEY" -e "$code_hash" "$dir/maintenance-resources.yaml"; then
    fail "a resource readable in maintenance mode shows the preset setup code"
  fi
}

# secureboot_enforced checks that the node in maintenance mode booted with Secure Boot enforced.
secureboot_enforced() {
  local state
  state="$("$TALOSCTL" get securitystate --insecure --nodes "$APID" -o yaml)" ||
    fail "talosctl could not read the security state in maintenance mode"
  grep -q '^ *secureBoot: true$' <<<"$state" || fail "the node does not enforce Secure Boot"
  log "the node enforces Secure Boot"
}

# wrongkey_test boots the ISO with an unrelated certificate as the only trusted key and passes only when the firmware
# refuses it and the node never answers.
wrongkey_test() {
  local keys start=$SECONDS elapsed
  # The private key is never written: only the certificate is kept, in a directory removed once the VM has started.
  keys="$(mktemp -d)"
  openssl req -x509 -newkey rsa:2048 -nodes -days 1 -subj /CN=unrelated-test-key -keyout /dev/null \
    -out "$keys/cert.pem" 2>/dev/null || { rm -rf -- "$keys"; fail "could not make a certificate"; }
  SECUREBOOT_ENROL="$keys/cert.pem" "$VM" start "$mode" "$arch" "$dir" || { rm -rf -- "$keys"; fail "VM did not start"; }
  rm -rf -- "$keys"
  while :; do
    elapsed=$((SECONDS - start))
    if curl -sf --max-time 5 "$STATUS_URL" >/dev/null; then fail "the node booted an image the enrolled key did not sign"; fi
    if grep -qaE 'failed to load .*(CD|DVD)-ROM.*Access Denied' "$dir/serial.log"; then break; fi
    [[ "$elapsed" -lt "$WRONGKEY_TIMEOUT" ]] || fail "the firmware did not refuse the image within ${WRONGKEY_TIMEOUT}s"
    sleep 5
  done
  # The firmware has nothing else to boot; the node must stay silent while it waits.
  sleep "$WRONGKEY_GRACE"
  [[ "$("$VM" status "$dir")" == running ]] || fail "the VM stopped instead of waiting at the firmware"
  if curl -sf --max-time 5 "$STATUS_URL" >/dev/null; then fail "the node booted after the firmware refused the image"; fi
  if "$TALOSCTL" get securitystate --insecure --nodes "$APID" >/dev/null 2>&1; then
    fail "the node answers on apid after the firmware refused the image"
  fi
  echo "PASS refused $elapsed"
  exit 0
}

tar_blob() { # tar_blob <OCI layout tar> <digest>: prints the blob digest of the layout
  local file="$1" digest="$2"
  tar -xOf "$file" "blobs/sha256/${digest#sha256:}"
}

bundle_digest() { # bundle_digest <bundle tar> <ref>: prints the digest the bundle's metadata lists for the image ref
  local file="$1" ref="$2" digest index metadata
  for digest in $(tar -xOf "$file" index.json |
    jq -r '.manifests[] | select(.mediaType == "application/vnd.oci.image.index.v1+json") | .digest'); do
    index="$(tar_blob "$file" "$digest")"
    if jq -e '.artifactType == "application/vnd.otilm.appliance.bundle.v1+json"' <<<"$index" >/dev/null; then
      metadata="$(tar_blob "$file" "$(jq -r '.manifests[0].digest' <<<"$index")")"
      tar_blob "$file" "$(jq -r '.config.digest' <<<"$metadata")" |
        jq -er --arg ref "$ref" '[.images[] | select(.ref == $ref) | .digest] | if length == 1 then .[0] else empty end'
      return
    fi
  done
  return 1
}

# capture_setup_certificate saves the self-signed certificate the first-boot service presents, for drive part1 to
# trust. It is trusted on first use, as a user does who has no way to compare the fingerprint tty1 shows.
capture_setup_certificate() {
  local _
  for _ in $(seq 36); do
    if openssl s_client -connect "${CONSOLE_URL#https://}" </dev/null 2>/dev/null |
      openssl x509 -out "$setup_cert" 2>/dev/null; then
      return
    fi
    sleep 5
  done
  fail "could not read the certificate of the first-boot service"
}

drive_wizard() { # drive_wizard <part1|part2|check|kit|backup|access|support|restore|restore-in-place|bundle-load|credential|update|rollback|system-update|reboot> [<SFTP host key fingerprint>]
  local part="$1" cmd="$1"
  local fingerprint="${2:-}"
  local args=(--url "$CONSOLE_URL" --user "$admin" --password-file "$password_file" --seed-file "$seed_file"
    --host-name "$host")
  case "$part" in
    # The node address is 10.0.2.15, drive's default --server-name; on the segment DHCP names the gateway and DNS.
    part1) args+=(--code-file "$code_file" --ca-file "$setup_cert" --mode "$setup_mode")
      if [[ "$CLUSTER" == 1 ]]; then args+=(--server-name "$SEGMENT_NET.11"); else args+=(--gateway "$GATEWAY" --dns "$DNS"); fi ;;
    part2) args+=(--component "$COMPONENT" --ca-file "$setup_cert")
      if [[ "$CLUSTER" == 1 ]]; then args+=(--server-name "$SEGMENT_NET.11"); fi ;;
    check) args+=(--connector "$CONNECTOR_NAME" --ui-url "https://$host:$UI_PORT" --ui-addr "$UI_ADDR"
      --credential "$p12_file" --credential-password-file "$p12_password_file") ;;
    credential) args+=(--credential "$p12_file" --credential-password-file "$p12_password_file") ;;
    kit) args+=(--out "$kit_file" --passphrase-file "$kit_passphrase_file" --kube-addr "$KUBE_API" --apid "$APID") ;;
    backup) args+=(--kit "$kit_file" --passphrase-file "$kit_passphrase_file" --dir "$targets_dir"
      --guest-host "$HOST_ALIAS" --sftp-fingerprint "$fingerprint" --sftp-password-file "$sftp_password_file"
      --s3-secret-file "$s3_secret_file" --sftp "$SFTP_ADDR" --s3 "$S3_ADDR" --kube-addr "$KUBE_API" --apid "$APID"
      --first-node "$first_node") ;;
    access) args+=(--kube-addr "$KUBE_API" --apid "$APID") ;;
    support) args+=(--code-file "$code_file" --kit "$kit_file" --passphrase-file "$kit_passphrase_file"
      --dir "$support_dir" --kube-addr "$KUBE_API") ;;
    restore) args+=(--backup "$backup_file" --kit "$kit_file" --passphrase-file "$kit_passphrase_file"
      --ilm-host "$RESTORE_HOST" --out "$restored_kit_file" --kube-addr "$KUBE_API" --apid "$APID"
      --ca-file "$setup_cert") ;;
    restore-in-place) cmd=restore args+=(--in-place --backup "$backup_file" --kit "$kit_file"
      --passphrase-file "$kit_passphrase_file") ;;
    bundle-load) args+=(--file "$bundle_file" --image "$bundle_image" --kit "$kit_file"
      --passphrase-file "$kit_passphrase_file" --kube-addr "$KUBE_API" --apid "$APID") ;;
    update) args+=(--file "$platform_bundle") ;;
    rollback) args+=(--kit "$kit_file" --passphrase-file "$kit_passphrase_file" --ilm-version "$ILM_VERSION") ;;
    system-update) cmd=update args+=(--kind system --file "$system_bundle" --talos-version "$talos_version"
      --kubernetes-version "$kubernetes_version") ;;
    reboot) args+=(--kit "$kit_file" --passphrase-file "$kit_passphrase_file" --kube-addr "$KUBE_API" --apid "$APID"
      --manager-image "$manager_image") ;;
    *) fail "unknown wizard part $part" ;;
  esac
  "$drive" "$cmd" "${args[@]}" >&2 || fail "drive $part failed"
}

# drive_marker <--create|--check|--present> [--direct]: creates, checks or finds the ILM group restore-marker with the
# credential, through the ILM edge or with --direct straight through ILM Core
drive_marker() {
  local action="$1" direct="${2:-}"
  local args=(--url "$CONSOLE_URL" --host-name "$host" --credential "$p12_file"
    --credential-password-file "$p12_password_file" --ui-url "https://$host:$UI_PORT" --ui-addr "$UI_ADDR")
  if [[ "$action" == --check ]]; then
    args+=(--kit "$restored_kit_file" --passphrase-file "$kit_passphrase_file" --kube-addr "$KUBE_API" --apid "$APID"
      --client-secret-out "$client_secret_file")
  fi
  if [[ -n "$direct" ]]; then
    args+=(--direct --kit "$kit_file" --passphrase-file "$kit_passphrase_file" --kube-addr "$KUBE_API" --apid "$APID")
  fi
  "$drive" ilm-marker "$action" "${args[@]}" >&2 || fail "drive ilm-marker $action $direct failed"
}

drive_cbom() { # drive_cbom <--create|--check>: turns the CBOM repository on and stores a CBOM, or checks it is there
  local action="$1"
  "$drive" cbom "$action" --url "$CONSOLE_URL" --user "$admin" --password-file "$password_file" --seed-file "$seed_file" \
    --host-name "$host" --credential "$p12_file" --credential-password-file "$p12_password_file" \
    --ui-url "https://$host:10443" --ui-addr "$UI_ADDR" >&2 || fail "drive cbom $action failed"
}

# serve_targets starts the SFTP and S3 servers on the host and sets targets_fingerprint to the SFTP host key's.
serve_targets() {
  local _
  mkdir -p "$targets_dir"
  "$drive" serve-targets --sftp "$SFTP_ADDR" --s3 "$S3_ADDR" --dir "$targets_dir" --guest-host "$HOST_ALIAS" \
    --sftp-password-file "$sftp_password_file" --s3-secret-file "$s3_secret_file" >"$targets_log" 2>&1 &
  targets_pid=$!
  for _ in $(seq 20); do
    targets_fingerprint="$(sed -n 's/^drive: sftp host key //p' "$targets_log")"
    [[ -z "$targets_fingerprint" ]] || break
    kill -0 "$targets_pid" 2>/dev/null || fail "drive serve-targets stopped: $(tail -n 3 "$targets_log")"
    sleep 0.5
  done
  [[ -n "$targets_fingerprint" ]] || fail "drive serve-targets did not start"
}

# serve_logs starts the syslog and OTLP/HTTP receivers on the host, with the CA kept in logs_dir.
serve_logs() {
  local _ before
  mkdir -p "$logs_dir"
  before="$(wc -l <"$logs_log" 2>/dev/null || echo 0)"
  "$drive" serve-logs --syslog "$SYSLOG_ADDR" --otlp "$OTLP_ADDR" --dir "$logs_dir" --guest-host "$HOST_ALIAS" \
    --token-file "$logship_token_file" >>"$logs_log" 2>&1 &
  logs_pid=$!
  for _ in $(seq 20); do
    if tail -n +$((before + 1)) "$logs_log" | grep -q '^drive: otlp listening on'; then return; fi
    kill -0 "$logs_pid" 2>/dev/null || fail "drive serve-logs stopped: $(tail -n 3 "$logs_log")"
    sleep 0.5
  done
  fail "drive serve-logs did not start"
}

stop_logs() { # stop_logs: stops the receivers
  if [[ -n "$logs_pid" ]]; then
    kill "$logs_pid" 2>/dev/null || true
    wait "$logs_pid" 2>/dev/null || true
    logs_pid=""
  fi
}

drive_logship() { # drive_logship <add|outage|recover|remove>: runs that action of drive logship
  local action="$1"
  "$drive" logship "$action" --url "$CONSOLE_URL" --user "$admin" --password-file "$password_file" \
    --seed-file "$seed_file" --host-name "$host" --dir "$logs_dir" --guest-host "$HOST_ALIAS" --syslog "$SYSLOG_ADDR" \
    --otlp "$OTLP_ADDR" --token-file "$logship_token_file" --kit "$kit_file" --passphrase-file "$kit_passphrase_file" \
    --kube-addr "$KUBE_API" >&2 || { serials+=("$logs_dir"/diag/*); fail "drive logship $action failed"; }
}

# logship_test forwards the logs to the receivers, takes them down and up again and removes the destinations.
logship_test() {
  local start=$SECONDS
  rm -rf "$logs_dir" "$logs_log"
  serve_logs
  drive_logship add
  stop_logs
  drive_logship outage
  serve_logs
  drive_logship recover
  drive_logship remove
  stop_logs
  logship_tested=$((SECONDS - start))
  log "log shipping tested in ${logship_tested}s"
}

browse() { # browse <spec> [<title pattern>]: runs the tests of a test/e2e spec, or those matching, in Chromium
  local spec="$1" title="${2:-.}"
  (cd "$REPO/test/e2e" &&
    E2E_CONSOLE_URL="$CONSOLE_URL" E2E_HOST_NAME="$UI_HOST" E2E_CODE="$code" E2E_USER="$ADMIN" \
      E2E_PASSWORD="$password" E2E_SEED_FILE="$seed_file" E2E_GATEWAY="$GATEWAY" E2E_DNS="$DNS" \
      E2E_COMPONENT="$CONNECTOR_NAME" E2E_KIT_PASSPHRASE="$kit_passphrase" E2E_KIT_FILE="$kit_file" \
      E2E_SETUP_CERT_FILE="$setup_cert" E2E_ENCRYPTION="$encryption" npx --no-install playwright test "$spec" --grep "$title") >&2 ||
    fail "browser test $spec failed"
}

wizard() { # wizard <part1|part2>: answers that wizard part in the browser with E2E=1, else through the API
  local part="$1"
  if [[ "$E2E" != 1 ]]; then
    drive_wizard "$part"
    return
  fi
  case "$part" in
    part1) browse wizard.spec.ts 'wizard part 1' ;;
    part2) browse wizard.spec.ts 'wizard part 2' ;;
    *) fail "unknown wizard part $part" ;;
  esac
}

# set_up answers wizard part 1 of the VM under test once its first-boot service waits for it.
set_up() {
  preset_hidden
  if [[ "$SECUREBOOT" == 1 ]]; then secureboot_enforced; fi
  capture_setup_certificate
  if [[ "$setup_mode" == restore ]]; then drive_wizard part1; else wizard part1; fi
  seed="$(cat "$seed_file")"
}

wizard_part2() { wizard part2; }

# restore_backup restores the first VM's backup onto the second one, which waits for it.
restore_backup() {
  restoring=1
  drive_wizard restore
  restoring=""
}

# until_ready <seconds> <setup> <manager>: polls the VM's /status until it is ready within the seconds, running the
# function setup once the first-boot service waits for wizard part 1 and manager once the manager has taken over. It
# sets ready to the seconds it took.
until_ready() {
  local timeout="$1" on_setup="$2" on_manager="$3"
  local start=$SECONDS reached=false last="" set_up_done=false managed=false current elapsed state
  while :; do
    elapsed=$((SECONDS - start))
    if current="$(curl -sf --max-time 5 "$STATUS_URL")"; then
      status="$current" reached=true
      state="$(field state)/$(field step)"
      if [[ "$state" != "$last" ]]; then log "${elapsed}s $state $(field message)"; last="$state"; fi
      case "$(field state)" in
        setup)
          if ! $set_up_done; then
            "$on_setup"
            set_up_done=true
            log "$((SECONDS - start))s wizard part 1 applied"
          fi ;;
        addons | platform)
          if $set_up_done && ! $managed; then
            "$on_manager"
            managed=true
            log "$((SECONDS - start))s $on_manager done"
          fi ;;
        ready) break ;;
        *) ;; # still booting; keep polling
      esac
    elif ! $reached && [[ "$elapsed" -ge "$STATUS_TIMEOUT" ]]; then
      fail "status not reachable within ${STATUS_TIMEOUT}s"
    fi
    if [[ "$elapsed" -ge "$timeout" ]]; then
      # Once wizard part 2 has made the administrator, the console can issue the kubeconfig the capture reads with.
      if $managed; then diagnose_registration; fi
      fail "not ready within ${timeout}s"
    fi
    sleep 5
  done
  ready=$((SECONDS - start))
  $managed || fail "ready without the wizard"
}

start_vm() { # start_vm: starts the VM under test with a preset of the setup code
  if [[ "$CLUSTER" == 1 ]]; then
    HOST_ALIAS="$SEGMENT_NET.2" "$VM" segment start "$arch" "$segment_dir" || fail "the segment did not start"
    SEGMENT=1 SMBIOS_OEM="$PRESET_KEY$code_hash" "$VM" start "$mode" "$arch" "$dir" || fail "VM 1 did not start"
    return
  fi
  HOST_ALIAS="$HOST_ALIAS" SMBIOS_OEM="$PRESET_KEY$code_hash" "$VM" start "$mode" "$arch" "$dir" || fail "VM did not start"
}

ui_answers() { # ui_answers: waits until the ILM UI of the VM under test answers 200
  local answer="" _
  for _ in $(seq 12); do
    answer="$(curl -sk -o /dev/null -w '%{http_code}' --max-time 10 \
      --resolve "$host:$UI_PORT:127.0.0.1" "https://$host:$UI_PORT/administrator/" || true)"
    [[ "$answer" != 200 ]] || break
    sleep 5
  done
  [[ "$answer" == 200 ]] || fail "UI answered ${answer:-nothing}, expected 200"
}

# restore_test stops the first VM, sets up the second one on a new disk to restore and restores the first VM's
# backup onto it, then checks the first VM's credential, Keycloak and the CBOM on it.
restore_test() {
  local backups=("$targets_dir"/sftp/*.ilmbackup)
  [[ ${#backups[@]} -eq 1 && -f "${backups[0]}" ]] || fail "the SFTP target holds no single backup to restore"
  backup_file="${backups[0]}"
  "$VM" stop "$dir" || fail "the first VM did not stop"
  # The disk is not needed any more; dropping it leaves room for the second VM's.
  rm -f "$dir/disk.qcow2"
  log "first VM stopped, restoring $(basename "$backup_file") onto a second VM"
  earlier=("$code" "$code_hash" "$password" "$seed")
  dir="$restore_dir" host="$RESTORE_HOST" admin="$RESTORE_ADMIN" setup_mode=restore
  seed_file="$dir/totp.seed" setup_cert="$dir/setup-cert.pem" seed="" status=""
  serials+=("$dir/serial.log")
  draw_wizard_secrets
  start_vm
  until_ready "$RESTORE_READY_TIMEOUT" set_up restore_backup
  restored=$ready
  ui_answers
  drive_marker --check
  drive_cbom --check
  client_secret="$(cat "$client_secret_file")" || fail "drive ilm-marker kept no client secret"
  node_encryption "$CONSOLE_URL" "$host"
  node_secureboot "$CONSOLE_URL" "$host"
}

# platform_update_test installs the platform bundle of the branch, checks the marker through the ILM edge at its ILM
# version, rolls the update back with the kit and checks the marker straight through ILM Core at ILM_VERSION again.
platform_update_test() {
  local start=$SECONDS
  drive_wizard update
  updated=$((SECONDS - start))
  log "platform updated in ${updated}s"
  drive_marker --present
  start=$SECONDS
  drive_wizard rollback
  rolled_back=$((SECONDS - start))
  log "platform rolled back in ${rolled_back}s"
  drive_marker --present --direct
}

# until_back <seconds>: polls the VM's /status until it is ready again within the seconds, after a reboot.
until_back() {
  local timeout="$1" start=$SECONDS current
  status=""
  until current="$(curl -sf --max-time 5 "$STATUS_URL")" && status="$current" && [[ "$(field state)" == ready ]]; do
    [[ $((SECONDS - start)) -lt "$timeout" ]] || fail "not ready again within ${timeout}s"
    sleep 5
  done
}

# system_update_test installs the system bundle of the branch, checks the marker, power-cycles the node with nothing
# changed and checks that the appliance comes back with the marker.
system_update_test() {
  local start=$SECONDS
  drive_wizard system-update
  system_updated=$((SECONDS - start))
  log "system updated in ${system_updated}s"
  drive_marker --present
  start=$SECONDS
  drive_wizard reboot
  until_back "$READY_TIMEOUT"
  rebooted=$((SECONDS - start))
  log "back after the reboot in ${rebooted}s"
  ui_answers
  drive_marker --present
}

# drive_hsm [<flag>...]: runs drive hsm for the HSM profile of the vendor HSM with the PIN in hsm_pin_file, for
# HSM=utimaco with the sidecar image, its registry's credentials and the cfg
drive_hsm() {
  local vendor=()
  if [[ "$HSM" == utimaco ]]; then
    vendor=(--image "$UTIMACO_SIDECAR_IMAGE" --vendor-file "$utimaco_cfg"
      --registry-user "$CONTAINER_REGISTRY_USERNAME" --registry-password-file "$registry_password_file")
  fi
  "$drive" hsm --url "$CONSOLE_URL" --user "$admin" --password-file "$password_file" --seed-file "$seed_file" \
    --host-name "$host" --vendor "$HSM" --pin-file "$hsm_pin_file" --name "$host" ${vendor[@]+"${vendor[@]}"} "$@" \
    >&2 || fail "drive hsm $* failed"
}

# write_utimaco_cfg writes the cs_pkcs11_R3.cfg of the profile, its one device the simulator at the gateway, where the
# VM reaches the host, and a marker line drawn for the run that the leak check looks for.
write_utimaco_cfg() {
  utimaco_marker="boot test $(random "$SECRET_ALPHABET" 24)" || fail "could not draw the cfg's marker"
  cat >"$utimaco_cfg" <<CFG || fail "could not write $utimaco_cfg"
# $utimaco_marker
[Global]
Logging = 0
SlotCount = 10
ConnectionTimeout = 5000
CommandTimeout = 300000
KeysExternal = false
KeepAlive = true

[HSMCluster]
ClusterID = 0000
Devices = $utimaco_port@$GATEWAY
CFG
}

# start_utimaco runs the Utimaco simulator with the PIN of the profile as its token's user PIN and waits until its
# token is initialised.
start_utimaco() {
  local deadline=$((SECONDS + UTIMACO_TIMEOUT))
  utimaco_container="ilm-boot-utimaco-$PORT_OFFSET"
  docker rm -f "$utimaco_container" >/dev/null 2>&1 || true
  # The PIN reaches the container through the environment, never a command line.
  UTIMACO_USER_PIN="$hsm_pin" docker run -d --name "$utimaco_container" --platform linux/amd64 -e UTIMACO_USER_PIN \
    -p "127.0.0.1:$utimaco_port:3001" "$UTIMACO_SIM_IMAGE" >/dev/null || fail "could not start $UTIMACO_SIM_IMAGE"
  until docker exec "$utimaco_container" test -f /export/.ready 2>/dev/null; do
    [[ "$(docker inspect -f '{{.State.Running}}' "$utimaco_container" 2>/dev/null)" == true ]] ||
      fail "the Utimaco simulator exited before its token was initialised"
    ((SECONDS < deadline)) || fail "the Utimaco simulator did not initialise its token within ${UTIMACO_TIMEOUT}s"
    sleep 2
  done
  log "Utimaco simulator ready at 127.0.0.1:$utimaco_port"
}

# hsm_test saves the HSM profile and runs its self test, with HSM_REPLUG=1 after a re-plug of the YubiHSM too, and
# with HSM_REBOOT=1 once more after the VM was powered off and on.
hsm_test() {
  local start=$SECONDS replug=()
  if [[ "$HSM" == utimaco ]]; then start_utimaco; fi
  if [[ "$HSM_REPLUG" == 1 ]]; then replug=(--replug); fi
  drive_hsm ${replug[@]+"${replug[@]}"}
  if [[ "$HSM_REBOOT" == 1 ]]; then
    "$VM" stop "$dir" || fail "the VM did not stop"
    mv "$dir/serial.log" "$dir/serial-before-reboot.log" || fail "could not keep the serial log"
    serials+=("$dir/serial-before-reboot.log")
    HOST_ALIAS="$HOST_ALIAS" "$VM" start "$mode" "$arch" "$dir" || fail "the VM did not start again"
    until_back "$READY_TIMEOUT"
    log "ready again after the power cycle in $((SECONDS - start))s"
    drive_hsm --present
  fi
  hsm_tested=$((SECONDS - start))
  log "HSM profile tested in ${hsm_tested}s"
}

# drive_cluster <address|add|wait|primary> <console URL> [<flag>...]: runs drive cluster against the console
drive_cluster() {
  local action="$1" url="$2"
  shift 2
  "$drive" cluster "$action" --url "$url" --user "$admin" --password-file "$password_file" --seed-file "$seed_file" \
    --host-name "$host" "$@" >&2 || fail "drive cluster $action failed"
}

# encryption_checked: true unless the nodes run a release FROM a tag, which may not seal its volumes.
encryption_checked() { [[ "$SYSTEM_UPDATE" != 1 || "$FROM" == test ]]; }

# node_encryption <console URL> <host>: waits until the Cluster status reports the volumes of the node host sealed as
# expected, when encryption_checked.
node_encryption() {
  local url="$1" name="$2"
  encryption_checked || return 0
  drive_cluster encryption "$url" --name "$name" --encryption "$encryption"
}

# node_secureboot <console URL> <host>: with SECUREBOOT=1, waits until the Cluster status reports Secure Boot enabled on
# the node host.
node_secureboot() {
  local url="$1" name="$2"
  [[ "$SECUREBOOT" == 1 ]] || return 0
  drive_cluster secureboot "$url" --name "$name"
}

# Without its configuration, which STATE holds, a node stays in the booting stage, and its status says so.
LOCKED_STATUS='"message":"node stage booting"'

# until_locked_out <VM dir> <status URL> <apid>: waits until the status of the VM shows a node that booted without its
# configuration, as when its STATE volume did not open, then checks for TPM_LOSS_GRACE seconds that the status stays so
# and apid does not answer, and that the status still answers at the end; sets locked_out to the seconds it took. The status server runs without STATE, so its
# answer alone shows nothing.
until_locked_out() {
  local vm_dir="$1" url="$2" apid="$3" start=$SECONDS grace body
  until body="$(curl -s --max-time 5 "$url")" && [[ "$body" == *"$LOCKED_STATUS"* ]]; do
    [[ $((SECONDS - start)) -lt "$TPM_LOSS_TIMEOUT" ]] ||
      fail "the node with a new TPM did not show it is without its configuration within ${TPM_LOSS_TIMEOUT}s: ${body:-no status}"
    sleep 5
  done
  log "the node booted without its configuration after $((SECONDS - start))s; it must stay so for ${TPM_LOSS_GRACE}s"
  grace=$SECONDS
  while [[ $((SECONDS - grace)) -lt "$TPM_LOSS_GRACE" ]]; do
    body="$(curl -s --max-time 5 "$url" || true)"
    if [[ -n "$body" && "$body" != *"$LOCKED_STATUS"* ]]; then fail "the node with a new TPM moved on: $body"; fi
    if answers "$apid"; then fail "the node's apid answers with a new TPM"; fi
    sleep 5
  done
  [[ "$("$VM" status "$vm_dir")" == running ]] || fail "the VM stopped instead of waiting for its STATE volume"
  body="$(curl -s --max-time 5 "$url" || true)"
  [[ "$body" == *"$LOCKED_STATUS"* ]] || fail "the node with a new TPM stopped answering its status: ${body:-no status}"
  locked_out=$((SECONDS - start))
}

# lose_tpm <VM dir> <vm.sh mode> <variable=value>...: powers the VM off, removes its TPM state and starts it again
# with its disk and a new TPM, the variables set for vm.sh, keeping the serial log of the boots before in the leak
# check.
lose_tpm() {
  local vm_dir="$1" vm_mode="$2"
  shift 2
  "$VM" stop "$vm_dir" || fail "the VM in $vm_dir did not stop"
  rm -rf -- "$vm_dir/tpm" || fail "could not remove the TPM state of $vm_dir"
  mv "$vm_dir/serial.log" "$vm_dir/serial-before-tpm-loss.log" || fail "could not keep the serial log of $vm_dir"
  serials+=("$vm_dir/serial-before-tpm-loss.log")
  env "$@" "$VM" start "$vm_mode" "$arch" "$vm_dir" || fail "the VM in $vm_dir did not start with a new TPM"
  log "the VM in $vm_dir boots its disk with a new TPM"
}

# tpm_loss_test gives the first VM a new TPM; its node must not come back, so the restore recovers it.
tpm_loss_test() {
  lose_tpm "$dir" "$mode" HOST_ALIAS="$HOST_ALIAS"
  until_locked_out "$dir" "$STATUS_URL" "$APID"
}

# tpm_loss_replace_test gives a voting node whose manager does not lead a new TPM; its node must not come back, and
# Replace recovers it on a fresh disk and TPM.
tpm_loss_replace_test() {
  local leader target start event mark
  find_leader
  mark=$(date +%s)
  sleep "$BASELINE_SECONDS"
  find_leader
  target=$((leader % 3 + 1))
  event=$(date +%s)
  start=$SECONDS
  lose_tpm "$cluster_dir/vm$target" "${vm_modes[target]}" SEGMENT="$target"
  until_locked_out "$cluster_dir/vm$target" "http://127.0.0.1:$((18444 + PORT_OFFSET + 10 * target))/status" \
    "127.0.0.1:$((15000 + PORT_OFFSET + 10 * target))"
  probe stop >&2 || fail "drive probe did not stop"
  probe_pid=""
  probe report --event "$event" --baseline-from "$mark" >&2 || probe_verdict="drive probe report: outside the bars"
  replace_test "$target"
  tpm_replaced=$((SECONDS - start))
  log "VM $target (${NODE_HOSTS[target]}) lost its TPM and was replaced in ${tpm_replaced}s"
}

# until_setup <n>: waits until VM n's first-boot service waits for wizard part 1.
until_setup() {
  local n="$1" start=$SECONDS current
  until current="$(curl -sf --max-time 5 "http://127.0.0.1:$((18444 + PORT_OFFSET + 10 * n))/status")" &&
    [[ "$(status="$current" field state)" == setup ]]; do
    [[ $((SECONDS - start)) -lt "$STATUS_TIMEOUT" ]] || fail "VM $n does not wait for its setup within ${STATUS_TIMEOUT}s"
    sleep 5
  done
  log "VM $n waits for its setup after $((SECONDS - start))s"
}

# probe <start|stop|report> [<flag>...]: runs drive probe through the shared address, from before the primary's
# switchover to after the loss
probe() {
  local action="$1"
  shift
  "$drive" probe "$action" --dir "$probe_dir" --url "$SHARED_CONSOLE_URL" --host-name "$host" --credential "$p12_file" \
    --credential-password-file "$p12_password_file" --ui-url "https://$host:$SHARED_UI_PORT" \
    --ui-addr "127.0.0.1:$SHARED_UI_PORT" "$@"
}

# start_node <n>: draws a setup code for VM n, keeps it in vm<n>.code and starts VM n with its preset.
start_node() {
  local n="$1" code
  code="$(random "$CODE_ALPHABET" 32)" || fail "could not draw the setup code of VM $n"
  node_codes+=("$code")
  (umask 077 && printf '%s' "$code" >"$cluster_dir/vm$n.code") || fail "could not write VM $n's code"
  SEGMENT=$n SMBIOS_OEM="$PRESET_KEY$(sha256 "$code")" "$VM" start "${vm_modes[n]}" "$arch" "$cluster_dir/vm$n" ||
    fail "VM $n did not start"
}

# add_node <n>: appends the flags of drive cluster add for VM n to the array add.
add_node() {
  local n="$1"
  add+=(--node "$SEGMENT_NET.1$n" --code-file "$cluster_dir/vm$n.code" --join-host "${NODE_HOSTS[n]}")
}

# unfreeze <n>: power-cycles VM n once if its ISO install froze after the kexec, as it does under HVF at times: the
# new kernel brings up a single CPU and the serial log stays quiet for 180 s.
unfreeze() {
  local n="$1" serial="$cluster_dir/vm$1/serial.log" quiet
  while sleep 10; do
    grep -qas "Brought up 1 node, 1 CPU" "$serial" || continue
    quiet=$(($(date +%s) - $(stat -c %Y "$serial" 2>/dev/null || stat -f %m "$serial")))
    [[ "$quiet" -ge 180 ]] || continue
    log "VM $n froze after the kexec of its install (serial quiet ${quiet}s); power-cycling it"
    kill -KILL "$(cat "$cluster_dir/vm$n/qemu.pid")" 2>/dev/null || true
    sleep 2
    SEGMENT=$n SMBIOS_OEM="$PRESET_KEY$(sha256 "$(cat "$cluster_dir/vm$n.code")")" \
      "$VM" start "${vm_modes[n]}" "$arch" "$cluster_dir/vm$n" >&2 || log "VM $n did not start again"
    return
  done
}

# kube_api <n>: prints the address the API server of VM n is forwarded to.
kube_api() { echo "127.0.0.1:$((16443 + PORT_OFFSET + 10 * $1))"; }

# shared_marker: checks that the marker is readable through the shared address.
shared_marker() {
  "$drive" ilm-marker --present --url "$SHARED_CONSOLE_URL" --host-name "$host" --credential "$p12_file" \
    --credential-password-file "$p12_password_file" --ui-url "https://$host:$SHARED_UI_PORT" \
    --ui-addr "127.0.0.1:$SHARED_UI_PORT" >&2 || fail "the marker is not readable through the shared address"
}

# cluster_test grows VM 1 to three voting nodes, loses the VM that holds the console address and brings it back, then
# replaces it, adds and removes a worker, and backs the cluster up and restores it in place.
cluster_test() {
  local n start kit_args=(--kit "$kit_file" --passphrase-file "$kit_passphrase_file" --kube-addr "$KUBE_API")
  local add=() lost holder_file="$cluster_dir/holder" event mark _
  for n in 2 3; do
    serials+=("$cluster_dir/vm$n/serial.log")
    start_node "$n"
    add_node "$n"
  done
  until_setup 2
  until_setup 3
  start=$SECONDS
  drive_cluster address "$CONSOLE_URL" --virtual "$SHARED_ADDRESS" --console "$CONSOLE_ADDRESS"
  address_set=$((SECONDS - start))
  log "cluster address set in ${address_set}s"
  mkdir -p "$probe_dir"
  probe start >"$probe_dir/probe-start.log" 2>&1 &
  probe_pid=$!
  for _ in $(seq 60); do
    [[ ! -s "$probe_dir/probe.log" ]] || break
    kill -0 "$probe_pid" 2>/dev/null || fail "drive probe stopped: $(tail -n 3 "$probe_dir/probe-start.log")"
    sleep 1
  done
  [[ -s "$probe_dir/probe.log" ]] || fail "drive probe logs nothing"
  start=$SECONDS
  if [[ "${vm_modes[3]}" == iso ]]; then
    unfreeze 3 &
    unfreeze_pid=$!
  fi
  drive_cluster add "$CONSOLE_URL" "${add[@]}"
  if [[ -n "$unfreeze_pid" ]]; then kill "$unfreeze_pid" 2>/dev/null || true; fi
  unfreeze_pid=""
  added=$((SECONDS - start))
  log "VM 2 and VM 3 added in ${added}s"
  start=$SECONDS
  drive_cluster wait "$CONSOLE_URL" --nodes 3 "${kit_args[@]}"
  sized=$((SECONDS - start))
  log "cluster sized for three voting nodes in ${sized}s"
  for n in 2 3; do
    node_encryption "$CONSOLE_URL" "${NODE_HOSTS[n]}"
    node_secureboot "$CONSOLE_URL" "${NODE_HOSTS[n]}"
  done
  if [[ "$CLUSTER_KEEP" == 1 ]]; then keep_cluster; fi
  if [[ "$TPM_LOSS" == 1 ]]; then
    tpm_loss_replace_test
    return
  fi
  if [[ "$SYSTEM_UPDATE" == 1 ]]; then
    rolling_update_test
    return
  fi
  drive_cluster primary "$CONSOLE_URL" --out "$holder_file" "${kit_args[@]}"
  mark=$(date +%s)
  for n in 1 2 3; do
    if [[ "$(head -n 1 "$holder_file")" == "${NODE_HOSTS[n]}" ]]; then lost=$n; fi
  done
  [[ -n "${lost:-}" ]] || fail "the console address holder is none of the VMs"
  sleep "$BASELINE_SECONDS"
  event=$(date +%s)
  kill -KILL "$(cat "$cluster_dir/vm$lost/qemu.pid")" || fail "could not power VM $lost off"
  log "VM $lost (${NODE_HOSTS[lost]}) powered off at $event; $(sed -n 2p "$holder_file")"
  sleep "$LOSS_SECONDS"
  shared_marker
  start=$SECONDS
  SEGMENT=$lost "$VM" start "${vm_modes[lost]}" "$arch" "$cluster_dir/vm$lost" || fail "VM $lost did not start again"
  log "VM $lost powered on"
  drive_cluster wait "$SHARED_CONSOLE_URL" --nodes 3 "${kit_args[@]}"
  caught_up=$((SECONDS - start))
  log "VM $lost caught up in ${caught_up}s"
  probe stop >&2 || fail "drive probe did not stop"
  probe_pid=""
  probe report --event "$event" --baseline-from "$mark" >&2 || probe_verdict="drive probe report: outside the bars"
  replace_test "$lost"
  voting_reboot_test
  worker_test
  cluster_restore_test
  shrink_test
}

# answers <host:port>: true when a TLS server at the address presents its certificate within 10 s. Through a QEMU
# forward the connection itself succeeds even when the guest is gone.
answers() {
  local address="$1"
  timeout 10 openssl s_client -connect "$address" </dev/null 2>/dev/null | openssl x509 -noout 2>/dev/null
}

# frozen <n>: true when the last boot in VM n's serial log failed to bring up a CPU and has not finished its boot
# sequence, the log has been quiet for THAW_SECONDS, and the node's apid does not answer.
frozen() {
  local n="$1" serial="$cluster_dir/vm$1/serial.log" line quiet
  line="$(grep -an 'psci: failed to boot CPU' "$serial" | tail -n 1 | cut -d: -f1)"
  [[ -n "$line" ]] || return 1
  if tail -n "+$line" "$serial" | grep -qa '\[talos\] boot sequence: done'; then return 1; fi
  quiet=$(($(date +%s) - $(stat -c %Y "$serial" 2>/dev/null || stat -f %m "$serial")))
  [[ "$quiet" -ge "$THAW_SECONDS" ]] || return 1
  ! answers "127.0.0.1:$((15000 + PORT_OFFSET + 10 * n))"
}

# thaw <n>: power-cycles VM n each time a reboot of it froze, until it is killed, keeping the serial log of the frozen
# boot as serial-frozen-<k>.log.
thaw() {
  local n="$1" vm_dir="$cluster_dir/vm$1" k=0
  while sleep 10; do
    frozen "$n" || continue
    k=$((k + 1))
    log "VM $n froze in a reboot (a CPU not up, serial quiet ${THAW_SECONDS}s, apid silent); power-cycling it ($k)"
    kill -KILL "$(cat "$vm_dir/qemu.pid")" 2>/dev/null || true
    sleep 2
    mv "$vm_dir/serial.log" "$vm_dir/serial-frozen-$k.log"
    SEGMENT=$n "$VM" start "${vm_modes[n]}" "$arch" "$vm_dir" >&2 || log "VM $n did not start again"
  done
}

# rolling_update_test installs the system bundle of the branch on the three voting nodes through the shared address
# while thaw watches every VM, checks the marker through the address and judges the probe against the planned-work bar
# after a baseline.
rolling_update_test() {
  local n start since mark event
  for n in 1 2 3; do
    thaw "$n" &
    thaw_pids+=($!)
  done
  start=$SECONDS
  since="$(date -u +%Y-%m-%dT%H:%M:%SZ)"
  "$drive" update --url "$SHARED_CONSOLE_URL" --user "$admin" --password-file "$password_file" --seed-file "$seed_file" \
    --host-name "$host" --kind system --file "$system_bundle" --talos-version "$talos_version" \
    --kubernetes-version "$kubernetes_version" | tee "$probe_dir/update.log" >&2 || {
    collect_frozen_logs
    capture_cluster "$KUBE_API" "$since"
    fail "drive update --kind system failed"
  }
  system_updated=$((SECONDS - start))
  collect_frozen_logs
  log "cluster updated in ${system_updated}s; ${power_cycled} frozen reboot(s) power-cycled"
  shared_marker
  mark=$(date +%s)
  sleep "$BASELINE_SECONDS"
  event=$(date +%s)
  probe stop >&2 || fail "drive probe did not stop"
  probe_pid=""
  probe report --event "$event" --baseline-from "$mark" --nodes-log "$probe_dir/update.log" >&2 ||
    probe_verdict="drive probe report: outside the bars"
}

# collect_frozen_logs stops the thaw watchers and adds the serial logs of the frozen reboots they power-cycled to the
# logs scanned for secrets, counting them in power_cycled.
collect_frozen_logs() {
  local n f
  if [[ ${#thaw_pids[@]} -gt 0 ]]; then kill "${thaw_pids[@]}" 2>/dev/null || true; fi
  thaw_pids=()
  power_cycled=0
  for n in 1 2 3; do
    for f in "$cluster_dir/vm$n"/serial-frozen-*.log; do
      if [[ -f "$f" ]]; then
        serials+=("$f")
        power_cycled=$((power_cycled + 1))
      fi
    done
  done
}

# replace_test <n> powers VM n off again, replaces it with a fresh VM under the same host name and address and waits
# until the cluster is sized again; the API server of every node must then reach a pod on the replacement.
replace_test() {
  local n="$1" s survivor="" start vias=() add=()
  for s in 1 2 3; do
    if [[ "$s" != "$n" ]]; then survivor=$s; fi
    vias+=(--via "$(kube_api "$s")")
  done
  # The kit's kubeconfig names VM 1's address, which only VM 1's API server certificate holds; every one holds the
  # shared address.
  local kit_args=(--kit "$kit_file" --passphrase-file "$kit_passphrase_file" --kube-addr "$(kube_api "$survivor")"
    --kube-server-name "$SHARED_ADDRESS")
  start=$SECONDS
  kill -KILL "$(cat "$cluster_dir/vm$n/qemu.pid")" || fail "could not power VM $n off"
  log "VM $n (${NODE_HOSTS[n]}) powered off to be replaced"
  drive_cluster replace "$SHARED_CONSOLE_URL" --name "${NODE_HOSTS[n]}"
  replaced=$((SECONDS - start))
  log "VM $n replaced in ${replaced}s"
  if [[ "${NODE_HOSTS[n]}" == "$first_node" ]]; then first_node=${NODE_HOSTS[n % 3 + 1]}; fi
  # A fresh disk, firmware variables and TPM; the old serial log stays in the leak check.
  rm -rf -- "$cluster_dir/vm$n/disk.qcow2" "$cluster_dir/vm$n/vars.fd" "$cluster_dir/vm$n/tpm"
  mv "$cluster_dir/vm$n/serial.log" "$cluster_dir/vm$n/serial-replaced.log" || fail "could not keep VM $n's serial log"
  serials+=("$cluster_dir/vm$n/serial-replaced.log")
  start=$SECONDS
  vm_modes[n]=disk
  start_node "$n"
  until_setup "$n"
  add_node "$n"
  drive_cluster add "$SHARED_CONSOLE_URL" "${add[@]}"
  drive_cluster wait "$SHARED_CONSOLE_URL" --nodes 3 "${kit_args[@]}"
  rejoined=$((SECONDS - start))
  log "the replacement of VM $n joined and the cluster is sized again in ${rejoined}s"
  drive_cluster proxy "$SHARED_CONSOLE_URL" --name "${NODE_HOSTS[n]}" "${vias[@]}" "${kit_args[@]}"
  node_encryption "$SHARED_CONSOLE_URL" "${NODE_HOSTS[n]}"
  node_secureboot "$SHARED_CONSOLE_URL" "${NODE_HOSTS[n]}"
}

# find_leader: waits until the three voting nodes are settled, the kit's API server reached through VM 1's, and sets
# leader to the number of the VM whose manager leads.
find_leader() {
  local n leader_file="$cluster_dir/leader" leader_host
  drive_cluster wait "$SHARED_CONSOLE_URL" --nodes 3 --kit "$kit_file" --passphrase-file "$kit_passphrase_file" \
    --kube-addr "$KUBE_API" --kube-server-name "$SHARED_ADDRESS" --out "$leader_file"
  leader_host="$(cat "$leader_file")" || fail "drive cluster wait wrote no leader"
  leader=""
  for n in 1 2 3; do
    if [[ "${NODE_HOSTS[n]}" == "$leader_host" ]]; then leader=$n; fi
  done
  [[ -n "$leader" ]] || fail "the leader ${leader_host:-(none)} is none of the VMs"
}

# voting_reboot_test reboots a voting node whose manager does not lead, drained first, and waits until the cluster is
# settled again.
voting_reboot_test() {
  local leader target start
  find_leader
  target=$((leader % 3 + 1))
  start=$SECONDS
  drive_cluster reboot "$SHARED_CONSOLE_URL" --name "${NODE_HOSTS[target]}"
  drive_cluster wait "$SHARED_CONSOLE_URL" --nodes 3 --kit "$kit_file" --passphrase-file "$kit_passphrase_file" \
    --kube-addr "$(kube_api "$leader")" --kube-server-name "$SHARED_ADDRESS"
  voting_rebooted=$((SECONDS - start))
  log "VM $target (${NODE_HOSTS[target]}) rebooted and the cluster settled again in ${voting_rebooted}s"
}

# shrink_test removes the voting node whose manager leads, so that three voting nodes go down to two: the platform
# shrinks to one copy of each, and the leader hands the removal over to another manager, which ends it. The cluster
# must then settle at that sizing, every quorum queue on the one broker member, and the marker be readable through
# the shared address.
shrink_test() {
  local leader survivor start since
  find_leader
  survivor=$((leader % 3 + 1))
  start=$SECONDS
  since="$(date -u +%Y-%m-%dT%H:%M:%SZ)"
  "$drive" cluster remove --url "$SHARED_CONSOLE_URL" --user "$admin" --password-file "$password_file" --seed-file "$seed_file" \
    --host-name "$host" --name "${NODE_HOSTS[leader]}" >&2 || {
    capture_cluster "$(kube_api "$survivor")" "$since"
    fail "drive cluster remove failed"
  }
  drive_cluster wait "$SHARED_CONSOLE_URL" --nodes 2 --kit "$kit_file" --passphrase-file "$kit_passphrase_file" \
    --kube-addr "$(kube_api "$survivor")" --kube-server-name "$SHARED_ADDRESS"
  shared_marker
  shrunk=$((SECONDS - start))
  log "VM $leader (${NODE_HOSTS[leader]}), the leader's node, removed and two voting nodes settled in ${shrunk}s"
}

# capture_cluster <API server address> <RFC 3339 time>: saves, into diag_dir, the managers' logs since that time, of
# their current and previous runs, without PodSecurity warnings, every pod, the status of the CloudNativePG Cluster,
# the RabbitmqCluster and the Appliance, and the manager lease, through the API server at that address with the kit's
# kubeconfig, which is deleted again. The files join the leak check.
capture_cluster() {
  local addr="$1" since="$2" kubeconfig="$cluster_dir/diag.kubeconfig" pod
  local k=(kubectl --kubeconfig "$kubeconfig" --server "https://$addr" --tls-server-name "$SHARED_ADDRESS"
    --request-timeout 30s)
  mkdir -p "$diag_dir"
  log "capturing the cluster's state into $diag_dir"
  "$drive" kubeconfig --kit "$kit_file" --passphrase-file "$kit_passphrase_file" --out "$kubeconfig" >/dev/null ||
    { log "could not write the kit's kubeconfig"; return 0; }
  "${k[@]}" get pods -A -o wide >"$diag_dir/pods.txt" 2>&1 || true
  "${k[@]}" get clusters.postgresql.cnpg.io -A -o json 2>&1 |
    jq '.items[] | {name: .metadata.name, instances: .spec.instances, status}' >"$diag_dir/cnpg.json" 2>&1 || true
  "${k[@]}" get rabbitmqclusters.rabbitmq.com -A -o json 2>&1 |
    jq '.items[] | {name: .metadata.name, replicas: .spec.replicas, status}' >"$diag_dir/rabbitmq.json" 2>&1 || true
  "${k[@]}" get appliances.appliance.otilm.com -o json 2>&1 |
    jq '.items[] | {name: .metadata.name, status}' >"$diag_dir/appliance.json" 2>&1 || true
  "${k[@]}" -n appliance-system get leases -o wide >"$diag_dir/leases.txt" 2>&1 || true
  for pod in $("${k[@]}" -n appliance-system get pods -l app.kubernetes.io/name=appliance-manager -o name 2>/dev/null); do
    "${k[@]}" -n appliance-system logs "$pod" --since-time "$since" 2>&1 | grep -v PodSecurity \
      >"$diag_dir/${pod#pod/}.log" || true
    # A manager that gave up the lead restarted; its run before that holds the steps it ran.
    "${k[@]}" -n appliance-system logs "$pod" --previous --since-time "$since" 2>&1 | grep -v PodSecurity \
      >"$diag_dir/${pod#pod/}.previous.log" || true
  done
  rm -f "$kubeconfig"
  serials+=("$diag_dir"/*)
}

# fits_fourth_vm: true when the host has FOURTH_VM_GIB of memory or more.
fits_fourth_vm() {
  local bytes kib
  if [[ "$(uname -s)" == Darwin ]]; then
    bytes="$(sysctl -n hw.memsize)"
  else
    # awk prints the KiB only: an older mawk prints a product above 2^31 in exponent form.
    kib="$(awk '/^MemTotal:/ { print $2 }' /proc/meminfo)"
    bytes=$((${kib:-0} * 1024))
  fi
  [[ "${bytes:-0}" -ge $((FOURTH_VM_GIB << 30)) ]]
}

# worker_test adds VM 4, which joins as a worker beside three voting nodes, and removes it again.
worker_test() {
  local start add=() kit_args=(--kit "$kit_file" --passphrase-file "$kit_passphrase_file" --kube-addr "$KUBE_API"
    --kube-server-name "$SHARED_ADDRESS")
  if ! fits_fourth_vm; then
    worker=skipped
    log "skipped adding and removing a worker: the host has less than ${FOURTH_VM_GIB} GiB of memory for a fourth VM"
    return
  fi
  start=$SECONDS
  serials+=("$cluster_dir/vm4/serial.log")
  start_node 4
  until_setup 4
  add_node 4
  drive_cluster add "$SHARED_CONSOLE_URL" "${add[@]}"
  drive_cluster wait "$SHARED_CONSOLE_URL" --nodes 4 "${kit_args[@]}"
  log "VM 4 joined as a worker after $((SECONDS - start))s"
  drive_cluster remove "$SHARED_CONSOLE_URL" --name "${NODE_HOSTS[4]}"
  drive_cluster wait "$SHARED_CONSOLE_URL" --nodes 3 "${kit_args[@]}"
  worker=$((SECONDS - start))
  log "VM 4 added and removed in ${worker}s"
}

# cluster_restore_test backs the cluster up to the SFTP and S3 servers on the host and restores the backup in place.
cluster_restore_test() {
  local start=$SECONDS backups
  serve_targets
  drive_wizard backup "$targets_fingerprint"
  backups=("$targets_dir"/sftp/*.ilmbackup)
  [[ ${#backups[@]} -eq 1 && -f "${backups[0]}" ]] || fail "the SFTP target holds no single backup to restore"
  backup_file="${backups[0]}"
  drive_wizard restore-in-place
  shared_marker
  restored_in_place=$((SECONDS - start))
  log "backed up and restored in place in ${restored_in_place}s"
}

# keep_cluster stops the probe and exits, leaving the cluster running and the files to drive it in VM 1's directory.
keep_cluster() {
  probe stop >&2 || fail "drive probe did not stop"
  probe_pid=""
  (umask 077 && printf '%s' "$password" >"$dir/password") || fail "could not write the password"
  trap - EXIT
  rm -f "$cluster_dir"/vm?.code "$dir/setup.code"
  log "cluster kept running; files to drive it are in $dir"
  echo "KEPT $ready"
  exit 0
}

# stop_cluster stops the probe, VM 2 to VM 4 and the segment.
stop_cluster() {
  # probe_pid is the subshell's; drive itself is stopped through its pid file.
  if [[ -n "$probe_pid" ]]; then
    "$drive" probe stop --dir "$probe_dir" >/dev/null 2>&1 || true
    kill "$probe_pid" 2>/dev/null || true
  fi
  "$VM" stop "$cluster_dir/vm2"
  "$VM" stop "$cluster_dir/vm3"
  "$VM" stop "$cluster_dir/vm4"
  "$VM" segment stop "$segment_dir"
}

if [[ "$CLUSTER" == 1 && "$E2E$RESTORE$BUNDLE$PLATFORM_UPDATE" != 0000 ]]; then
  fail "CLUSTER=1 runs apart from E2E=1, RESTORE=1, BUNDLE=1 and PLATFORM_UPDATE=1"
fi
if [[ "$PLATFORM_UPDATE" == 1 && "$RESTORE" == 1 ]]; then fail "PLATFORM_UPDATE=1 and RESTORE=1 run apart"; fi
case "$SECUREBOOT" in
  0 | 1) ;;
  wrongkey) [[ "$E2E$RESTORE$BUNDLE$PLATFORM_UPDATE$SYSTEM_UPDATE$CLUSTER$TPM" == 0000000 && "$media" == iso ]] ||
    fail "SECUREBOOT=wrongkey runs the ISO and no other scenario" ;;
  *) fail "SECUREBOOT is 1 or wrongkey" ;;
esac
case "$TPM" in
  0) [[ "$TPM_LOSS" == 0 ]] || fail "TPM_LOSS=1 needs TPM=1" ;;
  1) [[ "$SECUREBOOT" == 1 ]] ||
    fail "TPM=1 needs SECUREBOOT=1: without it the node seals its volumes with the node key" ;;
  *) fail "TPM is 0 or 1" ;;
esac
if [[ "$TPM_LOSS" == 1 ]]; then
  [[ "$BUNDLE$PLATFORM_UPDATE$SYSTEM_UPDATE$CLUSTER_KEEP" == 0000 ]] ||
    fail "TPM_LOSS=1 runs apart from BUNDLE=1, PLATFORM_UPDATE=1, SYSTEM_UPDATE=1 and CLUSTER_KEEP=1"
  # A single node recovers by the restore of its backup on a fresh install.
  if [[ "$CLUSTER" != 1 ]]; then RESTORE=1; fi
fi
case "$HSM" in
  0) [[ "$HSM_REPLUG$HSM_REBOOT" == 00 ]] || fail "HSM_REPLUG=1 and HSM_REBOOT=1 need HSM" ;;
  softhsm) [[ "$HSM_REPLUG" == 0 ]] || fail "HSM_REPLUG=1 needs HSM=yubihsm"
    hsm_pin="$(random "$SECRET_ALPHABET" 16)" || fail "could not draw the HSM PIN" ;;
  yubihsm) [[ -n "${USB_HOST:-}" ]] || fail "HSM=yubihsm needs USB_HOST=vendorid=0x1050,productid=0x0030"
    [[ -n "${YUBIHSM_PIN:-}" ]] || fail "HSM=yubihsm needs the YubiHSM's PIN in YUBIHSM_PIN"
    # The PIN stays out of the environment of the processes the run starts, the VMs among them.
    hsm_pin="$YUBIHSM_PIN" && unset YUBIHSM_PIN ;;
  utimaco) [[ "$(uname -s)/$(uname -m)/$arch" == Linux/x86_64/amd64 ]] ||
      fail "HSM=utimaco runs on an amd64 Linux host for arch amd64 only: the Utimaco simulator hangs under emulation"
    [[ "$HSM_REPLUG" == 0 ]] || fail "HSM_REPLUG=1 needs HSM=yubihsm"
    command -v docker >/dev/null || fail "HSM=utimaco needs docker to run the Utimaco simulator"
    [[ -n "${UTIMACO_SIM_IMAGE:-}" ]] || fail "HSM=utimaco needs the Utimaco simulator image in UTIMACO_SIM_IMAGE"
    [[ "${UTIMACO_SIDECAR_IMAGE:-}" =~ ^([^/@[:space:]]*[.:][^/@[:space:]]*|localhost)/[^@[:space:]]+@sha256:[a-f0-9]{64}$ ]] ||
      fail "HSM=utimaco needs the vendor sidecar image by registry host and digest in UTIMACO_SIDECAR_IMAGE"
    [[ -n "${CONTAINER_REGISTRY_USERNAME:-}" && -n "${CONTAINER_REGISTRY_PASSWORD:-}" ]] ||
      fail "HSM=utimaco needs CONTAINER_REGISTRY_USERNAME and CONTAINER_REGISTRY_PASSWORD for the sidecar image"
    [[ -n "${UTIMACO_PIN:-}" ]] || fail "HSM=utimaco needs the token's user PIN in UTIMACO_PIN"
    # The PIN and the password stay out of the environment of the processes the run starts, the VMs among them.
    hsm_pin="$UTIMACO_PIN" registry_password="$CONTAINER_REGISTRY_PASSWORD"
    unset UTIMACO_PIN CONTAINER_REGISTRY_PASSWORD
    # vm.sh: the VM reaches the simulator on the host and the sidecar image's registry.
    export EGRESS=1 ;;
  *) fail "HSM is softhsm, yubihsm or utimaco" ;;
esac
if [[ "$HSM" != 0 && ( "$CLUSTER$RESTORE$PLATFORM_UPDATE$SYSTEM_UPDATE" != 0000 || "$SECUREBOOT" == wrongkey ) ]]; then
  fail "HSM runs apart from CLUSTER=1, RESTORE=1, TPM_LOSS=1, PLATFORM_UPDATE=1, SYSTEM_UPDATE=1 and SECUREBOOT=wrongkey"
fi
if [[ "$SYSTEM_UPDATE" == 1 ]]; then
  [[ "$RESTORE$PLATFORM_UPDATE" == 00 ]] || fail "SYSTEM_UPDATE=1 runs apart from RESTORE=1 and PLATFORM_UPDATE=1"
  [[ "$media" == qcow2 ]] || fail "SYSTEM_UPDATE=1 boots a qcow2"
  [[ -n "$FROM" ]] || fail "SYSTEM_UPDATE=1 needs FROM=<tag|test>"
  [[ -f "$system_bundle" ]] || fail "$system_bundle not found, make it with KIND=system test/boot/bundle.sh"
  # shellcheck disable=SC2016 # yq and build/lib.sh are expanded by the inner shell
  read -r version talos_version kubernetes_version < <(cd "$REPO" && ARCH="$arch" bash -c 'source build/lib.sh &&
    yq ".version + \" \" + .talos.version + \" \" + .talos.kubernetes" release.yaml') ||
    fail "could not read release.yaml"
  manager_image="${REGISTRY:-localhost:5005}/manager:$version-$arch"
  from_version="$FROM"
  if [[ "$FROM" == test ]]; then from_version=0.0.0-test; fi
  export IMAGE="$REPO/out/$arch/previous/ilm-appliance-$from_version-$arch$media_suffix.qcow2"
  if [[ ! -f "$IMAGE" ]]; then
    "$REPO/test/boot/previous.sh" "$FROM" "$arch" || fail "could not build the appliance of $FROM"
  fi
fi
for d in "$first_dir" "$restore_dir"; do
  "$VM" stop "$d" >/dev/null 2>&1 || true
  rm -rf "$d"
done
if [[ "$CLUSTER" == 1 ]]; then
  for d in "$cluster_dir/vm2" "$cluster_dir/vm3" "$cluster_dir/vm4"; do "$VM" stop "$d" >/dev/null 2>&1 || true; done
  "$VM" segment stop "$segment_dir" >/dev/null 2>&1 || true
  rm -rf "$cluster_dir"
fi
mkdir -p "$dir"
(cd "$REPO" && go build -o "$drive" ./test/boot/drive) || fail "could not build test/boot/drive"
if [[ "$E2E" == 1 ]]; then
  [[ -d "$REPO/test/e2e/node_modules/@playwright/test" ]] || fail "test/e2e has no node_modules: run npm ci there"
fi
if [[ "$PLATFORM_UPDATE" == 1 ]]; then
  [[ -f "$platform_bundle" ]] || fail "$platform_bundle not found, make it with SAME_ILM=1 test/boot/bundle.sh"
fi
if [[ "$BUNDLE" == 1 ]]; then
  [[ -f "$bundle_file" ]] || fail "$bundle_file not found, make it with test/boot/bundle.sh"
  command -v jq >/dev/null || fail "jq is required"
  # shellcheck disable=SC2016 # yq and build/lib.sh are expanded by the inner shell
  curl_refs="$(cd "$REPO" && ARCH="$arch" bash -c 'source build/lib.sh &&
    yq ".images[] | select(.ref | test(\"^hub\\.omnitrustregistry\\.com/ilm/curl:\")) | .ref" release.yaml')" ||
    fail "could not read release.yaml"
  [[ -n "$curl_refs" && "$curl_refs" != *$'\n'* ]] || fail "release.yaml does not name exactly one curl image"
  curl_digest="$(bundle_digest "$bundle_file" "$curl_refs")" || fail "the bundle does not list $curl_refs once"
  bundle_image="$ZOT/${curl_refs%:*}@$curl_digest"
fi
trap 'rm -f "$kit_file" "$kit_passphrase_file" "$sftp_password_file" "$s3_secret_file" "$p12_file" "$logship_token_file" \
    "$p12_password_file" "$restored_kit_file" "$client_secret_file" "$hsm_pin_file" "$registry_password_file" \
    "$first_dir/admin.password" "$first_dir/setup.code" "$restore_dir/admin.password" "$restore_dir/setup.code" \
    "$view_kubeconfig"
  if [[ -n "$utimaco_container" ]]; then docker rm -f "$utimaco_container" >/dev/null 2>&1 || true; fi
  if [[ -n "$targets_pid" ]]; then kill "$targets_pid" 2>/dev/null || true; fi
  if [[ -n "$logs_pid" ]]; then kill "$logs_pid" 2>/dev/null || true; fi
  if [[ -n "$unfreeze_pid" ]]; then kill "$unfreeze_pid" 2>/dev/null || true; fi
  if [[ ${#thaw_pids[@]} -gt 0 ]]; then kill "${thaw_pids[@]}" 2>/dev/null || true; fi
  "$VM" stop "$first_dir"
  if [[ "$RESTORE" == 1 ]]; then "$VM" stop "$restore_dir"; fi
  if [[ "$CLUSTER" == 1 ]]; then
    stop_cluster
    rm -f "$cluster_dir"/vm?.code "$cluster_dir"/vm?/totp.seed "$cluster_dir/diag.kubeconfig"
  fi' EXIT
draw_wizard_secrets
if [[ "$SECUREBOOT" == wrongkey ]]; then wrongkey_test; fi
(umask 077 && printf '%s' "$kit_passphrase" >"$kit_passphrase_file" &&
  printf '%s' "$sftp_password" >"$sftp_password_file" && printf '%s' "$s3_secret" >"$s3_secret_file" &&
  printf '%s' "$p12_password" >"$p12_password_file" && printf '%s' "$hsm_pin" >"$hsm_pin_file" &&
  printf '%s' "$registry_password" >"$registry_password_file" && printf '%s' "$logship_token" >"$logship_token_file") ||
  fail "could not write the secret files"
if [[ "$HSM" == utimaco ]]; then write_utimaco_cfg; fi
start_vm
until_ready "$READY_TIMEOUT" set_up wizard_part2
ui_answers

answer="$(curl -sk -o /dev/null -w '%{http_code}' --max-time 10 "$CONSOLE_URL/healthz" || true)"
[[ "$answer" == 200 ]] || fail "console health check answered ${answer:-nothing}, expected 200"
# ILM 2.19.0 refuses certificate sign-in through the ILM edge, which check needs; ILMSettingsApplied stays False then.
if [[ "$PLATFORM_UPDATE" == 1 ]]; then drive_wizard credential; else registering=1; drive_wizard check; fi
if [[ "$E2E" == 1 ]]; then
  browse settings.spec.ts
  log "console settings changed in the browser"
fi
# With E2E=1 the browser issued the kit; drive then only checks it.
drive_wizard kit
if encryption_checked; then
  node_encryption "$CONSOLE_URL" "$host"
  node_secureboot "$CONSOLE_URL" "$host"
  # The Cluster page is reached once the kit is confirmed.
  if [[ "$E2E" == 1 ]]; then browse cluster.spec.ts; fi
fi
if [[ "$RESTORE" == 1 ]]; then
  drive_marker --create
  drive_cbom --create
fi
if [[ "$SYSTEM_UPDATE" == 1 && "$CLUSTER" != 1 ]]; then drive_marker --create; fi
if [[ "$PLATFORM_UPDATE" == 1 ]]; then drive_marker --create --direct; fi
if [[ "$CLUSTER" == 1 ]]; then
  drive_marker --create
else
  serve_targets
  drive_wizard backup "$targets_fingerprint"
fi
drive_wizard access
# The bundle and the audit export are collected once the setup is complete and checked for every secret of the wizard.
# A system update from a tag skips them, as it skips the encryption checks: the release FROM may predate them.
if [[ "$SYSTEM_UPDATE" != 1 || "$FROM" == test ]]; then drive_wizard support; fi
if [[ "$LOGSHIP" == 1 ]]; then logship_test; fi
if [[ "$CLUSTER" == 1 ]]; then cluster_test; fi
if [[ "$BUNDLE" == 1 ]]; then drive_wizard bundle-load; fi
if [[ "$PLATFORM_UPDATE" == 1 ]]; then platform_update_test; fi
if [[ "$SYSTEM_UPDATE" == 1 && "$CLUSTER" != 1 ]]; then system_update_test; fi
first_ready=$ready
if [[ "$HSM" != 0 ]]; then hsm_test; fi
if [[ "$TPM_LOSS" == 1 && "$CLUSTER" != 1 ]]; then tpm_loss_test; fi
if [[ "$RESTORE" == 1 ]]; then restore_test; fi

if leaked; then
  fail "serial log contains key material or a secret of the wizard"
fi

logship_suffix=""
if [[ -n "$logship_tested" ]]; then logship_suffix=" logship $logship_tested"; fi
pass() { echo "PASS $*$logship_suffix"; }

if [[ -n "$probe_verdict" ]]; then fail "$probe_verdict"; fi
if [[ "$TPM_LOSS" == 1 && "$CLUSTER" == 1 ]]; then
  pass "$first_ready sized $sized replaced after TPM loss $tpm_replaced"
elif [[ "$TPM_LOSS" == 1 ]]; then
  pass "$first_ready locked out $locked_out restored $restored"
elif [[ "$RESTORE" == 1 ]]; then
  pass "$first_ready restored $restored"
elif [[ "$PLATFORM_UPDATE" == 1 ]]; then
  pass "$first_ready updated $updated rolled back $rolled_back"
elif [[ "$SYSTEM_UPDATE" == 1 && "$CLUSTER" == 1 ]]; then
  pass "$first_ready sized $sized system updated $system_updated power-cycled $power_cycled"
elif [[ "$SYSTEM_UPDATE" == 1 ]]; then
  pass "$first_ready system updated $system_updated rebooted $rebooted"
elif [[ "$HSM" != 0 ]]; then
  pass "$first_ready hsm $hsm_tested"
elif [[ "$CLUSTER" == 1 ]]; then
  pass "$first_ready address $address_set added $added sized $sized caught up $caught_up replaced $replaced" \
    "rejoined $rejoined voting rebooted $voting_rebooted worker $worker restored $restored_in_place shrunk $shrunk"
else
  pass "$first_ready"
fi
