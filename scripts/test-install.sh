#!/usr/bin/env bash
# Exercise the real installer against the native GoReleaser archive, offline.
set -euo pipefail

archive="${1:?expected a native release archive}"
export OPENSBX_INSTALL_DIR="${2:?expected an empty installation directory}"
[[ ! -e "$OPENSBX_INSTALL_DIR/opensbx" ]]
export fixture
fixture="$(mktemp -d)"
trap 'rm -rf "$fixture"' EXIT
export asset="${archive##*/}"
version="${asset#opensbx_}"
export fixture_version="${version%%_*}"
cp "$archive" "$fixture/$asset"
cp "$(dirname "$archive")/checksums.txt" "$fixture/checksums.txt"
unset OPENSBX_VERSION OPENSBX_REPO

# Stub only the network boundary; reject requests for a different platform/tag.
curl() {
  local url output
  while [[ $# -gt 0 ]]; do
    case "$1" in
      https://*) url="$1" ;;
      -o) shift; output="$1" ;;
    esac
    shift
  done
  case "$url" in
    "https://api.github.com/repos/MrUprizing/opensbx/releases/latest")
      printf '{"tag_name":"v%s"}\n' "$fixture_version" > "$output" ;;
    "https://github.com/MrUprizing/opensbx/releases/download/v$fixture_version/checksums.txt"|"https://github.com/MrUprizing/opensbx/releases/download/v$fixture_version/$asset")
      cp "$fixture/${url##*/}" "$output" ;;
    *) return 1 ;;
  esac
}
docker() { touch "$fixture/docker-called"; return 1; }
export -f curl docker

bash scripts/install.sh
[[ ! -e "$fixture/docker-called" ]]
tar -xzf "$archive" -C "$fixture" opensbx
cmp "$fixture/opensbx" "$OPENSBX_INSTALL_DIR/opensbx"
help="$("$OPENSBX_INSTALL_DIR/opensbx" --addr 127.0.0.1:18089 ls --help)"
[[ "$help" == *"opensbx ls"* ]]

export OPENSBX_VERSION="$fixture_version"
for bad in corrupt missing duplicate; do
  case "$bad" in
    corrupt) printf 'tampered' >> "$fixture/$asset" ;;
    missing) cp "$archive" "$fixture/$asset"; : > "$fixture/checksums.txt" ;;
    duplicate) cat "$(dirname "$archive")/checksums.txt" "$(dirname "$archive")/checksums.txt" > "$fixture/checksums.txt" ;;
  esac
  if bash scripts/install.sh > "$fixture/output" 2>&1; then
    echo "Installer accepted $bad release data" >&2
    exit 1
  fi
  grep -Eq 'SHA-256 mismatch|Missing or ambiguous checksum' "$fixture/output"
  cmp "$fixture/opensbx" "$OPENSBX_INSTALL_DIR/opensbx"
done
