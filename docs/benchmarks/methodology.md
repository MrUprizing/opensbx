# Benchmark protocol

Use [the runner](../../scripts/benchmark.sh) on a quiet host with the
[live prerequisites](../performance.md#live-prerequisites) already configured.
The reference workload is the platform-specific `node:25-alpine` manifest
pinned in [the registry fixture](../../e2e/registry_test.go). The fixture still
downloads public content. Network downloads, image export/import, builds and
daemon startup take place outside the operation timers.

## Run design

| Profile | Runs per backend | Warm-up creates per run | Iterations per run | Main HTTP window | Additional work |
|---|---:|---:|---:|---|---|
| `quick` | 1 | 1 | 3 | 5/s for 10 s | Setup check |
| `standard` | 5 | 3 | 20 | 20/s for 60 s | Reference baseline |
| `full` | 5 | 3 | 20 | 20/s for 60 s | 5, 50, 100/s; batches, files, snapshots, agents |
| `stress` | 5 | 3 | 20 | 20/s for 60 s | 5, 50, 100, 200/s; command and sandbox batches |

The runner builds a `CGO_ENABLED=0` daemon with `-trimpath`, and compiles the
Go test harness separately. Neither uses `-race`. `all` runs Docker then Apple
in each round, sequentially, using the same binary. Each run starts a new
daemon and private directory. The environment records the repository HEAD,
dirty flag, binary SHA-256, CPU, memory, platform, Go and runtime versions,
Docker engine capacity and image manifest. Use clean revisions for release
claims. Changing virtualization, host load, thermal conditions, caching or
the workload can change the results.

Each sandbox requests one CPU and 1,024 MiB, with the default `compatible`
profile. The first warm-up create is recorded separately as
`lifecycle/first_materialization` only when the native OpenSBX cache tag was
absent before setup. Shared layers and OS caches may still be warm. No user
images are evicted to simulate a cold machine. Other lifecycle timings use the
prepared image. `start` resumes a stopped sandbox; `create` provisions a new one.
The configured stop grace period and workload shutdown behavior affect both
`stop` and `restart`.

## What is timed

- A single Node HTTP app stays active while the collector creates a second
  sandbox, stops it, starts it, restarts it, renews its TTL and deletes it.
  Each local REST request is timed separately. Inventory verification is
  outside each timer. A failed ownership check stops dependent measurements.
- A separate ephemeral `echo ok` checks time to first output and completion,
  including cleanup in the latter. Direct `true` and `node --version` commands
  use a new WebSocket session on the existing sandbox. The tracked
  `exec/completion` workload deliberately waits 150 ms and includes polling;
  it does not measure minimal command latency.
- HTTP starts after command history is fixed. Requests rotate through health,
  list, inspect, command history and the sandbox app proxy. The default cap is
  ten simultaneous requests, with a five-second per-request timeout. A target
  rate is an offered load, not peak throughput. The generator does not retry or
  queue skipped arrivals. See [load accounting](../performance.md#http-load-model).
- One-second `ps` observations measure the daemon PID alone. `idle` follows
  image preparation, `commands` includes ephemeral runs, `http` covers the main
  load window and `after_delete` starts after sandbox removal. RSS peaks are
  sampled maxima. CPU semantics differ between macOS and Linux. These figures
  exclude the runtime, guests and generator. Missing measurements are omitted;
  the harness does not infer remote Go goroutine counts from host threads.

## Extended workloads

Extended operations run once per repetition, not once per lifecycle iteration.
Additional load steps use the same five routes and history as the main window.
Each step records its own transport failures, timeouts and dropped arrivals.
HTTP errors count once per failed request; timeouts are a subset.

- **Commands:** check 1 KiB, 100 KiB and 1 MiB of Node output byte for byte,
  then run 100 sequential `true` sessions and batches of 2, 4, 8 and 16.
- **Capacity:** simultaneous create and delete requests for batches of
  1, 2, 4, 5, 8, 10, 16, 32, 50 and 100 up to `--max-sandboxes`, including
  the selected ceiling. A batch latency is elapsed wall time, not an individual
  request. Verify native IDs and collect staggered guest CPU and memory from
  `/stats` outside the timers. Logical state bytes cover the execution database
  directory, excluding native layers and the shared image catalog.
- **Files:** CLI push/pull of deterministic 1 KiB, 1 MiB, 10 MiB and 100 MiB
  files and trees of 100 and 1,000 one-KiB files. Generate data beforehand and
  verify every returned SHA-256 afterward. Throughput uses payload bytes, not
  archive headers or transport framing.
- **Snapshots:** capture stopped sandboxes with 0, 10, 100 or 500 MiB of
  deterministic, low-compressibility additional data. Measure REST capture,
  restore, direct clone and deletion, checking SHA-256 in each copy. Stored
  size counts compressed OCI content, not peak disk use. Also measure a pair
  of simultaneous captures on distinct stopped sources.
- **Agents:** REST, CLI and MCP each create a workspace, write and run a small
  Node program and verify `42`; a second scenario reads and edits a module,
  runs an assertion and retrieves a result file. A third restores prepared
  source from a snapshot and runs it. All three include deletion. Session setup,
  shared snapshot preparation and inventory checks are excluded. CLI timings
  include process startup. REST uses tracked execution, wait and log retrieval;
  MCP uses `command_run`. The differences describe user workflows rather than
  isolated transport overhead.

## Statistics and interpretation

Raw schema 3 files retain fractional milliseconds and individual CPU/RSS
samples. Pool all observations of a metric across compatible runs. Sort ascending
and linearly interpolate between adjacent ranks at `(n - 1) × p`; standard
deviation uses population variance. Markdown suppresses p95 below 20 and p99
below 1,000 observations. The JSON includes descriptive estimates even for
small samples. Charts use independent scales per panel.

The collector records failed attempts and drops even when `go test` succeeds.
The offline report requires one run per backend for `quick` and five for
`standard`, `full` and `stress`. Use `custom` for an arbitrary number of
direct runs. It rejects failed runs, missing core measurements, inconsistent
counts, changed hosts, working-tree status, workloads or binaries within a group. `compare` requires
the same backend and version, host metadata, settings, dataset and repetition
count, and rejects degraded HTTP windows. A slower p50/p95 or higher median RSS
of 10% triggers a warning; 25% latency or 20% RSS is critical. Lower throughput
uses 10% and 20%. Signals are advisory. Fixed-rate throughput alone cannot
prove an improvement in capacity. Repeat a change before drawing conclusions.

## CI

Required verification runs synthetic tests normally and under `-race`, plus
informational API and SQLite microbenchmarks in the job summary and diagnostics.
[Live benchmarks](../../.github/workflows/benchmarks.yml) is an independent
manual workflow with 30-day artifacts. Set `OPENSBX_BENCHMARK_RUNNER` to a
dedicated Docker runner label to enable weekly standard measurements.
Manual Apple runs require `OPENSBX_BENCHMARK_APPLE_RUNNER` with Apple Container
already running. Keep these runners separate from other native test suites.
