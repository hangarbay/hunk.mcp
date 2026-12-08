#!/bin/sh
set -eu
OWNER="hangarbay"
REPO="hunk.mcp"
BINARY="${BINARY:-hunk-mcp}"
VERSION="${VERSION:-}"
BINDIR="${BINDIR:-/usr/local/bin}"
CHECKSUMS_FILE="${CHECKSUMS_FILE:-checksums.txt}"
GITHUB_API="https://api.github.com/repos/${OWNER}/${REPO}/releases"
GITHUB_DOWNLOAD="https://github.com/${OWNER}/${REPO}/releases/download"

log() { printf 'install.sh: %s\n' "${1}" >&2; }
die() { log "error: ${1}"; exit 1; }
is_command() { command -v "${1}" >/dev/null 2>&1; }

http_download() {
  if is_command curl; then
    curl -fsSL -o "${2}" "${1}"
  elif is_command wget; then
    wget -q -O "${2}" "${1}"
  else
    die "curl or wget is required"
  fi
}

http_body() {
  if is_command curl; then
    curl -fsSL "${1}"
  elif is_command wget; then
    wget -qO- "${1}"
  else
    die "curl or wget is required"
  fi
}

sha256() {
  sum=$(sha256sum "${1}" 2>/dev/null | cut -d ' ' -f 1)
  if [ -n "${sum}" ]; then printf '%s\n' "${sum}"; return 0; fi
  sum=$(shasum -a 256 "${1}" 2>/dev/null | cut -d ' ' -f 1)
  if [ -n "${sum}" ]; then printf '%s\n' "${sum}"; return 0; fi
  die "need sha256sum or shasum to verify checksums"
}

usage() {
  printf '%s\n' "Usage: install.sh [-b bindir] [-v tag] [-d]"
  printf '%s\n' "  -b  installation directory (default /usr/local/bin)"
  printf '%s\n' "  -v  release tag (default latest release)"
  printf '%s\n' "  -d  trace shell commands"
  printf '%s\n' "  Set BINARY=hunk-mcp to select the binary from the release."
  exit 2
}

parse_args() {
  while getopts "b:dv:h" arg; do
    case "${arg}" in
      b) BINDIR="${OPTARG}" ;;
      d) set -x ;;
      v) VERSION="${OPTARG}" ;;
      h) usage ;;
      *) usage ;;
    esac
  done
  shift $((OPTIND - 1))
  if [ "$#" -gt 0 ]; then VERSION="$1"; fi
}

detect_platform() {
  os=$(uname -s | tr '[:upper:]' '[:lower:]')
  case "${os}" in
    darwin*) os=darwin ;;
    linux) ;;
    *) die "unsupported operating system: $(uname -s)" ;;
  esac
  arch=$(uname -m)
  case "${arch}" in
    x86_64 | amd64) arch=amd64 ;;
    aarch64 | arm64) arch=arm64 ;;
    *) die "unsupported architecture: $(uname -m)" ;;
  esac
  OS="${OS:-${os}}"
  ARCH="${ARCH:-${arch}}"
}

resolve_version() {
  if [ -n "${VERSION}" ]; then
    case "${VERSION}" in v*) VERSION="${VERSION#v}" ;; esac
    return 0
  fi
  VERSION=$(http_body "${GITHUB_API}/latest" | sed -n 's/.*"tag_name":[ ]*"v\{0,1\}\([^"]*\)".*/\1/p' | head -n 1)
  [ -n "${VERSION}" ] || die "could not resolve latest release"
}

parse_args "$@"
WORK_DIR=$(mktemp -d "${TMPDIR:-/tmp}/${BINARY}-inst.XXXXXX")
trap 'rm -rf "${WORK_DIR}"' EXIT
detect_platform
resolve_version
TAG="v${VERSION}"
TARBALL="${BINARY}-${TAG}-${OS}-${ARCH}.tar.gz"
URL="${GITHUB_DOWNLOAD}/${TAG}"
http_download "${URL}/${TARBALL}" "${WORK_DIR}/${TARBALL}"
http_download "${URL}/${CHECKSUMS_FILE}" "${WORK_DIR}/${CHECKSUMS_FILE}"
want=$(awk -v tarball="${TARBALL}" '$2 == tarball { print $1 }' "${WORK_DIR}/${CHECKSUMS_FILE}")
[ -n "${want}" ] || die "${CHECKSUMS_FILE} has no checksum for ${TARBALL}"
got=$(sha256 "${WORK_DIR}/${TARBALL}")
[ "${want}" = "${got}" ] || die "checksum mismatch for ${TARBALL}"
(cd "${WORK_DIR}" && tar -xzf "${TARBALL}") || die "could not extract ${TARBALL}"
[ -x "${WORK_DIR}/${BINARY}" ] || die "archive does not contain ${BINARY}"
mkdir -p "${BINDIR}"
if [ -w "${BINDIR}" ]; then
  install -m 0755 "${WORK_DIR}/${BINARY}" "${BINDIR}/${BINARY}"
else
  is_command sudo || die "${BINDIR} is not writable; pass -b <writable directory>"
  sudo install -m 0755 "${WORK_DIR}/${BINARY}" "${BINDIR}/${BINARY}"
fi
log "installed ${BINDIR}/${BINARY} (${VERSION})"
"${BINDIR}/${BINARY}" --version
