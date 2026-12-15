#!/usr/bin/env bash
# Runs an appliance VM in QEMU for the boot test.
#
#   vm.sh start <iso|disk> <arch> <dir>   start a VM with its state in <dir>
#   vm.sh stop <dir>                      stop it
#   vm.sh status <dir>                    print running or stopped
#   vm.sh segment start <arch> <dir>      start the shared segment of a cluster test, its state in <dir>
#   vm.sh segment stop <dir>              stop it
#
# iso:  boots out/<arch>/ilm-appliance-<version>-<arch>.iso with a blank disk; the disk comes first in the boot
#       order, so an installed disk boots before the CD.
# disk: boots a copy of out/<arch>/ilm-appliance-<version>-<arch>.qcow2.
# IMAGE, when set, names the ISO or qcow2 file to boot instead.
# SECUREBOOT=1 boots the Secure Boot media, out/<arch>/ilm-appliance-<version>-<arch>-secureboot.{iso,qcow2} (see
# build/lib.sh SECUREBOOT_KEY_DIR), under OVMF that enforces Secure Boot with an empty variable store, in which the
# media enrol their own signing certificate at first boot. SECUREBOOT_ENROL=<certificate PEM> enrols that certificate
# as platform, key exchange and signature key instead (needs virt-fw-vars, python3-virt-firmware), so that media
# signed by another key are refused. Only amd64 enforces: on Linux with KVM (ovmf package) and on macOS under TCG,
# which is slow (about 90 s to the maintenance mode of the ISO). Elsewhere vm.sh refuses to start: arm64 firmware
# under HVF does not enforce Secure Boot, and no arm64 variant was verified.
# TPM=1, which needs SECUREBOOT=1, gives the VM a TPM 2.0 emulated by swtpm, its state in <dir>/tpm/, kept when the VM
# starts again; removing that directory gives the VM a new TPM. Without Secure Boot the node would not seal its volumes
# to the TPM. The socket of swtpm is in TMPDIR, as <dir> may be longer than a socket path can be.
# A disk already in <dir> is reused, so starting again resumes from it. Every VM has an SMBIOS system UUID derived
# from <dir>, the same each time it starts: QEMU's default, all zeros, gives a node without a TPM no key for its
# volumes.
#
# Hosts: macOS on Apple silicon (arm64, HVF, edk2 from Homebrew's qemu); Linux with KVM (amd64 with OVMF from the
# ovmf package, arm64 with AAVMF from qemu-efi-aarch64). The guest has no route out (restrict=on) and a
# virtio-rng device. Host forwards, bound to 127.0.0.1: 18443->8443 (console), 18444->8444 (status), 10443->443 (UI),
# 15000->50000 (apid), 16443->6443 (the cluster's API server). HOST_ALIAS, when set, is an unused address of QEMU's
# user network at which the guest reaches 127.0.0.1 ports 2222 (SFTP), 9000 (S3), 6514 (syslog) and 4318 (OTLP/HTTP)
# of the host, through guest forwards that run nc; nothing else of the host is reachable. PORT_OFFSET, when set, is
# added to every host port and to those four ports of both sides, so that the VM runs beside others.
# CPUS, MEM and DISK override 4 / 12G / 50G (DISK applies when the disk is created). SMBIOS_OEM, when set, is passed
# to the guest as an SMBIOS type 11 OEM string (no commas). Serial log: <dir>/serial.log.
# EXTRA_DISK=<size> adds a second blank disk with serial ilm-data (created with the VM). It sits at a fixed PCI
# address because a device in the automatic order would rename the NIC and lose its static address.
# USB_HOST=vendorid=0x<vvvv>,productid=0x<pppp> passes the host's USB device of that vendor and product to the VM
# through an xHCI controller at a fixed PCI address, as EXTRA_DISK's; QEMU attaches it again when it is plugged in
# again. QEMU must be allowed to open the device: on Linux the user needs write access to its node in /dev/bus/usb.
# EGRESS=1 lifts restrict=on from the VM's user network: the guest then reaches the Internet through QEMU's NAT and
# the host's 127.0.0.1 ports at the gateway 10.0.2.2. A segment's VMs never have it.
#
# Several VMs share one segment, like appliances on one LAN: test/boot/segdhcp is the switch at 127.0.0.1 UDP port
# 17700+PORT_OFFSET, with a DHCP server that leases <net>.1n to VM n (SEGMENT_NET, default 10.0.1), and a gateway
# QEMU without a guest is the segment's router <net>.1 and DNS server <net>.3 (a user network, no route out). The
# gateway forwards host ports, bound to 127.0.0.1 and with the offset PORT_OFFSET+10n for VM n and PORT_OFFSET for the
# shared address <net>.100: 18443->8443, 18444->8444, 10443->443, 15000->50000, 16443->6443; the shared 18443 goes to
# the console address <net>.101 instead. A VM started with
# SEGMENT=<n> (1..4) has the segment's NIC (enp0s17, MAC 52:54:00:77:00:1n) instead of a user network of its own, so it
# has none of the forwards above and no HOST_ALIAS. HOST_ALIAS, when set for segment start, is an unused address of
# the segment at which the gateway forwards the SFTP, S3, syslog and OTLP ports to the host as above. Segment log: <dir>/segdhcp.log.
set -euo pipefail

REPO="$(cd "$(dirname "$0")/../.." && pwd)"

log() { echo "[vm] $*" >&2; }
die() { log "error: $*"; exit 1; }

usage() { sed -n '2,8p' "$0" >&2; exit 2; }

first_file() { # first_file <path>...: prints the first path that exists
  local f
  for f in "$@"; do
    if [[ -f "$f" ]]; then echo "$f"; return 0; fi
  done
  return 1
}

secureboot() { [[ -n "${SECUREBOOT:-}" && "$SECUREBOOT" != 0 ]]; }
tpm() { [[ -n "${TPM:-}" && "$TPM" != 0 ]]; }

sha256() { # sha256 <text>: prints the hex SHA-256 of text
  local text="$1"
  if command -v sha256sum >/dev/null; then printf '%s' "$text" | sha256sum; else printf '%s' "$text" | shasum -a 256; fi |
    cut -d' ' -f1
}

# uuid <dir> prints the SMBIOS system UUID of the VM in <dir>, a version 4 UUID made of the hash of <dir>.
uuid() {
  local h
  h="$(sha256 "$1")"
  echo "${h:0:8}-${h:8:4}-4${h:13:3}-8${h:17:3}-${h:20:12}"
}

# tpm_failed <dir> <message>: dies with the message and the end of swtpm's log, which holds its reasons.
tpm_failed() {
  local dir="$1" message="$2"
  log "--- last lines of $dir/swtpm.log ---"
  tail -n 20 "$dir/swtpm.log" >&2 2>/dev/null || true
  # Ubuntu confines swtpm with an AppArmor profile, which may deny it the state directory or the socket.
  if command -v aa-status >/dev/null; then aa-status 2>/dev/null | grep -i swtpm >&2 || true; fi
  die "$message"
}

tpm_socket() {
  local dir="$1"
  echo "${TMPDIR:-/tmp}/swtpm-$(sha256 "$dir" | head -c 12).sock"
}

# start_tpm <dir> starts swtpm for the VM in <dir> and sets TPM_ARGS to the QEMU flags of its device.
start_tpm() {
  local dir="$1" socket
  command -v swtpm >/dev/null || die "swtpm is required for TPM=1, install the swtpm package"
  socket="$(tpm_socket "$dir")"
  stop_tpm "$dir"
  mkdir -p "$dir/tpm"
  rm -f "$socket"
  # --terminate ends swtpm once QEMU closes the connection, a VM killed included.
  swtpm socket --tpm2 --tpmstate "dir=$dir/tpm" --ctrl "type=unixio,path=$socket" --terminate \
    --log "file=$dir/swtpm.log,level=1" --pid "file=$dir/swtpm.pid" --daemon || tpm_failed "$dir" "swtpm did not start"
  for _ in $(seq 20); do
    [[ -S "$socket" ]] && break
    sleep 0.5
  done
  [[ -S "$socket" ]] || tpm_failed "$dir" "swtpm opened no socket at $socket"
  TPM_ARGS=(-chardev "socket,id=chrtpm,path=$socket" -tpmdev "emulator,id=tpm0,chardev=chrtpm"
            -device "tpm-tis,tpmdev=tpm0")
}

stop_tpm() { # stop_tpm <dir>: stops the swtpm of the VM in <dir>, if one runs
  local dir
  dir="$(cd "$1" 2>/dev/null && pwd)" || return 0 # same absolute spelling start gives swtpm
  local pid _
  if pid_running "$dir/swtpm.pid" "$dir/tpm"; then
    pid="$(cat "$dir/swtpm.pid")"
    kill "$pid" 2>/dev/null || true
    # The state is written on exit; removing or reusing it before then races with swtpm.
    for _ in $(seq 10); do
      pid_running "$dir/swtpm.pid" "$dir/tpm" || break
      sleep 0.5
    done
    if pid_running "$dir/swtpm.pid" "$dir/tpm"; then kill -9 "$pid" 2>/dev/null || true; fi
  fi
  rm -f "$dir/swtpm.pid"
}

# secure_firmware <arch> <host> sets QEMU, MACHINE, CODE and VARS of a VM that enforces Secure Boot, or dies where
# the host cannot run one. The vars template must be empty (setup mode), not the one that carries Microsoft's keys.
secure_firmware() {
  local arch="$1" host="$2" accel share
  [[ "$arch" == amd64 ]] || die "SECUREBOOT runs amd64 VMs only, not $arch: no arm64 firmware was verified to enforce it"
  QEMU=qemu-system-x86_64
  case "$host" in
    Linux/x86_64)
      accel=(-accel kvm -cpu host)
      CODE="$(first_file /usr/share/OVMF/OVMF_CODE_4M.secboot.fd)" ||
        die "OVMF Secure Boot firmware not found, install the ovmf package"
      VARS=/usr/share/OVMF/OVMF_VARS_4M.fd ;;
    Darwin/arm64)
      share="$(brew --prefix qemu)/share/qemu"
      accel=(-accel tcg -cpu max)
      CODE="$share/edk2-x86_64-secure-code.fd"
      VARS="$share/edk2-i386-vars.fd" ;;
    *) die "SECUREBOOT cannot run on $host: it needs Linux x86_64 with KVM or macOS on Apple silicon under TCG" ;;
  esac
  # The secure firmware needs system management mode and a flash that only that mode can write.
  MACHINE=(-machine "q35,smm=on" "${accel[@]}" -global "driver=cfi.pflash01,property=secure,value=on")
}

# firmware <arch> sets QEMU, MACHINE, CODE and VARS for this host.
firmware() {
  local arch="$1" host share
  host="$(uname -s)/$(uname -m)"
  if secureboot; then
    secure_firmware "$arch" "$host"
    [[ -f "$CODE" && -f "$VARS" ]] || die "firmware $CODE or variables $VARS not found"
    return
  fi
  case "$host/$arch" in
    Darwin/arm64/arm64)
      share="$(brew --prefix qemu)/share/qemu"
      QEMU=qemu-system-aarch64
      MACHINE=(-machine "virt,highmem=on" -accel hvf -cpu host -device virtio-gpu-pci)
      CODE="$share/edk2-aarch64-code.fd"
      VARS="$share/edk2-arm-vars.fd" ;;
    Linux/x86_64/amd64)
      QEMU=qemu-system-x86_64
      MACHINE=(-machine q35 -accel kvm -cpu host)
      CODE="$(first_file /usr/share/OVMF/OVMF_CODE_4M.fd /usr/share/OVMF/OVMF_CODE.fd)" ||
        die "OVMF firmware not found, install the ovmf package"
      VARS="${CODE/CODE/VARS}" ;;
    Linux/aarch64/arm64)
      QEMU=qemu-system-aarch64
      MACHINE=(-machine virt -accel kvm -cpu host -device virtio-gpu-pci)
      CODE="$(first_file /usr/share/AAVMF/AAVMF_CODE.fd)" ||
        die "AAVMF firmware not found, install the qemu-efi-aarch64 package"
      VARS=/usr/share/AAVMF/AAVMF_VARS.fd ;;
    *) die "cannot run a $arch VM with hardware acceleration on $host" ;;
  esac
  [[ -f "$VARS" ]] || die "UEFI variables template $VARS not found"
}

# enrol <certificate PEM> <vars file> makes the certificate the platform, key exchange and signature key of the store.
enrol() {
  local cert="$1" vars="$2" owner=11111111-2222-3333-4444-555555555555
  command -v virt-fw-vars >/dev/null || die "virt-fw-vars is required to enrol a key, install python3-virt-firmware"
  virt-fw-vars --inplace "$vars" --set-pk "$owner" "$cert" --add-kek "$owner" "$cert" --add-db "$owner" "$cert" --sb ||
    die "could not enrol $cert"
}

running() { # running <dir>: true only if the pid file names a live QEMU started for <dir>
  local dir pid
  dir="$(cd "$1" 2>/dev/null && pwd)" || return 1 # same absolute spelling start gives QEMU
  pid="$(cat "$dir/qemu.pid" 2>/dev/null)" || return 1
  # A stale pid file may name an unrelated process that reused the pid; only our QEMU has this pid file
  # on its command line.
  ps -p "$pid" -o command= 2>/dev/null | grep -qF -- "$dir/qemu.pid"
}

start() {
  local mode="$1" arch="$2" dir="$3" version name
  version="$(sed -n 's/^version: *//p' "$REPO/release.yaml")"
  name="ilm-appliance-$version-$arch"
  if secureboot; then name+=-secureboot; fi
  if tpm && ! secureboot; then
    die "TPM=1 needs SECUREBOOT=1: without Secure Boot the node seals its volumes with the node key, not the TPM"
  fi
  firmware "$arch"
  mkdir -p "$dir"
  dir="$(cd "$dir" && pwd)"
  running "$dir" && die "a VM is already running in $dir"
  if [[ -n "${HOST_ALIAS:-}" ]]; then
    command -v nc >/dev/null || die "nc is required for the guest forwards to the host"
  fi

  local drives=(-drive "if=none,id=hd0,file=$dir/disk.qcow2,format=qcow2,discard=unmap"
                -device "virtio-blk-pci,drive=hd0,bootindex=0,serial=ilm-system")
  case "$mode" in
    iso)
      local iso="${IMAGE:-$REPO/out/$arch/$name.iso}"
      [[ -f "$iso" ]] || die "$iso not found, run make images ARCH=$arch"
      [[ -f "$dir/disk.qcow2" ]] || qemu-img create -q -f qcow2 "$dir/disk.qcow2" "${DISK:-50G}"
      drives+=(-drive "if=none,id=cd0,file=$iso,media=cdrom,readonly=on"
               -device "virtio-scsi-pci,id=scsi0" -device "scsi-cd,drive=cd0,bootindex=1") ;;
    disk)
      local image="${IMAGE:-$REPO/out/$arch/$name.qcow2}"
      [[ -f "$image" ]] || die "$image not found, run make images ARCH=$arch"
      if [[ ! -f "$dir/disk.qcow2" ]]; then
        cp "$image" "$dir/disk.qcow2"
        if [[ -n "${DISK:-}" ]]; then qemu-img resize -q "$dir/disk.qcow2" "$DISK"; fi
      fi ;;
    *) usage ;;
  esac
  if [[ -n "${EXTRA_DISK:-}" ]]; then
    [[ -f "$dir/extra.qcow2" ]] || qemu-img create -q -f qcow2 "$dir/extra.qcow2" "$EXTRA_DISK"
    drives+=(-drive "if=none,id=hd1,file=$dir/extra.qcow2,format=qcow2,discard=unmap"
             -device "virtio-blk-pci,drive=hd1,addr=0x10,serial=ilm-data")
  fi
  if [[ ! -f "$dir/vars.fd" ]]; then
    cp "$VARS" "$dir/vars.fd"
    if [[ -n "${SECUREBOOT_ENROL:-}" ]]; then enrol "$SECUREBOOT_ENROL" "$dir/vars.fd"; fi
  fi

  local o="${PORT_OFFSET:-0}" nic
  if [[ -n "${SEGMENT:-}" ]]; then
    [[ "$SEGMENT" =~ ^[1-4]$ ]] || die "SEGMENT is 1, 2, 3 or 4"
    local port=$((17700 + o))
    nic=(-netdev "dgram,id=n0,local.type=inet,local.host=127.0.0.1,local.port=$((port + 10 + SEGMENT)),remote.type=inet,remote.host=127.0.0.1,remote.port=$port"
         -device "virtio-net-pci,netdev=n0,mac=52:54:00:77:00:1$SEGMENT,addr=0x11")
  else
    local fwd="hostfwd=tcp:127.0.0.1:$((18443 + o))-:8443,hostfwd=tcp:127.0.0.1:$((18444 + o))-:8444"
    fwd+=",hostfwd=tcp:127.0.0.1:$((10443 + o))-:443,hostfwd=tcp:127.0.0.1:$((15000 + o))-:50000"
    fwd+=",hostfwd=tcp:127.0.0.1:$((16443 + o))-:6443"
    if [[ -n "${HOST_ALIAS:-}" ]]; then
      fwd+="$(host_forwards "$HOST_ALIAS" "$o")"
    fi
    local restrict=restrict=on,
    if [[ "${EGRESS:-0}" == 1 ]]; then restrict=""; fi
    nic=(-netdev "user,id=n0,$restrict$fwd" -device "virtio-net-pci,netdev=n0")
  fi
  local smbios=() usb=()
  if [[ -n "${SMBIOS_OEM:-}" ]]; then smbios=(-smbios "type=11,value=$SMBIOS_OEM"); fi
  if [[ -n "${USB_HOST:-}" ]]; then
    [[ "$USB_HOST" =~ ^vendorid=0x[0-9a-fA-F]{4},productid=0x[0-9a-fA-F]{4}$ ]] ||
      die "USB_HOST is vendorid=0x<vvvv>,productid=0x<pppp>"
    usb=(-device "qemu-xhci,id=xhci,addr=0x12" -device "usb-host,bus=xhci.0,$USB_HOST")
  fi
  TPM_ARGS=()
  if tpm; then start_tpm "$dir"; fi
  : >"$dir/serial.log"
  "$QEMU" -name "appliance-$arch-$mode" "${MACHINE[@]}" -smp "${CPUS:-4}" -m "${MEM:-12G}" \
    -drive "if=pflash,format=raw,readonly=on,file=$CODE" \
    -drive "if=pflash,format=raw,file=$dir/vars.fd" \
    "${drives[@]}" \
    "${nic[@]}" \
    -device virtio-rng-pci \
    ${smbios[@]+"${smbios[@]}"} \
    ${usb[@]+"${usb[@]}"} \
    -uuid "$(uuid "$dir")" \
    ${TPM_ARGS[@]+"${TPM_ARGS[@]}"} \
    -display none \
    -serial "file:$dir/serial.log" \
    -pidfile "$dir/qemu.pid" -daemonize
  log "started $mode $arch in $dir (pid $(cat "$dir/qemu.pid"))"
}

stop() {
  local dir="$1" pid
  if ! running "$dir"; then
    stop_tpm "$dir"
    log "no VM running in $dir"
    return 0
  fi
  pid="$(cat "$dir/qemu.pid")"
  kill "$pid"
  for _ in $(seq 20); do
    running "$dir" || break
    sleep 0.5
  done
  if running "$dir"; then kill -9 "$pid"; fi
  stop_tpm "$dir"
  log "stopped pid $pid"
}

pid_running() { # pid_running <pid file> <pattern>: true only if the pid file names a live process matching pattern
  local pidfile="$1" pattern="$2" pid
  pid="$(cat "$pidfile" 2>/dev/null)" || return 1
  ps -p "$pid" -o command= 2>/dev/null | grep -qF -- "$pattern"
}

# host_forwards <alias> <offset>: prints the guest forwards from the alias to the host's SFTP, S3, syslog and OTLP ports
host_forwards() {
  local alias="$1" o="$2" port
  for port in $((2222 + o)) $((9000 + o)) $((6514 + o)) $((4318 + o)); do
    printf ',guestfwd=tcp:%s:%s-cmd:nc 127.0.0.1 %s' "$alias" "$port" "$port"
  done
}

segment_start() {
  local arch="$1" dir="$2" net="${SEGMENT_NET:-10.0.1}" o="${PORT_OFFSET:-0}" fwd="" n off addr console
  firmware "$arch"
  mkdir -p "$dir"
  dir="$(cd "$dir" && pwd)"
  pid_running "$dir/segdhcp.pid" "$dir/segdhcp" && die "a segment is already running in $dir"
  (cd "$REPO" && go build -o "$dir/segdhcp" ./test/boot/segdhcp) || die "could not build test/boot/segdhcp"
  "$dir/segdhcp" -port $((17700 + o)) -net "$net" -vms 4 >>"$dir/segdhcp.log" 2>&1 &
  echo $! >"$dir/segdhcp.pid"
  for n in 0 1 2 3 4; do
    off=$((o + 10 * n)) addr="$net.1$n" console="$net.1$n"
    if [[ $n == 0 ]]; then addr="$net.100" console="$net.101"; fi
    fwd+=",hostfwd=tcp:127.0.0.1:$((18443 + off))-$console:8443,hostfwd=tcp:127.0.0.1:$((18444 + off))-$addr:8444"
    fwd+=",hostfwd=tcp:127.0.0.1:$((10443 + off))-$addr:443,hostfwd=tcp:127.0.0.1:$((15000 + off))-$addr:50000"
    fwd+=",hostfwd=tcp:127.0.0.1:$((16443 + off))-$addr:6443"
  done
  if [[ -n "${HOST_ALIAS:-}" ]]; then
    command -v nc >/dev/null || die "nc is required for the guest forwards to the host"
    fwd+="$(host_forwards "$HOST_ALIAS" "$o")"
  fi
  # The gateway's own DHCP server is never heard: segdhcp drops its answers.
  "$QEMU" -name appliance-gateway -machine none -nodefaults -display none \
    -netdev "user,id=u,net=$net.0/24,host=$net.1,dns=$net.3,dhcpstart=$net.200,restrict=on$fwd" \
    -netdev hubport,id=h0,hubid=0,netdev=u \
    -netdev "dgram,id=d,local.type=inet,local.host=127.0.0.1,local.port=$((17710 + o)),remote.type=inet,remote.host=127.0.0.1,remote.port=$((17700 + o))" \
    -netdev hubport,id=h1,hubid=0,netdev=d \
    -pidfile "$dir/gateway.pid" -daemonize 2>&1 | { grep -v "hub 0 with no nics" || true; } >&2
  log "started the segment $net.0/24 in $dir (switch pid $(cat "$dir/segdhcp.pid"), gateway pid $(cat "$dir/gateway.pid"))"
}

segment_stop() {
  local given="$1" dir name
  dir="$(cd "$given" 2>/dev/null && pwd)" || { log "no segment in $given"; return 0; }
  for name in gateway segdhcp; do
    if pid_running "$dir/$name.pid" "$dir/"; then kill "$(cat "$dir/$name.pid")"; fi
    rm -f "$dir/$name.pid"
  done
  log "stopped the segment in $dir"
}

case "${1:-}" in
  segment)
    case "${2:-}" in
      start) [[ $# -eq 4 ]] || usage; segment_start "$3" "$4" ;;
      stop) [[ $# -eq 3 ]] || usage; segment_stop "$3" ;;
      *) usage ;;
    esac ;;
  start) [[ $# -eq 4 ]] || usage; start "$2" "$3" "$4" ;;
  stop) [[ $# -eq 2 ]] || usage; stop "$2" ;;
  status) [[ $# -eq 2 ]] || usage; if running "$2"; then echo running; else echo stopped; fi ;;
  *) usage ;;
esac
