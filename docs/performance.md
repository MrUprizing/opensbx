# Performance and benchmarks

See [benchmark results and setup](benchmarks.md). Run a short check from the
repository root with `scripts/benchmark.sh --runtime docker --profile quick`.
The [live prerequisites](#live-prerequisites) apply. The runner builds one daemon
and one test binary, collects private JSON files, then generates Markdown,
summary JSON and SVGs. All measurement and reporting code is Go in `e2e/`.

Normal `go test ./...` does not run live benchmarks. CI records runtime-free
microbenchmarks; live runs are manual unless a dedicated scheduled runner is
configured. Regression signals are informational, not release gates.

## Single-use reserve comparison

Use this focused test to compare `create` and `run` without running the
standard HTTP load and lifecycle suite. The [published short comparison](benchmarks.md#single-use-prewarming)
used five samples per operation and mode, omitted idle stats and bursts, and
checked that each ready sandbox was consumed. The command below runs the
full reserve test.

With the [live prerequisites](#live-prerequisites), run separately for each
runtime (`docker`, `container` or `firecracker`):

```sh
OPENSBX_E2E_RUNTIME=docker go test -tags='e2e performance' ./e2e \
  -run '^TestPrewarmPerformance$' -count=1 -v -timeout=5m
```

Use `-run '^TestOfflinePrewarmPerformance$'` to repeat the comparison with
`network: none` for both the reserves and the requests.

Use `-run '^TestWarmLifecyclePerformance$'` to isolate persistent handoff,
refill, restart and stop. It reports p50 and maximum for nine verified hits
and checks that both closed sessions received a final observation. For the
SQLite transaction alone, run `go test ./internal/database -run '^$' -bench
'^BenchmarkSQLiteRepositoryClaimWarm$' -benchmem -benchtime=500x -count=6`.

For stage timings, build the daemon with `go build -tags=warmtrace -o ./bin/opensbx-trace ./cmd/api`
and set `OPENSBX_E2E_BINARY="$PWD/bin/opensbx-trace"` or run it with `--log-file`.
Diagnostic builds emit `warmtrace stage=... ns=...` in the daemon log. Compare
medians per stage; `claim` includes `baseline` and `publish`, and Docker can
overlap sampling with verification. Use an uninstrumented binary for latency
comparisons because synchronous logging adds overhead.

`TestPrewarmPerformance` primes the native image cache, then measures nine creations and nine
sequential `echo` runs per mode, first without reserves and then with one
ready guest. On supported Docker hosts the hit includes raising the idle
limits to the requested defaults and checking the updated container.
It reports creation, first stdout and total run time (including
deletion) separately. Initial preparation and the
remaining wait for replenishment after each run are outside those timings.
It also compares four simultaneous requests with zero and two ready guests.
The idle memory sample comes from native guest stats and excludes host VM
overhead. This diagnostic prints local observations, not a release threshold.

## Runtime-free regression checks

CI runs the existing synthetic collector, lifecycle, stream and report tests
both normally and with the race detector. These use fixtures/local HTTP servers,
not a sandbox runtime, live load collection or latency thresholds:

```sh
synthetic_tests='^Test(Performance.+|HTTPPerformance.+|Lifecycle(Measurements|Verification).+|ReadFirstLogContent.+|FirstLogReadCancellation.+|WritePerformanceReport.+)$'
go test -tags='e2e performance' ./e2e -run "$synthetic_tests" -count=1
go test -race -tags='e2e performance' ./e2e -run "$synthetic_tests" -count=1
```

The selector includes lifecycle verification-error accounting and excludes the
live `TestPerformance` and `TestEndToEnd` entry points. Keep the families in sync
when adding synthetic tests. Tagged vet also includes `performance` code.

## Runtime-free benchmarks

From the repository root:

```sh
go test ./internal/api -run '^$' -bench '^BenchmarkAuthenticatedAPI' -benchmem -count=1
go test ./internal/database -run '^$' -bench '^BenchmarkSQLiteRepository' -benchmem -count=1
go test ./internal/database -run '^$' -bench '^BenchmarkSQLiteInspection$' -benchmem -count=1
```

Go prints `ns/op`, `B/op` and `allocs/op`. These benchmarks do not generate the
live JSON report; avoid race instrumentation when collecting timing data.

- [API benchmarks](../internal/api/performance_bench_test.go): authenticated
  list, inspect and command history, with 1/100/1000 list/history entries. A
  fixture returns prebuilt domain values. Timed work includes routing, auth,
  DTO/JSON handling and a new `httptest.ResponseRecorder`; requests are prepared
  before timing. No network, database, real runtime or CLI execution is measured.
- [SQLite benchmarks](../internal/database/performance_bench_test.go): list,
  lookup and command history with public/native views and 1/100/1000 sandbox
  rows and commands. All commands belong to one sandbox. Memory/file modes use
  one connection. Setup, schema creation, seeding, validation and cleanup are outside
  timing. Native views use native IDs. These are repeated reads, not writes,
  durability, contention or cold-disk measurements. File mode benefits from
  SQLite/OS caches; memory mode excludes persistent-storage costs.
  `BenchmarkSQLiteInspection` times the metadata and activity query for one
  sandbox with 1,000 commands, including 100 failures, in file mode.

### Workspace preparation

```sh
go test ./internal/workspace -run '^$' -bench '^Benchmark(IgnoreRules|ImportArchive)$' -benchmem -count=3
```

`BenchmarkIgnoreRules` matches 9,000 basenames against 0, 100 or 1,000
nonmatching single-extension rules. Parsing, directory traversal and file
reads are outside the timer. Compound globs still use the ordered matcher.
`BenchmarkImportArchive` uses an in-memory HTTP response containing a gzip
archive of one highly compressible 32 MiB file. It measures decompression,
verification, filtering, temporary storage and cleanup. The reported
throughput uses expanded bytes. Network and guest upload times are excluded.

### SQLite at larger sizes

`BenchmarkSQLiteScale` uses temporary files with 1,000 or 100,000 sandbox
rows and the same number of commands belonging to the first sandbox. The
short CI lookup benchmark always hits the first key. The scale benchmark
also measures the last key, a miss, a name lookup and the first and late
pages of native command history. The `resolve-` cases measure public
identity lookup by name, ambiguous ID prefix and missing target, without
loading tags or calling the runtime:

```sh
go test ./internal/database -run '^$' -bench '^BenchmarkSQLiteScale$/./^(native-|name-|resolve-)' -benchmem -benchtime=100x -count=3
go test ./internal/database -run '^$' -bench '^BenchmarkSQLiteScale$/./^history$' -benchmem -benchtime=500x -count=3
go test ./internal/database -run '^$' -bench '^BenchmarkSQLiteScale$/./^history-page$' -benchmem -benchtime=500x -count=3
go test ./internal/database -run '^$' -bench '^BenchmarkSQLiteScale$/./^mixed-' -benchmem -benchtime=4096x -count=3
```

The mixed workload uses the last 16 native IDs, one per worker, with 75%
lookups and 25% deadline updates. `p95-us` and `p99-us` include connection
waits. `mixed-delete` and `mixed-wal` explicitly select the journal on the
benchmark file. Both use one connection and `synchronous=FULL`. The daemon
uses WAL on disk. To measure the durable handoff with and without automatic
history, run:

```sh
go test ./internal/database -run '^$' -bench '^BenchmarkSQLite(RepositoryClaimWarm|AutomaticClaim)$' -benchmem -benchtime=500x -count=3
```

On Apple M5, darwin/arm64, Go 1.26.12 (2026-12-22), medians of three local
runs without race instrumentation:

| Mixed workload, 4,096 operations | µs/op | p95 ms | p99 ms | Errors |
| --- | ---: | ---: | ---: | ---: |
| 1,000 rows, default | 85.2 | 3.85 | 5.80 | 0 |
| 100,000 rows, default | 82.8 | 3.72 | 5.77 | 0 |
| 100,000 rows, WAL | 38.9 | 1.74 | 2.70 | 0 |

On 2026-12-30, the same M5 ran three 500-claim batches per configuration
with schema 5 and Go 1.26.12. Each claim publishes a new owner, metadata,
session, event and image metrics. The automatic case also saves recent
images. Median time per claim, excluding provisioning and native sampling:

| SQLite engine and journal | Manual (µs) | Automatic (µs) |
| --- | ---: | ---: |
| 3.41.2, DELETE | 619.7 | 642.1 |
| 3.54.1, DELETE | 512.5 | 575.5 |
| 3.54.1, WAL, FULL | 218.1 | 251.6 |

With 3.54.1 and 100,000 rows, the 16-worker mixed workload took 138.5 µs/op
with DELETE and 54.6 µs/op with WAL (three runs of 4,096 operations; zero
errors). These local filesystem measurements depend on storage latency.

With the same fixture on `16f01f1` and the indexed schema, the first native
key lost its early-exit advantage. The last key and misses improved most:

| 100,000 sandboxes, 100 lookups per run | Before | After |
| --- | ---: | ---: |
| First native ID | 20.1 µs | 25.0 µs |
| Last native ID | 11.60 ms | 24.4 µs |
| Missing native ID | 11.30 ms | 21.2 µs |
| Last name | 7.71 ms | 18.1 µs |

The native view resolves the owner once and reads a bounded page of commands
through `(sandbox_id, started_at, id)`. The `history-page` benchmark seeks directly
to the last 100 records and returns 50. Over 500 iterations per run it took
119 µs at 1,000 rows and 115 µs at 100,000 rows, allocating about 48 kB
per page at both sizes.
These measurements cover the repository only; they exclude runtime calls,
transport, JSON response encoding and initial index creation.

## Lifecycle contention

```sh
go test ./internal/database -run '^$' -bench SQLiteMixed -benchmem -benchtime=1024x -count=3
profiles=$(mktemp -d)
for backend in docker applecontainer; do
  go test "./internal/$backend" -run '^$' -bench LifecycleRenew -benchtime=128x -count=3 \
    -o "$profiles/$backend.test" -outputdir="$profiles" \
    -mutexprofile="$backend.mutex" -blockprofile="$backend.block"
  go tool pprof -top -cum "$profiles/$backend.block"
  go tool pprof -top "$profiles/$backend.mutex"
done
```

`SQLiteMixed` uses the execution database configuration, a file on local
storage and one sandbox per worker. Every fourth operation writes a deadline;
the rest look up ownership. Check `errors/op` before comparing throughput.
`pool-wait-us/op` is total time queued for a connection divided by all operations.
`LifecycleRenew` injects a 2 ms native inspection delay (Docker HTTP fixture or
Apple CLI stub) and uses in-memory SQLite. Workers share a single ID or use
distinct IDs. Each sample includes waiting, inspection, persistence and timer
replacement. The Go profiles aggregate all worker counts and both key patterns;
use `-bench='LifecycleRenew/workers=8/shared=false'` to isolate independent work.

With the [live prerequisites](#live-prerequisites) below, run the separate
small-batch test against a real daemon, with no other native suite running:

```sh
OPENSBX_E2E_LOCAL_REGISTRY=1 go test -tags='e2e performance' ./e2e \
  -run '^TestParallelLifecycle$' -count=1 -timeout=12m -v
```

### Local comparison (2026-12-12)

Baseline `ddccda3`, Go 1.26.12, Apple M5, darwin/arm64, 10 logical CPUs.
Values below are medians of three runs, without race instrumentation. They are
descriptive, not CI thresholds or measurements of native Apple Container.

| Renewal, 8 workers | ops/s before → after | p50 ms | p95 ms | allocs/op |
| --- | ---: | ---: | ---: | ---: |
| Docker, distinct IDs | 279 → 3000 | 3.18 → 2.39 | 54.21 → 4.23 | 537 → 549 |
| Docker, shared ID | 297 → 310 | 3.10 → 25.41 | 55.43 → 27.59 | 538 → 537 |
| Apple, distinct IDs | 318 → 2187 | 24.94 → 3.33 | 27.87 → 4.84 | 649 → 659 |
| Apple, shared ID | 327 → 312 | 24.38 → 25.54 | 26.34 → 27.71 | 651 → 654 |

The baseline Docker block profile attributed 14.25 cumulative seconds to
`lockLifecycle`; the Apple mutex profile attributed 25.12 s to renewal. Waiting
now appears under keyed channel acquisition (13.25 s Docker, 13.02 s Apple
across **all** cases, including intentional serialization). Docker's old polling
loop allowed one worker to reacquire repeatedly: the shared-ID median rose as
waits became more evenly distributed. Independent operations allocate slightly
more. No renewal failed in the simulated runs.

With 16 workers, mixed SQLite errors fell from 7.13% to zero; median cost
went from 115 to 79 µs/op with 1.11 ms of aggregate pool wait per operation.
A separate local experiment with a 250 ms timeout on every connection still
failed with four connections (1.86% rollback journal, 17.29% WAL). Single-
connection WAL reached 39 µs/op without errors. These earlier measurements
predate the default switch to WAL. For the read-only control benchmarks above
(`-benchtime=200ms -count=3`), listing 100 records took 236 → 237 µs in
file SQLite and 24.6 → 20.6 µs in the authenticated HTTP fixture. Allocations
were unchanged at 4465 and 17 respectively.

Docker Desktop 29.10.1 (2 vCPUs, 3.8 GiB) completed one four-sandbox batch
in 3.80 s for creation (baseline 3.88), 3.20 s for restart (12.49), 3.11 s
for stop (12.30), and 83 ms for start (177). The baseline then returned HTTP
500 `SQLITE_BUSY` during renewal. The updated run completed all three rounds
of renewals and command submissions and verified cleanup. These are elapsed
batch times, not per-request percentiles.

## Filesystem snapshot timings

The real-process `SnapshotAndClone` scenario logs elapsed time for capture,
direct clone and MCP restore. Reproduce it with a local registry fixture:

```sh
OPENSBX_E2E_LOCAL_REGISTRY=1 go test -tags=e2e ./e2e \
  -run '^TestEndToEnd$/(ImagesPullExportImport|SnapshotAndClone)$' -count=1 -v -timeout=12m
```

Set `OPENSBX_E2E_RUNTIME=container` for Apple or `OPENSBX_E2E_RUNTIME=firecracker`
on a [prepared KVM host](firecracker.md). Use a normal daemon for timing.
Capture includes export, compression, verification and publication. A clone
includes a new capture and sandbox startup. Restore uses the existing snapshot
after the daemon restarts; native caches may already be warm. The reported size
counts compressed OCI content, not total peak disk space.

Single local observations on Apple Silicon, 2026-12-12, with the pinned
`node:25-alpine` fixture and non-race daemons:

| Backend | Stored bytes | Capture | Direct clone | MCP restore |
| --- | ---: | ---: | ---: | ---: |
| Docker Desktop 29.10.1 (`runc`) | 69,591,318 | 2.61 s | 4.87 s | 1.95 s |
| Apple Container 1.7.1 | 69,589,607 | 2.63 s | 5.30 s | 2.95 s |

These are smoke-test timings, not comparative benchmarks. The Apple run used
a race-instrumented test client and a CGO-disabled daemon. Neither run measures
latency under concurrent capture load.

## Live prerequisites

Use the project's Go toolchain, `curl` with `.localhost` support and an already
running local runtime. Docker requires its CLI and local daemon; CLI and server
must use the same `DOCKER_HOST` if set. Remote daemons are unsupported.
Apple requires Apple Silicon macOS, Apple Container 1.7.1 or 1.4.1, a configured kernel
and locally available trusted vminit. See [runtime setup](runtimes.md).

Registry access to `node:25-alpine` is needed. `OPENSBX_E2E_LOCAL_REGISTRY=1`
loads a [pinned platform digest](../e2e/registry_test.go) from Docker Hub and
serves it locally. Each run pulls, exports and imports the selected OCI image
into private state. Setup and cleanup are excluded from warm measurements.
The first create is timed separately when the managed native tag was absent.

## Run Docker, then Apple

Prefer `scripts/benchmark.sh --runtime all --profile standard` for a repeatable
baseline. The following low-level commands collect **one custom run** per
runtime without aggregation. Run sequentially. Do not concurrently run tools that
mutate the same runtime resources. The harness supplies its own API key.

```sh
(
  set -eu
  export OPENSBX_E2E_LOCAL_REGISTRY=1
  reports="$HOME/opensbx-performance-artifacts"
  mkdir -p "$reports/docker" "$reports/container"

  OPENSBX_E2E_RUNTIME=docker \
  OPENSBX_PERF_ARTIFACTS="$reports/docker" \
  go test -tags='e2e performance' ./e2e \
    -run '^TestPerformance$' -count=1 -v -timeout=15m

  OPENSBX_E2E_RUNTIME=container \
  OPENSBX_PERF_ARTIFACTS="$reports/container" \
  go test -tags='e2e performance' ./e2e \
    -run '^TestPerformance$' -count=1 -v -timeout=15m
)
```

The subshell stops if Docker fails. Omit the second invocation on a Docker-only
host. `-count=1` avoids cached results; the exact selector excludes ordinary E2E
scenarios and synthetic tests. Do not add `-race` to timing runs. The suite
timeout accommodates setup and cleanup; larger settings may require more time.
Let deadlines and cleanup finish instead of killing the test runner.

## Configuration

The defaults below are for direct `go test` with no profile. Bounds are
inclusive and validated before live setup. The script normalizes overrides;
use direct collection to customize a run.

| Variable | Default | Meaning / bounds |
| --- | --- | --- |
| `OPENSBX_E2E_RUNTIME` | `docker` | `docker`, `container` or `firecracker` |
| `OPENSBX_PERF_PROFILE` | `custom` | `custom`, `quick`, `standard`, `full` or `stress` |
| `OPENSBX_PERF_MAX_SANDBOXES` | `4` | 2–100; concurrent batches in `full` and `stress` only |
| `OPENSBX_PERF_ITERATIONS` | `3` | 1–20 lifecycle and exec/log samples |
| `OPENSBX_PERF_COMMAND_HISTORY` | `10` | 1–100 preloaded commands, plus proxy and measured commands |
| `OPENSBX_PERF_RATE` | `5` | 1–200 total mixed arrivals/second, not per endpoint |
| `OPENSBX_PERF_DURATION` | `10s` | 1s–2m arrival scheduling window |
| `OPENSBX_PERF_MAX_VUS` | `10` | 1–50 concurrent requests; name retained for existing configurations |
| `OPENSBX_PERF_REQUEST_TIMEOUT` | `5s` | 1s–30s HTTP-load and first-log-data deadline |
| `OPENSBX_PERF_ARTIFACTS` | Retained temporary directory | Absolute directory, printed in verbose output |
| `OPENSBX_E2E_BINARY` | Build `cmd/api` | Existing executable; prefer an absolute path |
| `OPENSBX_E2E_ARTIFACTS` | No retained process log | Optional absolute diagnostics directory |

Go duration strings including `1.5s` and `1500ms` work within these bounds.
`OPENSBX_PERF_PREALLOCATED_VUS` and `OPENSBX_PERF_K6` are obsolete and unused;
the Go generator has no virtual-user preallocation or executable prerequisite.
The shared harness retains its own 90-second HTTP deadline; command completion
observation uses 15 seconds.

## HTTP load model

[The Go generator](../e2e/performance_load_test.go) schedules one GET per arrival,
round-robin across five routes:

| Report endpoint | Request |
| --- | --- |
| `health` | `/v1/health`; includes actual runtime `Ping` |
| `sandbox_list` | `/v1/sandboxes`; validates the single test sandbox |
| `sandbox_inspect` | `/v1/sandboxes/{id}` |
| `command_history` | `/v1/sandboxes/{id}/cmd`; validates the fixed history count |
| `proxy_app` | Test-owned `.localhost` URL `/`, controlled Node app |

Arrival deadlines are absolute and independent of response time. There is no
request queue: arrivals are dropped if all concurrency slots are busy. If the
scheduler misses an entire arrival interval, that arrival is dropped rather than
sent in a catch-up burst. The report separates capacity drops, scheduler drops
and future arrivals canceled by the parent context;
`offered = achieved + dropped` always reconciles. Achieved counts completed
attempts including failures, not only successful responses. Achieved rate is
completed attempts divided by the configured scheduling window; some complete
after that window. Total elapsed load time includes draining pending requests.

Pending requests finish under their own deadline; ending the arrival window does
not cancel them. The collector's outer deadline is duration + request timeout +
2s. Parent cancellation joins all requests and fails collection with partial
data retained. There is no latency gate for slow responses or dropped arrivals.

The transport reuses connections, bypasses ambient proxies, refuses redirects
and dials only configured loopback destinations. Sandbox `.localhost` URLs
connect to `127.0.0.1` while retaining the original HTTP Host. This is not an OS
DNS/browser compatibility test. Authentication is sent only to management routes,
never health or the sandbox app. This transport differs from the CLI client,
which disables keepalive to prevent implicit mutation replay.

Per-route data includes requests, validated successes, status/payload failures,
transport errors and timeouts (a subset of transport errors). Every started
attempt has a latency sample, including errors. Timing uses Go's monotonic
`time.Since`, from HTTP request dispatch through complete bounded body reading
and closing, including connection establishment but excluding payload validation.
Reports store fractional
milliseconds; no fixed clock-resolution guarantee is claimed. An unvisited route
has known-zero counts and `latency_ms: null`. Dropped counts are exact observed
counts, including zero.

## Lifecycle, commands and resources

The fixture has one sandbox during HTTP load and at most two during baseline
lifecycle measurement. Both runtimes request 1 CPU and 1024 MiB. Docker VM
capacity and Apple guest virtualization still differ. Use the same backend,
machine and runtime limits for revision comparisons.

- `lifecycle/create`, `stop`, `start`, `restart`, `renew`, `delete`: local HTTP timings including
  encoding, transfer and body reading. Ownership/native verification is untimed.
  If verification fails after a timed response, its diagnostic does not mark the
  already collected sample missing. Uncertain state stops subsequent creations
  and dependent measurement phases; exact-resource cleanup still runs.
- `exec/acceptance`: POST through command registration, excluding guest completion.
- `exec/true`, `exec/node_version`: WebSocket direct sessions through confirmed
  exit, including the handshake. Neither includes polling or artificial dwell.
- `run/first_result`: local Go client call to `POST /runs` through the first
  nonempty stdout chunk from `echo ok` in a new sandbox. `run/total` includes
  the exit event after deletion. Both measurements require correct output and exit.
- `exec/completion`: POST start until the API exposes guest exit code; includes
  25ms polling and the Node workload's intentional 150ms dwell.
- `logs/first_data`: attachment start to first nonempty stdout/stderr NDJSON
  record. Empty records/headers are not data. A split marker is validated across
  records without moving the first-data timestamp. Output may already be retained;
  this is not guest emit-to-consumer latency.
- `http/load`: scheduling window plus draining, not individual endpoint latency.

One-second macOS/Linux `ps` samples observe only the OpenSBX server PID: CPU
percentage and RSS in kilobytes. They exclude runtime daemons, guests and the Go
test/load-generator process. Linux `%cpu` is process-lifetime average, not an
instantaneous one-second delta; platform semantics differ. Unsupported samples
are unavailable, not invented zeros.

## Reports and cleanup

Verbose output prints the summary and a unique private JSON file:
`opensbx-performance-<runtime>-<UTC timestamp>-<pid>.json`. Schema **3**
adds individual `samples_ms`, population standard deviation, process samples
by phase, environment details, daemon binary SHA-256 and profile settings.
Older schema versions cannot be pooled: they lack raw observations and used
different memory limits. The wrapper also writes one summary per runtime.

Reports include runtime/image digest, OS/architecture/Go, revision/dirty state,
generator/connection policy, configuration, dataset, counts, scopes, diagnostics,
small-sample warnings, process observations and `test_failed`. Outcome counters,
arrival counts and latency counts are reconciled before accepting load results.
JSON `errors` and verbose `error_records` are diagnostic records; use per-endpoint
counters for request-error counts, without double-counting timeouts.

Reports refuse overwrite and use private permissions. API keys and raw error
details are not serialized. Optional diagnostics retain the shared harness's
runtime-server log; review those before sharing and avoid secrets in paths.

Collection fails for invalid configuration, setup, broken measurement integrity,
report writing, ownership verification or cleanup. Measured request errors,
timeouts and dropped load are data; a passing test is not a performance/error-rate
endorsement. A report is attempted after report setup even on subsequent failure;
early setup errors or externally killing the runner may leave no report.

[Harness cleanup](../e2e/README.md#isolation-and-cleanup) removes only exact owned
resources, verifies native/database/cache absence and removes disposable state.
Existing resources/cache references are preserved. No global prune or runtime
service stop is performed. Ambiguous Docker image ownership is rejected before
materialization. Cleanup failures remain failures.

Sources: [collector](../e2e/performance_test.go),
[report/configuration helpers](../e2e/performance_support_test.go),
[helper regressions](../e2e/performance_support_test_cases_test.go),
[synthetic HTTP tests](../e2e/performance_load_cases_test.go).
