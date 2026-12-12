#!/usr/bin/env bash
set -euo pipefail

BINARY_NAME="opensbx"
REPO="${OPENSBX_REPO:-MrUprizing/opensbx}"
INSTALL_DIR="${OPENSBX_INSTALL_DIR:-/usr/local/bin}"

die() {
  echo "opensbx: $*" >&2
  exit 1
}

detect_os() {
  case "$(uname -s)" in
    Linux)
      echo "linux"
      ;;
    Darwin)
      echo "macos"
      ;;
    *)
      echo "Unsupported OS: $(uname -s). Download the release manually from https://github.com/${REPO}/releases" >&2
      exit 1
      ;;
  esac
}

detect_arch() {
  case "$(uname -m)" in
    x86_64|amd64)
      echo "amd64"
      ;;
    arm64|aarch64)
      echo "arm64"
      ;;
    *)
      echo "Unsupported architecture: $(uname -m). Download the release manually from https://github.com/${REPO}/releases" >&2
      exit 1
      ;;
  esac
}

download() {
  local url="$1"
  local output="$2"
  if command -v curl >/dev/null 2>&1; then
    curl -fsSL --proto '=https' --proto-redir '=https' --connect-timeout 15 --max-time 300 "$url" -o "$output"
    return
  fi
  if command -v wget >/dev/null 2>&1; then
    wget --https-only --timeout=30 --tries=2 -O "$output" "$url"
    return
  fi
  echo "Neither curl nor wget is available" >&2
  exit 1
}

verify_archive() {
  local archive="$1" expected actual
  # Match a single literal filename. Never let the manifest select files to read.
  expected="$(awk -v name="$archive" '$2 == name { count++; hash=$1; if (NF != 2) exit 1 }
    END { if (count != 1) exit 1; print hash }' "$tmpdir/checksums.txt")" ||
    die "Missing or ambiguous checksum for $archive"
  [[ "$expected" =~ ^[0-9a-f]{64}$ ]] || die "Invalid SHA-256 for $archive"
  if command -v sha256sum >/dev/null 2>&1; then
    actual="$(sha256sum < "$tmpdir/$archive")"
  elif command -v shasum >/dev/null 2>&1; then
    actual="$(shasum -a 256 < "$tmpdir/$archive")"
  else
    die "Install sha256sum or shasum to verify the release"
  fi
  [[ "${actual%% *}" == "$expected" ]] || die "SHA-256 mismatch for $archive"
}

main() {
  local os arch release_tag version archive url extracted target

  os="$(detect_os)"
  arch="$(detect_arch)"
  tmpdir="$(mktemp -d)"
  trap 'rm -rf "$tmpdir"' EXIT

  release_tag="${OPENSBX_VERSION:-}"
  if [[ -z "$release_tag" ]]; then
    download "https://api.github.com/repos/${REPO}/releases/latest" "$tmpdir/release.json"
    release_tag="$(sed -nE 's/.*"tag_name"[[:space:]]*:[[:space:]]*"([^"]+)".*/\1/p' "$tmpdir/release.json")"
    [[ -n "$release_tag" ]] || die "Could not resolve the latest release"
    if [[ "$release_tag" == v0.9.2 ]]; then
      die "The latest release (v0.9.2) predates the CLI. Build from source as described in the README or set OPENSBX_VERSION=v0.9.2 for the legacy server."
    fi
  fi
  version="${release_tag#v}"
  [[ "$version" =~ ^[0-9]+\.[0-9]+\.[0-9]+([-+][A-Za-z0-9.+-]+)?$ ]] || die "Invalid release version"

  archive="${BINARY_NAME}_${version}_${os}_${arch}.tar.gz"
  url="https://github.com/${REPO}/releases/download/v${version}"
  echo "Downloading $archive"
  download "$url/checksums.txt" "$tmpdir/checksums.txt"
  download "$url/$archive" "$tmpdir/$archive"
  verify_archive "$archive"

  tar -xzf "$tmpdir/$archive" -C "$tmpdir" "$BINARY_NAME"
  extracted="$tmpdir/$BINARY_NAME"
  [[ -f "$extracted" && ! -L "$extracted" && -x "$extracted" ]] || die "Invalid binary in $archive"
  target="$INSTALL_DIR/$BINARY_NAME"
  [[ ! -d "$target" ]] || die "$target is a directory"
  if ! mkdir -p "$INSTALL_DIR" 2>/dev/null || [[ ! -w "$INSTALL_DIR" ]]; then
    command -v sudo >/dev/null 2>&1 || die "Choose a writable OPENSBX_INSTALL_DIR or install sudo"
    sudo mkdir -p "$INSTALL_DIR"
    sudo install -m 0755 "$extracted" "$target"
  else
    install -m 0755 "$extracted" "$target"
  fi

  echo "Installed OpenSBX v$version at $target"
}

main "$@"
