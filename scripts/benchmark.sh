#!/usr/bin/env bash
# Compile once, run each backend in isolation, then pool the observations.
set -euo pipefail
umask 077
cd "$(dirname "$0")/.."

usage() {
  cat <<'EOF'
Usage: scripts/benchmark.sh [--runtime docker|container|firecracker|all]
       [--profile quick|standard|full|stress] [--output NEW_DIRECTORY]
       [--max-sandboxes 2..100]
       scripts/benchmark.sh --profile compare --baseline DIRECTORY --current DIRECTORY
       scripts/benchmark.sh --profile report --current DIRECTORY
EOF
}

backend=docker
profile=quick
output=
baseline=
current=
limit=4
while (($#)); do
  case "$1" in
    -h|--help) usage; exit 0 ;;
    --runtime) backend=${2:?missing runtime} ;;
    --profile) profile=${2:?missing profile} ;;
    --output) output=${2:?missing output directory} ;;
    --baseline) baseline=${2:?missing baseline} ;;
    --current) current=${2:?missing current directory} ;;
    --max-sandboxes) limit=${2:?missing maximum} ;;
    *) usage >&2; exit 2 ;;
  esac
  shift 2
done

case "$backend" in
  docker|container|firecracker) backends=("$backend") ;;
  all)
    if [[ $(uname -s) == Linux ]]; then
      backends=(docker firecracker)
    else
      backends=(docker container)
    fi ;;
  *) usage >&2; exit 2 ;;
esac
case "$profile" in
  quick) repeats=1 ;;
  standard|full|stress) repeats=5 ;;
  compare|report)
    [[ -d "$current" && ( "$profile" == report || -d "$baseline" ) ]] || { usage >&2; exit 2; }
    export OPENSBX_REPORT_DIR="$(cd "$current" && pwd -P)"
    if [[ "$profile" == compare ]]; then
      export OPENSBX_BASELINE_DIR="$(cd "$baseline" && pwd -P)"
    else
      unset OPENSBX_BASELINE_DIR
    fi
    exec go test -tags='e2e performance' ./e2e -run '^TestBenchmarkReport$' -count=1 -v
    ;;
  *) usage >&2; exit 2 ;;
esac
[[ "$limit" =~ ^([2-9]|[1-9][0-9]|100)$ ]] || { usage >&2; exit 2; }
if [[ -z "$output" ]]; then
  output=$(mktemp -d "${TMPDIR:-/tmp}/opensbx-$profile.XXXXXX")
else
  mkdir -p "$(dirname "$output")"
  mkdir "$output"
fi
output=$(cd "$output" && pwd -P)
echo "Benchmark artifacts: $output"
build=$(mktemp -d "${TMPDIR:-/tmp}/opensbx-build.XXXXXX")
trap 'rm -rf "$build"' EXIT
export OPENSBX_E2E_BINARY="$build/opensbx" OPENSBX_E2E_LOCAL_REGISTRY=1
export OPENSBX_PERF_PROFILE="$profile" OPENSBX_PERF_ARTIFACTS="$output"
export OPENSBX_PERF_MAX_SANDBOXES="$limit"
unset OPENSBX_PERF_ITERATIONS OPENSBX_PERF_RATE OPENSBX_PERF_DURATION OPENSBX_PERF_MAX_VUS
unset OPENSBX_PERF_COMMAND_HISTORY OPENSBX_PERF_REQUEST_TIMEOUT OPENSBX_BASELINE_DIR
export GOFLAGS=
CGO_ENABLED=0 go build -trimpath -o "$OPENSBX_E2E_BINARY" ./cmd/api
go test -c -tags='e2e performance' -o "$build/perf.test" ./e2e
cd e2e
for ((i=1; i<=repeats; i++)); do
  for runtime in "${backends[@]}"; do
    echo "Running $profile: $runtime ($i/$repeats)"
    OPENSBX_E2E_RUNTIME="$runtime" "$build/perf.test" -test.run '^TestPerformance$' -test.v -test.timeout=45m
  done
done
OPENSBX_REPORT_DIR="$output" "$build/perf.test" -test.run '^TestBenchmarkReport$' -test.v
