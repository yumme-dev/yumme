#!/bin/sh
set -eu

# Installs the prebuilt yumme CLI binary from GitHub Releases.
# Supports macOS (darwin) and Linux (linux) on amd64 and arm64.
#
# Optional environment variables:
#   YUMME_VERSION       Release tag to install (default: latest)
#   YUMME_INSTALL_DIR   Target directory (default: /usr/local/bin if writable, else ~/.local/bin)
#   YUMME_GITHUB_REPO   GitHub repo slug (default: yumme-dev/yumme)
#   YUMME_DOWNLOAD_BASE Override releases base URL
#   YUMME_PROXY         Optional URL prefix (e.g. https://gh-proxy.com/)

GITHUB_REPO="${YUMME_GITHUB_REPO:-yumme-dev/yumme}"
VERSION="${YUMME_VERSION:-latest}"
BASE_URL="${YUMME_DOWNLOAD_BASE:-https://github.com/${GITHUB_REPO}/releases}"
PROXY_PREFIX="${YUMME_PROXY:-}"

err() {
  printf '[yumme-cli] error: %s\n' "$*" >&2
  exit 1
}

info() {
  printf '[yumme-cli] %s\n' "$*" >&2
}

require_cmd() {
  command -v "$1" >/dev/null 2>&1 || err "required command not found: $1"
}

detect_os() {
  case "$(uname -s)" in
    Linux) echo "linux" ;;
    Darwin) echo "darwin" ;;
    *) err "unsupported OS: $(uname -s) (supported: linux, darwin)" ;;
  esac
}

detect_arch() {
  case "$(uname -m)" in
    x86_64 | amd64) echo "amd64" ;;
    arm64 | aarch64) echo "arm64" ;;
    *) err "unsupported architecture: $(uname -m) (supported: amd64, arm64)" ;;
  esac
}

choose_install_dir() {
  if [ -n "${YUMME_INSTALL_DIR:-}" ]; then
    echo "${YUMME_INSTALL_DIR}"
    return
  fi
  if [ -d "/usr/local/bin" ] && [ -w "/usr/local/bin" ]; then
    echo "/usr/local/bin"
    return
  fi
  echo "${HOME}/.local/bin"
}

verify_checksum() {
  file_path="$1"
  checksums_path="$2"
  asset_name="$3"

  expected="$(awk -v name="$asset_name" '$2 == name || $2 == "*"name { print $1; exit }' "$checksums_path")"
  if [ -z "$expected" ]; then
    err "checksum entry not found for ${asset_name}"
  fi

  if command -v sha256sum >/dev/null 2>&1; then
    actual="$(sha256sum "$file_path" | awk '{ print $1 }')"
  elif command -v shasum >/dev/null 2>&1; then
    actual="$(shasum -a 256 "$file_path" | awk '{ print $1 }')"
  else
    err "neither sha256sum nor shasum is available for checksum verification"
  fi

  if [ "$actual" != "$expected" ]; then
    err "checksum mismatch for ${asset_name}: expected ${expected}, got ${actual}"
  fi
}

main() {
  require_cmd curl
  require_cmd awk
  require_cmd mktemp

  os="$(detect_os)"
  arch="$(detect_arch)"
  asset="yumme-${os}-${arch}"

  if [ "$VERSION" = "latest" ]; then
    prefix="${BASE_URL%/}/latest/download"
  else
    prefix="${BASE_URL%/}/download/${VERSION}"
  fi

  if [ -n "$PROXY_PREFIX" ]; then
    prefix="${PROXY_PREFIX%/}/${prefix}"
  fi

  tmpdir="$(mktemp -d)"
  trap 'rm -rf "$tmpdir"' EXIT INT TERM

  info "downloading ${asset} (${VERSION})..."
  if ! curl -fsSL "${prefix}/${asset}" -o "${tmpdir}/${asset}"; then
    err "failed to download ${prefix}/${asset} (set YUMME_PROXY=https://gh-proxy.com/ if GitHub is unreachable)"
  fi
  if ! curl -fsSL "${prefix}/SHA256SUMS.txt" -o "${tmpdir}/SHA256SUMS.txt"; then
    err "failed to download ${prefix}/SHA256SUMS.txt"
  fi

  verify_checksum "${tmpdir}/${asset}" "${tmpdir}/SHA256SUMS.txt" "${asset}"

  install_dir="$(choose_install_dir)"
  mkdir -p "$install_dir"
  chmod 0755 "${tmpdir}/${asset}"
  mv "${tmpdir}/${asset}" "${install_dir}/yumme"

  info "installed to ${install_dir}/yumme"
  case ":${PATH}:" in
    *":${install_dir}:"*) ;;
    *)
      info "add ${install_dir} to your PATH:"
      info "  export PATH=\"${install_dir}:\$PATH\""
      ;;
  esac

  "${install_dir}/yumme" version >&2 || true
}

main "$@"
