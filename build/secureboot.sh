#!/usr/bin/env bash
# Signs and verifies the UEFI binaries of the Secure Boot media, and prints the identities of the signing keys.
#
#   secureboot.sh sign <image> <key-dir>         signs the EFI binary <image> in place with <key-dir>/uki-signing-{key,cert}.pem
#   secureboot.sh verify <image> <cert>          checks that <cert> signed <image>: an EFI binary, or an installer image
#                                                tar, whose usr/install/<arch>/vmlinuz.efi (the signed UKI) is checked
#   secureboot.sh fingerprint cert <cert>        SHA-256 of the certificate, as colon-separated hex
#   secureboot.sh fingerprint pcr <pcr-key>      SHA-256 of the public key of the PCR signing key, as the node reports it
#
# <key-dir> holds the files the imager reads: uki-signing-key.pem, uki-signing-cert.pem and pcr-signing-key.pem. Key
# bytes are only passed to the tools as file names; nothing here prints them.
#
# verify does not use sbverify: the certificates talosctl makes have no code-signing usage, which sbverify and
# osslsigncode's own chain check refuse. The check is the signature itself, made by <cert>, over the digest of the image.
set -euo pipefail
export LC_ALL=C

log() { echo "[secureboot] $*" >&2; }
die() { log "error: $*"; exit 1; }
need() {
  local tool="$1"
  command -v "$tool" >/dev/null || die "$tool is required"
}

# colon_hex prints the hex digest on stdin as upper-case pairs separated by colons.
colon_hex() { tr 'a-f' 'A-F' | sed 's/../&:/g; s/:$//'; }
digest_hex() { openssl dgst -sha256 -r | cut -d' ' -f1; }

fingerprint() {
  local kind="${1:-}" file="${2:-}"
  need openssl
  [[ -f "$file" ]] || die "fingerprint $kind: $file is not a file"
  case "$kind" in
    cert) openssl x509 -in "$file" -outform DER | digest_hex | colon_hex ;;
    pcr) openssl pkey -in "$file" -pubout -outform DER | digest_hex | colon_hex ;;
    *) die "fingerprint: want cert or pcr, not $kind" ;;
  esac
}

# tmp and work are global: the EXIT trap runs after the function returned, when its locals are gone.
tmp="" work=""

sign() {
  local image="$1" keydir="$2"
  need osslsigncode
  [[ -f "$image" ]] || die "sign: $image is not a file"
  [[ -f "$keydir/uki-signing-key.pem" && -f "$keydir/uki-signing-cert.pem" ]] ||
    die "sign: $keydir needs uki-signing-key.pem and uki-signing-cert.pem"
  tmp="$(mktemp -u "$image.XXXXXX")" # osslsigncode refuses to overwrite a file
  trap '[[ -z "${tmp:-}" ]] || rm -f -- "$tmp"' EXIT
  osslsigncode sign -h sha256 -certs "$keydir/uki-signing-cert.pem" -key "$keydir/uki-signing-key.pem" \
    -in "$image" -out "$tmp" >/dev/null || die "sign: cannot sign $image"
  mv -f -- "$tmp" "$image"
  tmp=""
  log "signed $(basename "$image") with certificate $(fingerprint cert "$keydir/uki-signing-cert.pem")"
}

# verify_efi <efi> <cert> <workdir>
verify_efi() {
  local efi="$1" cert="$2" work="$3" want calculated
  # The signature is checked with openssl and the digest it covers with osslsigncode, as neither accepts the
  # certificate's purpose together with its digest in one call.
  osslsigncode extract-signature -in "$efi" -out "$work/signature.der" >/dev/null 2>&1 || return 1
  openssl smime -verify -inform DER -in "$work/signature.der" -noverify -binary -signer "$work/signer.pem" \
    -out "$work/signed-content.bin" >/dev/null 2>&1 || return 1
  want="$(fingerprint cert "$cert")"
  [[ "$(fingerprint cert "$work/signer.pem")" == "$want" ]] || return 1
  calculated="$(osslsigncode verify -in "$efi" 2>/dev/null | sed -n 's/^Calculated message digest *: *\([0-9A-Fa-f]*\).*/\1/p' | head -n1)"
  [[ -n "$calculated" ]] || return 1
  od -An -v -tx1 "$work/signed-content.bin" | tr -d ' \n' | tr 'A-F' 'a-f' | grep -q "$(tr 'A-F' 'a-f' <<<"$calculated")"
}

# uki_files <tar> <dir> extracts the signed UKIs of an installer image tar (docker save layout) into <dir> as the image
# holds them: the layers are applied in order, so a later layer replaces a UKI of an earlier one, and a whiteout
# (.wh.<name>, or an opaque directory .wh..wh..opaque) in a later layer removes it. A UKI is stored as
# uki-<path with / as _>.efi.
uki_files() {
  local tar="$1" dir="$2" layer member path target
  need jq
  while read -r layer; do
    tar -xOf "$tar" "$layer" >"$dir/layer.tar"
    while read -r member; do
      path="${member#./}"
      case "$path" in
        */.wh..wh..opaque) target="${path%/.wh..wh..opaque}/" ;;
        .wh.*) target="${path#.wh.}" ;;
        */.wh.*) target="${path%/*}/${path##*/.wh.}" ;;
        *) continue ;;
      esac
      rm -f -- "$dir"/uki-"${target//\//_}"*
    done < <(tar -tf "$dir/layer.tar")
    while read -r member; do
      path="${member#./}"
      tar -xOf "$dir/layer.tar" "$member" >"$dir/uki-${path//\//_}"
    done < <(tar -tf "$dir/layer.tar" | grep -E '^(\./)?usr/install/[^/]+/vmlinuz\.efi$' || true)
  done < <(tar -xOf "$tar" manifest.json | jq -r '.[].Layers[]')
  rm -f -- "$dir/layer.tar"
  compgen -G "$dir/uki-*.efi" >/dev/null || die "verify: $tar has no usr/install/<arch>/vmlinuz.efi"
}

verify() {
  local image="$1" cert="$2" efi checked=0
  need osslsigncode
  need openssl
  [[ -f "$image" ]] || die "verify: $image is not a file"
  [[ -f "$cert" ]] || die "verify: $cert is not a file"
  work="$(mktemp -d)"
  trap '[[ -z "${work:-}" ]] || rm -rf -- "$work"' EXIT
  case "$image" in
    *.tar) uki_files "$image" "$work" ;;
    *) cp -- "$image" "$work/uki-image.efi" ;;
  esac
  for efi in "$work"/uki-*.efi; do
    verify_efi "$efi" "$cert" "$work" || die "verify: $(basename "$image") is not signed by the certificate $(fingerprint cert "$cert")"
    checked=$((checked + 1))
  done
  log "$(basename "$image"): $checked binary(ies) signed by the certificate $(fingerprint cert "$cert")"
}

usage() { die "usage: secureboot.sh sign <image> <key-dir> | verify <image> <cert> | fingerprint cert|pcr <file>"; }

[[ $# -ge 1 ]] || usage
cmd="$1"
shift
case "$cmd" in
  sign) [[ $# -eq 2 ]] || usage; sign "$@" ;;
  verify) [[ $# -eq 2 ]] || usage; verify "$@" ;;
  fingerprint) [[ $# -eq 2 ]] || usage; fingerprint "$@" ;;
  *) usage ;;
esac
