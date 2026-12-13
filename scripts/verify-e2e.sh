#!/usr/bin/env bash
set -euo pipefail

# GitHub Actions starts each step with the runner's original groups.
cmd=(go test -race -json -tags=e2e ./e2e -run '^TestEndToEnd$' -count=1 -timeout="${1:?missing test timeout}")
if [[ "$OPENSBX_E2E_RUNTIME" == firecracker ]]; then
  exec sg kvm -c "$(printf '%q ' "${cmd[@]}")"
fi
exec "${cmd[@]}"
