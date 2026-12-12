#!/usr/bin/env bash
# Run on a disposable Docker host with the installed CLI on PATH.
set -euo pipefail

work="$(mktemp -d)"
# A checkout may contain a legacy sandbox.db. Keep startup and data isolated.
cd "$work"
export OPENSBX_DATA_DIR="$work/data" LOG_FILE="$work/daemon.log"
export ADDR="${ADDR:-127.0.0.1:18089}"
started=false
sandbox_id=""
cleanup() {
  if [[ "$started" == true ]]; then
    if [[ -n "$sandbox_id" ]]; then
      opensbx rm "$sandbox_id" || echo "Sandbox cleanup failed: $sandbox_id" >&2
    fi
    opensbx stop || { echo "Could not stop daemon; preserved $work" >&2; return 1; }
  fi
  rm -rf "$work"
}
trap cleanup EXIT

# Check the command surface before starting anything (older releases are server-only).
help="$(opensbx --help 2>&1)"
if [[ "$help" != *"opensbx create"* ]]; then
  echo "Installed binary lacks the sandbox CLI required by the README." >&2
  exit 1
fi
opensbx start --runtime docker
started=true
opensbx image pull node:22-alpine
sandbox_id="$(opensbx create node:22-alpine --ttl 15m --quiet)"
[[ -n "$sandbox_id" ]]
opensbx --addr "$ADDR" ls --quiet | grep -Fx "$sandbox_id"
opensbx exec "$sandbox_id" -- node --version | grep -E '^v22\.'
opensbx rm "$sandbox_id"
sandbox_id=""
remaining="$(opensbx ls --quiet)"
[[ -z "$remaining" ]]
opensbx stop
started=false
