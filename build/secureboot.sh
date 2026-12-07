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

# asn1_span <der> <content|attrs|signature> prints "<offset> <header length> <length>" of one element of an Authenticode
# signature: the signed content (SpcIndirectDataContent), the signer's signed attributes, or the signature value.
asn1_span() {
  local der="$1" element="$2"
  openssl asn1parse -inform DER -in "$der" | awk -v what="$element" '
    function span(  f, h, n) {
      split($0, f, ":")
      match($0, /hl= *[0-9]+/); h = substr($0, RSTART + 3, RLENGTH - 3) + 0
      match($0, / l= *[0-9]+/); n = substr($0, RSTART + 3, RLENGTH - 3) + 0
      return (f[1] + 0) " " h " " n
    }
    what == "content" && !found && /:1\.3\.6\.1\.4\.1\.311\.2\.1\.4$/ { found = NR }
    what == "content" && found && NR == found + 2 { out = span() }
    what == "attrs" && /:d=5 .*cont \[ 0 \]/ { out = span() }
    what == "signature" && /:d=5 .*prim: OCTET STRING/ { out = span() }
    END { if (out != "") print out }'
}

# der_bytes <file> <offset> <count> writes count bytes of the file from the offset.
der_bytes() {
  local file="$1" offset="$2" count="$3"
  dd if="$file" bs=1 skip="$offset" count="$count" 2>/dev/null
}

# verify_efi <efi> <cert> <workdir> succeeds when <cert>'s key made the Authenticode signature of <efi> and the
# signature covers the digest of <efi>.
verify_efi() {
  local efi="$1" cert="$2" work="$3" calculated signed_digest off hl len
  osslsigncode extract-signature -in "$efi" -out "$work/signature.der" >/dev/null 2>&1 || return 1
  # The signature is checked here, not with openssl smime: the content of an Authenticode signature is not wrapped as
  # a PKCS#7 reader expects, and OpenSSL 3.0 rejects it. The signed attributes are signed with the signer's key
  # (SHA-256 here, as osslsigncode and the imager sign); the messageDigest attribute is the digest of the content,
  # and the content holds the digest of the image.
  read -r off hl len < <(asn1_span "$work/signature.der" attrs) || return 1
  [[ -n "${len:-}" ]] || return 1
  { printf '\061'; der_bytes "$work/signature.der" $((off + 1)) $((hl + len - 1)); } >"$work/attrs.der"
  read -r off hl len < <(asn1_span "$work/signature.der" signature) || return 1
  [[ -n "${len:-}" ]] || return 1
  der_bytes "$work/signature.der" $((off + hl)) "$len" >"$work/signature.bin"
  openssl x509 -in "$cert" -pubkey -noout >"$work/signer.pub" || return 1
  openssl dgst -sha256 -verify "$work/signer.pub" -signature "$work/signature.bin" "$work/attrs.der" >/dev/null 2>&1 || return 1
  read -r off hl len < <(asn1_span "$work/signature.der" content) || return 1
  [[ -n "${len:-}" ]] || return 1
  der_bytes "$work/signature.der" $((off + hl)) "$len" >"$work/content.bin"
  signed_digest="$(openssl asn1parse -inform DER -in "$work/signature.der" |
    awk '/:messageDigest$/ { f = 1; next } f && /HEX DUMP/ { sub(/.*HEX DUMP\]:/, ""); print tolower($0); exit }')"
  [[ -n "$signed_digest" && "$signed_digest" == "$(openssl dgst -sha256 -r "$work/content.bin" | cut -d' ' -f1)" ]] || return 1
  calculated="$(osslsigncode verify -in "$efi" 2>/dev/null | sed -n 's/^Calculated message digest *: *\([0-9A-Fa-f]*\).*/\1/p' | head -n1)"
  [[ -n "$calculated" ]] || return 1
  [[ "$(od -An -v -tx1 "$work/content.bin" | tr -d ' \n')" == *"$(tr 'A-F' 'a-f' <<<"$calculated")"* ]]
}

# uki_files <tar> <dir> extracts the signed UKIs of an installer image tar (docker save layout) into <dir> as the image
# holds them: the layers are applied in order, so a later layer replaces a UKI of an earlier one, and a whiteout
# (.wh.<name>, or the opaque marker .wh..wh..opq of a directory, which may be the root), anything at the UKI's own path,
# or a non-directory (by its type, not its name) in place of usr, usr/install or usr/install/<arch> removes it. In a
# layer, such a non-directory also hides the UKIs below it whatever the order of the archive. A UKI is stored as
# uki-<path with / as _>.efi. A layer that cannot be read, or a link in place of a UKI, fails the check.
uki_files() {
  local tar="$1" dir="$2" manifest layers layer member line path target mask hidden
  local masks=()
  need jq
  manifest="$(tar -xOf "$tar" manifest.json)" || die "verify: $tar has no readable manifest.json"
  layers="$(jq -r '.[].Layers[]' <<<"$manifest")" || die "verify: $tar has an unreadable manifest.json"
  while read -r layer; do
    tar -xOf "$tar" "$layer" >"$dir/layer.tar" || die "verify: cannot read the layer $layer of $tar"
    [[ -s "$dir/layer.tar" ]] || die "verify: the layer $layer of $tar is empty"
    tar -tf "$dir/layer.tar" >"$dir/names" || die "verify: the layer $layer of $tar is not a readable archive"
    tar -tvf "$dir/layer.tar" >"$dir/types" || die "verify: the layer $layer of $tar is not a readable archive"
    [[ "$(wc -l <"$dir/names")" == "$(wc -l <"$dir/types")" ]] || die "verify: cannot list the layer $layer of $tar"
    masks=()
    while IFS= read -r member <&3 && IFS= read -r line <&4; do
      path="${member#./}"
      path="${path%/}"
      target=""
      case "$path" in
        .wh..wh..opq) target="/" ;;
        */.wh..wh..opq) target="${path%/.wh..wh..opq}/" ;;
        .wh.*) target="${path#.wh.}" ;;
        */.wh.*) target="${path%/*}/${path##*/.wh.}" ;;
        usr/install/*/vmlinuz.efi) target="$path" ;;
        *)
          if [[ "$path" =~ ^usr(/install(/[^/]+)?)?$ && "${line:0:1}" != "d" ]]; then
            target="$path/"
            masks+=("$path/")
          fi
          ;;
      esac
      [[ -z "$target" ]] || rm -f -- "$dir"/uki-"${target//\//_}"*
      [[ "$target" != "/" ]] || rm -f -- "$dir"/uki-*
    done 3<"$dir/names" 4<"$dir/types"
    while IFS= read -r member <&3 && IFS= read -r line <&4; do
      path="${member#./}"
      path="${path%/}"
      [[ "$path" =~ ^usr/install/[^/]+/vmlinuz\.efi$ && "${line:0:1}" != "d" ]] || continue
      hidden=0
      for mask in ${masks[@]+"${masks[@]}"}; do
        [[ "$path" != "$mask"* ]] || hidden=1
      done
      [[ "$hidden" == 0 ]] || continue
      [[ "${line:0:1}" == "-" ]] || die "verify: $path in the layer $layer of $tar is not a regular file"
      tar -xOf "$dir/layer.tar" "$member" >"$dir/uki-${path//\//_}" || die "verify: cannot read $path in the layer $layer of $tar"
    done 3<"$dir/names" 4<"$dir/types"
  done <<<"$layers"
  rm -f -- "$dir/layer.tar" "$dir/names" "$dir/types"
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
