#!/usr/bin/env bash
# Tests build/secureboot.sh: sign then verify with the same and with another certificate, the key identities, and that
# no key bytes reach the script's output. Needs openssl, osslsigncode, python3 and tar.
set -euo pipefail
cd "$(dirname "$0")/../.."

script="$PWD/build/secureboot.sh"
work="$(mktemp -d)"
trap 'rm -rf -- "$work"' EXIT
failures=0

pass() { echo "ok   $1"; }
fail() { echo "FAIL $1" >&2; failures=$((failures + 1)); }
check() { # check <name> <command...>: the command must succeed; on failure its output is shown
  local name="$1" out
  shift
  if out="$("$@" 2>&1)"; then pass "$name"; else fail "$name"; printf "     %s\n" "${out//$'\n'/$'\n     '}" >&2; fi
}
check_not() { # check_not <name> <command...>: the command must fail; if it succeeds its output is shown
  local name="$1" out
  shift
  if out="$("$@" 2>&1)"; then fail "$name"; printf "     %s\n" "${out//$'\n'/$'\n     '}" >&2; else pass "$name"; fi
}

# make_keys <dir> <name> writes the three files the imager reads: the UKI signing key and certificate (a CA
# certificate with TLS but no code-signing usage, as talosctl makes it) and the PCR signing key.
make_keys() {
  local dir="$1" name="$2"
  mkdir -p "$dir"
  openssl req -x509 -newkey rsa:2048 -nodes -days 2 -subj "/O=$name" -keyout "$dir/uki-signing-key.pem" \
    -out "$dir/uki-signing-cert.pem" -addext basicConstraints=critical,CA:TRUE \
    -addext keyUsage=critical,digitalSignature,keyCertSign -addext extendedKeyUsage=serverAuth,clientAuth 2>/dev/null
  openssl genrsa -out "$dir/pcr-signing-key.pem" 2048 2>/dev/null
}

# make_efi <file> writes a minimal PE32+ EFI application, which Authenticode can sign.
make_efi() {
  local file="$1"
  python3 - "$file" <<'PY'
import struct, sys
opt = struct.pack("<HBBIIIIIQIIHHHHHHIIIIHHQQQQII", 0x20B, 0, 0, 0x200, 0, 0, 0x1000, 0x1000, 0x400000, 0x1000, 0x200,
                  0, 0, 0, 0, 0, 0, 0x2000, 0x200, 0, 10, 0, 0, 0, 0, 0, 0, 0, 16)
opt += b"\0" * (16 * 8)
coff = struct.pack("<HHIIIHH", 0x8664, 1, 0, 0, 0, len(opt), 0x22)
section = struct.pack("<8sIIIIIIHHI", b".text", 0x10, 0x1000, 0x200, 0x200, 0, 0, 0, 0, 0x60000020)
dos = b"MZ" + b"\0" * 58 + struct.pack("<I", 0x40)
image = dos + b"PE\0\0" + coff + opt + section
image = image.ljust(0x200, b"\0") + b"\xc3".ljust(0x200, b"\0")
open(sys.argv[1], "wb").write(image)
PY
}

make_keys "$work/a" key-a
make_keys "$work/b" key-b
make_efi "$work/unsigned.efi"
cp "$work/unsigned.efi" "$work/signed.efi"

check "sign succeeds" "$script" sign "$work/signed.efi" "$work/a"
check "verify accepts the signing certificate" "$script" verify "$work/signed.efi" "$work/a/uki-signing-cert.pem"
check_not "verify refuses another certificate" "$script" verify "$work/signed.efi" "$work/b/uki-signing-cert.pem"
cp "$work/signed.efi" "$work/tampered.efi"
printf '\xc4' | dd of="$work/tampered.efi" bs=1 seek=$((0x200)) conv=notrunc 2>/dev/null
check_not "verify refuses a changed image" "$script" verify "$work/tampered.efi" "$work/a/uki-signing-cert.pem"
check_not "verify refuses an unsigned image" "$script" verify "$work/unsigned.efi" "$work/a/uki-signing-cert.pem"

# make_installer <tar> <layer>...: an installer image tar of the layer directories, in this order, shaped like the
# imager's: docker-save layout, gzip-compressed layers named by hash, entries under ./ with directory entries.
make_installer() {
  local out="$1" layers="" n=0 layer stage
  shift
  stage="$(mktemp -d "$work/stage.XXXXXX")"
  for layer in "$@"; do
    (cd "$layer" && tar -czf "$stage/layer$n.tar.gz" .)
    layers="$layers${layers:+,}\"layer$n.tar.gz\""
    n=$((n + 1))
  done
  printf '[{"Layers":[%s]}]' "$layers" >"$stage/manifest.json"
  (cd "$stage" && tar -cf "$out" manifest.json layer*.tar.gz)
}

# The signed UKI travels in the installer image at usr/install/<arch>/vmlinuz.efi, in a layer after the base layer.
layer="$work/layer"
mkdir -p "$layer/usr/install/amd64" "$work/base/usr/lib"
touch "$work/base/usr/lib/base-file"
cp "$work/signed.efi" "$layer/usr/install/amd64/vmlinuz.efi"
make_installer "$work/installer.tar" "$work/base" "$layer"
check "verify reads the UKI of an installer image" "$script" verify "$work/installer.tar" "$work/a/uki-signing-cert.pem"
check_not "verify refuses an installer image of another key" "$script" verify "$work/installer.tar" "$work/b/uki-signing-cert.pem"

# A later layer that deletes the UKI leaves the image without one; one that replaces it decides which key signs it.
mkdir -p "$work/del/usr/install/amd64"
touch "$work/del/usr/install/amd64/.wh.vmlinuz.efi"
make_installer "$work/deleted.tar" "$layer" "$work/del"
check_not "verify refuses an installer image whose UKI a later layer deleted" "$script" verify "$work/deleted.tar" "$work/a/uki-signing-cert.pem"

mkdir -p "$work/rep/usr/install/amd64"
cp "$work/unsigned.efi" "$work/rep/usr/install/amd64/vmlinuz.efi"
"$script" sign "$work/rep/usr/install/amd64/vmlinuz.efi" "$work/b" >/dev/null 2>&1
make_installer "$work/replaced.tar" "$layer" "$work/rep"
check "verify checks the UKI a later layer replaced" "$script" verify "$work/replaced.tar" "$work/b/uki-signing-cert.pem"
check_not "verify refuses the replaced UKI's old key" "$script" verify "$work/replaced.tar" "$work/a/uki-signing-cert.pem"

# An opaque marker (.wh..wh..opq) hides everything below its directory that earlier layers hold, but not what its own
# layer adds. It counts in the UKI's directory, in an ancestor of it and in the root.
for dir in usr/install/amd64 usr/install usr .; do
  name="opaque-${dir//\//_}"
  mkdir -p "$work/$name/$dir"
  touch "$work/$name/$dir/.wh..wh..opq"
  make_installer "$work/$name.tar" "$layer" "$work/$name"
  check_not "verify refuses an installer image whose UKI an opaque marker in $dir hid" "$script" verify "$work/$name.tar" "$work/a/uki-signing-cert.pem"
  mkdir -p "$work/$name-keep/usr/install/amd64"
  touch "$work/$name-keep/$dir/.wh..wh..opq"
  cp "$work/signed.efi" "$work/$name-keep/usr/install/amd64/vmlinuz.efi"
  make_installer "$work/$name-keep.tar" "$layer" "$work/$name-keep"
  check "verify keeps the UKI added beside an opaque marker in $dir" "$script" verify "$work/$name-keep.tar" "$work/a/uki-signing-cert.pem"
done

# A layer that cannot be read must fail the check, not be skipped.
corrupt="$work/corrupt"
mkdir -p "$corrupt"
(cd "$layer" && tar -czf "$corrupt/layer0.tar.gz" .)
echo "not an archive" >"$corrupt/layer1.tar.gz"
printf '[{"Layers":["layer0.tar.gz","layer1.tar.gz"]}]' >"$corrupt/manifest.json"
(cd "$corrupt" && tar -cf "$work/corrupt.tar" manifest.json layer0.tar.gz layer1.tar.gz)
check_not "verify refuses an installer image with an unreadable layer" "$script" verify "$work/corrupt.tar" "$work/a/uki-signing-cert.pem"

# A later layer that puts a file or a symlink where a directory above the UKI was removes everything below it, and a
# link in place of the UKI is no UKI.
for dir in usr/install/amd64 usr/install usr; do
  for kind in file symlink; do
    name="replaced-${dir//\//_}-$kind"
    mkdir -p "$work/$name/$(dirname "$dir")"
    if [[ "$kind" == file ]]; then touch "$work/$name/$dir"; else ln -s /elsewhere "$work/$name/$dir"; fi
    make_installer "$work/$name.tar" "$layer" "$work/$name"
    check_not "verify refuses an installer image whose $dir became a $kind" "$script" verify "$work/$name.tar" "$work/a/uki-signing-cert.pem"
  done
done
mkdir -p "$work/linked/usr/install/amd64"
ln -s /elsewhere "$work/linked/usr/install/amd64/vmlinuz.efi"
make_installer "$work/linked.tar" "$layer" "$work/linked"
check_not "verify refuses a symlink in place of the UKI" "$script" verify "$work/linked.tar" "$work/a/uki-signing-cert.pem"

# make_layer <layer.tar.gz> <entry>...: a layer of raw entries, in this order, for what a directory tree cannot hold:
# dir:<name> (the name as given, so with or without a trailing slash), file:<name>:<source file>, symlink:<name>:<target>.
make_layer() {
  python3 - "$@" <<'PY'
import sys, tarfile
with tarfile.open(sys.argv[1], "w:gz", format=tarfile.GNU_FORMAT) as tar:
    for entry in sys.argv[2:]:
        kind, name, *rest = entry.split(":")
        info = tarfile.TarInfo(name)
        if kind == "dir":
            info.type, info.mode = tarfile.DIRTYPE, 0o755
            tar.addfile(info)
        elif kind == "symlink":
            info.type, info.linkname = tarfile.SYMTYPE, rest[0]
            tar.addfile(info)
        else:
            data = open(rest[0], "rb").read()
            info.size, info.mode = len(data), 0o644
            with open(rest[0], "rb") as f:
                tar.addfile(info, f)
PY
}

# assemble_installer <tar> <layer.tar.gz>...: an installer image tar of the layers, in this order.
assemble_installer() {
  local out="$1" layers="" layer stage
  shift
  stage="$(mktemp -d "$work/assemble.XXXXXX")"
  for layer in "$@"; do
    cp "$layer" "$stage"
    layers="$layers${layers:+,}\"$(basename "$layer")\""
  done
  printf '[{"Layers":[%s]}]' "$layers" >"$stage/manifest.json"
  (cd "$stage" && tar -cf "$out" manifest.json -- *.tar.gz)
}

uki=usr/install/amd64/vmlinuz.efi
make_layer "$work/kernel.tar.gz" "file:$uki:$work/signed.efi"
cert="$work/a/uki-signing-cert.pem"

# A directory where the UKI was, in a later layer, leaves no UKI.
make_layer "$work/kernel-dir.tar.gz" "dir:$uki/"
assemble_installer "$work/kernel-dir.tar" "$work/kernel.tar.gz" "$work/kernel-dir.tar.gz"
check_not "verify refuses an installer image whose UKI became a directory" "$script" verify "$work/kernel-dir.tar" "$cert"
make_layer "$work/kernel-dir2.tar.gz" "dir:$uki"
assemble_installer "$work/kernel-dir2.tar" "$work/kernel.tar.gz" "$work/kernel-dir2.tar.gz"
check_not "verify refuses an installer image whose UKI became a directory without a slash" "$script" verify "$work/kernel-dir2.tar" "$cert"

# In one layer a non-directory above the UKI hides it, whichever entry comes first.
make_layer "$work/hidden1.tar.gz" "file:$uki:$work/signed.efi" "symlink:usr/install/amd64:/elsewhere"
assemble_installer "$work/hidden1.tar" "$work/hidden1.tar.gz"
check_not "verify refuses a UKI below a symlink of its own layer" "$script" verify "$work/hidden1.tar" "$cert"
make_layer "$work/hidden2.tar.gz" "symlink:usr/install/amd64:/elsewhere" "file:$uki:$work/signed.efi"
assemble_installer "$work/hidden2.tar" "$work/hidden2.tar.gz"
check_not "verify refuses a UKI below a symlink listed before it" "$script" verify "$work/hidden2.tar" "$cert"

# A directory entry that only updates metadata, with or without the slash, leaves the UKI in place.
for slash in "" /; do
  make_layer "$work/meta.tar.gz" "dir:usr$slash" "dir:usr/install$slash" "dir:usr/install/amd64$slash"
  assemble_installer "$work/meta.tar" "$work/kernel.tar.gz" "$work/meta.tar.gz"
  check "verify keeps the UKI under metadata-only directory entries (slash: '${slash}')" "$script" verify "$work/meta.tar" "$cert"
done

want_cert="$(openssl x509 -in "$work/a/uki-signing-cert.pem" -outform DER | openssl dgst -sha256 -r | cut -d' ' -f1 | tr a-f A-F | sed 's/../&:/g; s/:$//')"
want_pcr="$(openssl pkey -in "$work/a/pcr-signing-key.pem" -pubout -outform DER | openssl dgst -sha256 -r | cut -d' ' -f1 | tr a-f A-F | sed 's/../&:/g; s/:$//')"
# The script's temporary files must be gone after a successful and a failed verify.
mkdir "$work/tmp"
TMPDIR="$work/tmp" "$script" verify "$work/signed.efi" "$work/a/uki-signing-cert.pem" >/dev/null 2>&1
check "verify leaves no temporary file after success" test -z "$(ls -A "$work/tmp")"
TMPDIR="$work/tmp" "$script" verify "$work/signed.efi" "$work/b/uki-signing-cert.pem" >/dev/null 2>&1 || true
check "verify leaves no temporary file after failure" test -z "$(ls -A "$work/tmp")"

check "certificate fingerprint" test "$("$script" fingerprint cert "$work/a/uki-signing-cert.pem")" == "$want_cert"
check "PCR key fingerprint" test "$("$script" fingerprint pcr "$work/a/pcr-signing-key.pem")" == "$want_pcr"

# The output of every command must hold no key bytes: neither a PEM header nor a line of a key body.
output="$({ "$script" sign "$work/signed.efi" "$work/a" && "$script" verify "$work/signed.efi" "$work/a/uki-signing-cert.pem" &&
  "$script" fingerprint pcr "$work/a/pcr-signing-key.pem"; } 2>&1)"
if grep -q -e 'PRIVATE KEY' <<<"$output"; then fail "output has no PEM header"; else pass "output has no PEM header"; fi
leaked=0
for key in "$work/a/uki-signing-key.pem" "$work/a/pcr-signing-key.pem"; do
  while read -r line; do
    [[ "${#line}" -lt 32 ]] || ! grep -qF -e "$line" <<<"$output" || leaked=1
  done < <(grep -v -e '^-----' "$key")
done
if [[ "$leaked" == 0 ]]; then pass "output has no key body"; else fail "output has no key body"; fi

check_not "sign refuses a key directory without the key" "$script" sign "$work/signed.efi" "$work/missing"

[[ "$failures" == 0 ]] || { echo "$failures check(s) failed" >&2; exit 1; }
echo "all checks passed"
