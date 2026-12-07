# Shared settings for the image build scripts; sourced, not run.
#
# Environment: ARCH (amd64 or arm64, default arm64) and REGISTRY (default localhost:5005,
# a local registry:2 container). Images are named $REGISTRY/<name>:<version>-<arch>.
# SECUREBOOT_KEY_DIR, an absolute path, makes the installer, the ISO and the disk image Secure Boot media signed with
# the keys in that directory: uki-signing-key.pem, uki-signing-cert.pem and pcr-signing-key.pem. Their file names get
# the suffix -secureboot. Left unset, the media are unsigned.
# shellcheck shell=bash
set -euo pipefail
export LC_ALL=C

cd "$(dirname "${BASH_SOURCE[0]}")/.."

log() { echo "[$(basename "$0" .sh)] $*" >&2; }
die() { log "error: $*"; exit 1; }
# sha256 <file> prints the file's SHA-256 (sha256sum on Linux, shasum on macOS).
sha256() {
  local file="$1"
  if command -v sha256sum >/dev/null; then sha256sum "$file"; else shasum -a 256 "$file"; fi | cut -d' ' -f1
}

yq() {
  if type -P yq >/dev/null; then
    command yq "$@"
  else
    go run github.com/mikefarah/yq/v4@v4.54.1 "$@"
  fi
}

ARCH="${ARCH:-arm64}"
REGISTRY="${REGISTRY:-localhost:5005}"
case "$ARCH" in amd64 | arm64) ;; *) die "ARCH must be amd64 or arm64, not $ARCH" ;; esac

{ read -r VERSION; read -r TALOS_VERSION; read -r IMAGER; } < <(yq '.version, .talos.version, .talos.imager' release.yaml)
[[ "$IMAGER" == *":$TALOS_VERSION@sha256:"* ]] || die "release.yaml: talos.imager $IMAGER is not $TALOS_VERSION by digest"

OUT="out/$ARCH"
EXTENSION_REF="$REGISTRY/firstboot-extension:$VERSION-$ARCH"
INSTALLER_REF="$REGISTRY/installer:$VERSION-$ARCH"
MANAGER_REF="$REGISTRY/manager:$VERSION-$ARCH"
# shellcheck disable=SC2034 # used by the scripts that source this file
readonly ARCH REGISTRY VERSION TALOS_VERSION IMAGER OUT EXTENSION_REF INSTALLER_REF MANAGER_REF
mkdir -p "$OUT"

SECUREBOOT_KEY_DIR="${SECUREBOOT_KEY_DIR:-}"
MEDIA_SUFFIX=""
if [[ -n "$SECUREBOOT_KEY_DIR" ]]; then
  [[ "$SECUREBOOT_KEY_DIR" == /* ]] || die "SECUREBOOT_KEY_DIR must be an absolute path"
  for key_file in uki-signing-key.pem uki-signing-cert.pem pcr-signing-key.pem; do
    [[ -f "$SECUREBOOT_KEY_DIR/$key_file" ]] || die "SECUREBOOT_KEY_DIR has no $key_file"
  done
  MEDIA_SUFFIX="-secureboot"
fi
# shellcheck disable=SC2034 # used by the scripts that source this file
readonly SECUREBOOT_KEY_DIR MEDIA_SUFFIX

# A registry on localhost is plain HTTP; the imager container reaches it through the Docker host
# (the --add-host mapping makes the name resolve on Linux as well as Docker Desktop).
local_registry() { [[ "$REGISTRY" == localhost:* ]]; }
insecure_flag() { if local_registry; then echo --insecure; fi; }
imager_ref() { echo "${1/#localhost:/host.docker.internal:}"; }

# imager <command> [args...] runs the Talos imager with $OUT mounted at /out, adding the
# first-boot extension, and keeps its log in $OUT/imager-<command>.log. With SECUREBOOT_KEY_DIR the command is the
# secureboot-<command> preset, which reads the keys from /secureboot, mounted read-only so that no key reaches the log.
imager_config=""
imager() {
  local cmd="$1" logfile keys=()
  shift
  if [[ -n "$SECUREBOOT_KEY_DIR" ]]; then
    cmd="secureboot-$cmd"
    keys=(-v "$SECUREBOOT_KEY_DIR:/secureboot:ro")
    log "Secure Boot certificate $(build/secureboot.sh fingerprint cert "$SECUREBOOT_KEY_DIR/uki-signing-cert.pem")," \
      "PCR key $(build/secureboot.sh fingerprint pcr "$SECUREBOOT_KEY_DIR/pcr-signing-key.pem")"
  fi
  logfile="$OUT/imager-$cmd.log"
  # A registry that is not local may be private: give the imager (root in its container) the host's credentials.
  local docker_config="${DOCKER_CONFIG:-$HOME/.docker}/config.json" auth=()
  if ! local_registry && [[ -f "$docker_config" ]]; then
    command -v jq >/dev/null || die "jq is required to pass the registry credentials in $docker_config to the imager"
    # Credential helpers (credsStore, credHelpers) are host programs the imager does not have, and its registry
    # client gives up on the first one that fails: pass only the credentials stored in the file itself.
    # Entries kept by a helper (such as the Docker Desktop keychain) are not passed: a private registry needs plain auths.
    imager_config="$(mktemp -d)"
    trap '[[ -z "$imager_config" ]] || rm -rf -- "$imager_config"' EXIT
    jq 'del(.credsStore, .credHelpers)' "$docker_config" >"$imager_config/config.json" || die "cannot read $docker_config"
    # The imager image sets no HOME, so its registry client finds the credentials only through DOCKER_CONFIG.
    auth=(-v "$imager_config:/docker-config:ro" -e DOCKER_CONFIG=/docker-config)
  fi
  log "imager $cmd (log: $logfile)"
  # shellcheck disable=SC2046 # insecure_flag prints zero or one word
  docker run --rm --add-host=host.docker.internal:host-gateway -v "$PWD/$OUT:/out" ${keys[@]+"${keys[@]}"} ${auth[@]+"${auth[@]}"} "$IMAGER" "$cmd" --arch "$ARCH" $(insecure_flag) \
    --system-extension-image "$(imager_ref "$EXTENSION_REF")" "$@" >"$logfile" 2>&1 ||
    { tail -20 "$logfile" >&2; die "imager $cmd failed"; }
  if [[ -n "$imager_config" ]]; then
    rm -rf -- "$imager_config"
    imager_config=""
  fi
}
