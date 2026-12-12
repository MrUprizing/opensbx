# OpenSBX benchmarks

**Time to first result** measures the wait from a local API call to the first
nonempty stdout from `echo ok` in a new sandbox. A successful sample must also
have the expected output, exit code and cleanup. Compare `run/total` to see
how long it takes to finish the entire disposable run.

The [measurement protocol](methodology.md) defines the workloads, sample sizes
and comparison rules. [Performance reference](../performance.md) covers
prerequisites, individual metrics, resource accounting and older experiments.
See [startup latency by function](latency.md) for the native controls and
the cost of verifying a prepared image on each backend.

## Verified image reuse and shutdown · 2026-12-12

[Full tables and charts](results/2026-12-12-optimized/README.md) ·
[Comparison](results/2026-12-12-optimized/comparison.md) ·
[Raw samples](results/2026-12-12-optimized/)

Median milliseconds before → after, using the same host, runtime versions,
workload and standard profile as the original baseline below. Both builds
included local changes: the comparison headings show the checkout revisions,
and the reports identify the actual binaries by SHA-256. The optimized build
used `1757fdc` plus the image verification and PID 1 changes.

| Operation | Docker Desktop | Apple Container |
| --- | ---: | ---: |
| First create without native cache reference (5 samples) | 3,062 → 2,139 | 2,637 → 1,451 |
| Create with prepared image (100 samples) | 958 → 371 | 2,045 → 775 |
| First output | 989 → 384 | 2,131 → 856 |
| Disposable run through deletion | 1,028 → 422 | 2,225 → 951 |
| Direct `true` | 20 → 26 | 73 → 71 |
| Start | 43 → 41 | 492 → 473 |
| Stop | 3,068 → 32 | 5,362 → 81 |
| Restart | 3,113 → 75 | 5,873 → 538 |
| Renew | 2.2 → 2.3 | 21.7 → 22.0 |

Both backends completed 6,000 of 6,000 HTTP requests with no failures.
All ten runs verified cleanup. We repeated the entire series after an
[earlier candidate](latency.md#apple-cleanup-after-first-output) had seven
scheduler drops. Its samples are separate from this comparison.

**Regressions:** Apple disposable-run p95 rose from 2,338 to 4,082 ms;
9 of 100 runs spent over a second after first output. Native CLI tests also
reproduced the delay. Apple health p95 rose from 42 to 102 ms and tracked
command acceptance p50 from 113 to 136 ms. Docker `true` p50 rose by 6 ms
and `node --version` p95 by 10 ms. The [exit-status profile](latency.md#command-execution)
found no retries. These measurements do not establish the cause of the
health or command latency changes.

## Original baseline · 2026-12-12

[Full tables and charts](results/2026-12-12/README.md) ·
[Docker JSON](results/2026-12-12/docker.json) ·
[Apple Container JSON](results/2026-12-12/container.json) ·
[Individual runs](results/2026-12-12/)

The standard series ran on macOS 27.2.1, Apple M5, 24 GiB. Docker Desktop
29.10.1 had 2 vCPUs and 3.83 GiB of VM memory. Apple Container 1.7.1 used
its native VM backend. Both used one CGO-disabled OpenSBX build from
`c476fab` with local benchmark changes and the same pinned ARM64 manifest.
Development and lightweight checks continued on the host during collection;
the two runtime suites never ran together. Treat these as local observations.

| Metric | Docker Desktop | Apple Container |
| --- | ---: | ---: |
| First output, p50 / p95 | 989 / 1,061 ms | 2,131 / 2,207 ms |
| Direct `true`, p50 / p95 | 20 / 36 ms | 73 / 85 ms |
| Restart, p50 / p95 | 3,113 / 3,129 ms | 5,873 / 6,104 ms |
| HTTP completed / offered | 6,000 / 6,000 | 6,000 / 6,000 |
| Median daemon RSS before warm-up | 66.09 MiB | 65.16 MiB |
| Median daemon RSS during HTTP | 137.04 MiB | 66.48 MiB |
| Median daemon RSS immediately after deletion | 144.75 MiB | 66.72 MiB |

**Follow-up:** the [shutdown experiments](latency.md#native-controls-and-shutdown)
isolated the multi-second delay in this baseline. With Docker, the OpenSBX daemon's RSS remained
elevated in the three seconds after deletion in all five rounds. A longer idle observation
and heap profile would distinguish retained allocations from allocator behavior.
All ten runs verified runtime, database and cache cleanup.

Use `--baseline docs/benchmarks/results/2026-12-12` with `--profile compare`
for a matching machine and configuration. The checked-in raw reports retain
all values, with compact numeric arrays and filenames ordered by round.

## Collect a baseline

```sh
scripts/benchmark.sh --profile quick --runtime docker
scripts/benchmark.sh --profile standard --runtime all --output "$HOME/opensbx-baseline"
```

Use `--runtime container` for Apple Container alone. The output must be a new
directory. Start with `quick` to check the runtime, registry and network
permissions. It is too small to characterize tail latency.

Each directory contains a readable `README.md`, one JSON summary and SVG per
backend, and private `opensbx-performance-*.json` files with individual samples.
Keep the raw files to audit results and compare revisions. To regenerate a
report, copy just those raw files into a new directory and use `--profile report`.

```sh
scripts/benchmark.sh --profile report --current "$HOME/opensbx-raw-copy"
scripts/benchmark.sh --profile compare \
  --baseline "$HOME/opensbx-baseline" --current "$HOME/opensbx-candidate"
```

`compare` writes `comparison.md` in the candidate directory. Neither offline
command starts a runtime or overwrites an existing file.

## Additional workloads

```sh
scripts/benchmark.sh --profile full --runtime docker --max-sandboxes 4
scripts/benchmark.sh --profile stress --runtime docker --max-sandboxes 8
```

Choose the batch ceiling for the **runtime's** resources. Each sandbox requests
1 GiB of memory. A Docker Desktop VM can have much less memory than its host.
The default ceiling is four; a 100-sandbox experiment needs a separately sized
environment. Run one suite at a time and let its cleanup finish.
