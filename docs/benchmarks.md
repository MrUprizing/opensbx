# Benchmarks

How long does it take to create a sandbox, run `echo ok` and delete it?
With the image ready, the median was **412 ms on Docker Desktop** and
**886 ms on Apple Container**. All 100 Docker runs and 97 of 100 Apple
runs finished in under a second, including confirmed deletion.

## Starting fresh vs. reusing a sandbox

For a sequence of short commands, most of the wait is in creating the
sandbox. In a running sandbox, `node --version` took **17 ms on Docker**
and **75 ms on Apple**, including the connection and exit status.

Times below are **median / p95 in milliseconds** across 100 samples per
operation. The p95 is the time by which 95% of requests finished.

| Operation | Docker Desktop 29.10.1 | Apple Container 1.7.1 |
| --- | ---: | ---: |
| Create a sandbox | 357 / 421 | 718 / 780 |
| First output from `echo ok` in a new sandbox | 372 / 398 | 789 / 871 |
| Same run, including deletion | 412 / 439 | 886 / 971 |
| Run `true` in an existing sandbox | 22 / 36 | 72 / 87 |
| Run `node --version` in an existing sandbox | 17 / 31 | 75 / 88 |
| Start a stopped sandbox | 39 / 59 | 484 / 532 |
| Restart a running sandbox | 76 / 90 | 549 / 610 |
| Renew the sandbox timeout | 2 / 4 | 22 / 23 |
| Stop | 32 / 41 | 81 / 85 |
| Delete | 36 / 44 | 83 / 88 |

**The first sandbox takes longer.** When the image was already local but
OpenSBX still had to prepare it in the runtime, creation took **2.10 s on
Docker** and **1.46 s on Apple** (medians of five attempts). These times
exclude the image download.

## Running commands in parallel

With 50 Docker sandboxes already running, it took **407 ms** to run `true`
in all of them and receive every exit code.

| Docker sandboxes | Create all | Run `true` in all | Delete all |
| ---: | ---: | ---: | ---: |
| 10 | 3.33 s | 110 ms | 230 ms |
| 50 | 16.50 s | 407 ms | 1.10 s |

Each phase started all requests together. Times are medians across three
rounds per batch size on Docker Desktop with 2 vCPUs and 3.83 GiB of RAM.

## Snapshots and clones

A direct clone captures the stopped sandbox's filesystem and starts a new
copy. If you need several copies of the same workspace, [save a snapshot](snapshots.md)
once and restore it for each copy.

| Operation | Docker Desktop | Apple Container |
| --- | ---: | ---: |
| Capture a snapshot | 2.61 s | 2.63 s |
| Restore a saved snapshot via MCP | 1.95 s | 2.95 s |
| Clone directly | 4.87 s | 5.30 s |
| Compressed snapshot size | 66.4 MiB | 66.4 MiB |

These are [single observations](performance.md#filesystem-snapshot-timings)
per backend. Capture time and storage depend on the files in the sandbox.

## Daemon memory and CPU

At idle, OpenSBX used about **66 MiB** with either backend. The table shows
median CPU and resident memory (RSS) sampled once per second for the daemon
alone. The runtime, VMs and sandbox processes are separate.

| Phase | Docker CPU | Docker RSS | Apple CPU | Apple RSS |
| --- | ---: | ---: | ---: | ---: |
| Idle | 0% | 65.5 MiB | 0% | 65.8 MiB |
| Sandbox lifecycle | 20.5% | 74.2 MiB | 2.9% | 62.3 MiB |
| Commands and disposable runs | 22.9% | 95.0 MiB | 4.9% | 63.6 MiB |
| HTTP load | 5.0% | 130.8 MiB | 5.1% | 65.9 MiB |

Each backend handled **6,000 HTTP requests at 20 requests/s** without errors
or drops. Requests to the Node app through the proxy took a median of 7.4 ms
on Docker and 27.9 ms on Apple. This was a fixed load, not a throughput limit.

## Where the time went

- **Faster restarts came mostly from faster shutdown.** Compared with the
  original baseline, median restart fell from 3.11 s to 76 ms on Docker and
  from 5.87 s to 549 ms on Apple. The idle process now handles termination
  signals promptly. Booting an Apple VM still took about 450 ms.
- **Apple's slowest runs spent most of their time waiting for cleanup.**
  In the previous build, 9 of 100 runs took over a second after first output.
  Giving the idle shell a single output channel brought that count to zero.
  End-to-end p95 fell from **4,082 to 971 ms**.

## Reproduce the standard benchmark

December 12, 2026 · Apple M5 · 24 GiB RAM · macOS 27.2.1 · Go 1.26.12.
Both backends ran `node:25-alpine` (ARM64) with 1 CPU and 1 GiB per sandbox.
The standard benchmark covers sandbox latency, commands, HTTP and daemon
resources. Each backend ran five rounds of 20 iterations with verified cleanup.

To reproduce with [both runtimes running](performance.md#live-prerequisites):

```sh
scripts/benchmark.sh --profile standard --runtime all
```

[Original samples and reports](https://github.com/MrUprizing/opensbx/tree/6ea4124a6212c6d2b8c3bf0a7e27c18bebab381d/docs/benchmarks/results) ·
[Measurement details](performance.md#lifecycle-commands-and-resources)
