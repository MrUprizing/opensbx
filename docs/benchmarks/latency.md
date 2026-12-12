# Where sandbox startup time goes

The largest avoidable cost in the [original baseline](results/2026-12-12/README.md)
was preparing the native image, even when that image was already present. The
local OCI lookup and the database adoption step each took less than 2 ms at
the median on both backends.

## Warm provisioning profile

Median wall time in milliseconds, before and after changing image verification.
The PID 1 change was **not** included in this diagnostic. Each column pools five
new sandbox requests and five disposable runs from one daemon. Timings are
nested: the materialization and creation rows are part of provisioning.

| Timed call | Docker before | Docker after | Apple before | Apple after |
| --- | ---: | ---: | ---: | ---: |
| `Service.provision` | 986.1 | 373.2 | 2,062.6 | 745.9 |
| `ResolveImage` | 0.5 | 0.6 | 0.5 | 0.5 |
| `Adapter.Materialize` | 903.8 | 314.1 | 1,560.4 | 258.9 |
| `Adapter.Create` | 81.4 | 60.8 | 494.7 | 488.7 |
| Native create | 20.3 | 12.5 | 27.3 | 23.0 |
| Native start during creation | 46.6 | 41.7 | 448.6 | 447.1 |
| `Adopt` | 0.5 | 0.5 | 1.5 | 1.9 |

- **Docker:** `verifyCacheLayers` took 593 ms to decompress and hash the
  exported layers. `verifyCache` now computes SHA-256 while copying each fresh
  engine export. A byte-for-byte match with a previously verified archive for
  the same manifest, config and platform avoids that expansion. All ten warm
  exports matched. `ImageSave` through copying and closing the file still took
  309 ms. Engines that vary the archive encoding will get fewer hits.
- **Apple Container:** `Store.Import` took 709 ms and the subsequent temporary
  store resolution and identity check took another 618 ms. `VerifyNativeArchive`
  now checks the exported graph against the validated local source in 119 ms.
  It can reuse expanded layer verification because the selected manifest binds
  the exact compressed bytes. Unlike Docker, two native saves produced different
  archive hashes. Comparing the whole tar would have missed this reuse.
  A warm hit also avoids building and loading another OCI archive.
- **Remaining costs:** Apple's `start` alone took 447 ms. Each direct session
  also verifies the live container before `exec`; `RenewExpiration` checks the
  live inventory before updating the deadline. Removing those checks would
  change how the daemon handles stale or replaced resources.

## Command execution

Docker checks the exit status after the attached stream closes. Its 20 ms
polling interval looked like a possible source of latency. We instrumented
`ExecInspect` with the current interval and with a 1 ms initial delay doubling
up to 20 ms. Each build ran 100 sequential `true` sessions, then 20 iterations
of the mixed collector with three direct sessions per iteration. **All 320
sessions returned an exit status on the first inspection.** With the current
code the inspection itself took 0.97 ms at p50 and 1.94 ms at p95. Changing
the retry interval would not have saved time in any of these samples.

On Apple the native `exec echo ok` alone took 54 ms at p50 in the five CLI
controls below. A faster transport would have to preserve separate stdout
and stderr, guest exit codes, cancellation and the live ownership check.

## Native controls and shutdown

Using the prepared workload directly through each native CLI, the median of
five sequential `create`, `start`, `exec echo ok` sequences was 113 ms on
Docker and 544 ms on Apple. These include CLI startup and the command's exit,
but exclude OpenSBX verification, ownership and cleanup. They are not API
first-output measurements. The Docker adapter uses the SDK, not the Docker CLI.

With the original idle command, native stop took 3.09 s on Docker and 5.40 s
on Apple in a single control each. In three further trials per runtime, Docker
init and an Apple shell handling `TERM` while waiting for `sleep` reduced median
native stop time to 48 ms and 86 ms respectively. Neither experiment shortened
the runtime's grace period. See [runtime differences](../runtimes.md#runtime-differences)
for PID limits and compatibility.

## Apple cleanup after first output

We retained [samples from the first candidate](initial-candidate.json)
separately because the HTTP scheduler skipped seven arrivals in its last
Apple round. No submitted request failed, but the comparison tool correctly
rejected this series. In the separate
disposable-run phase, 11 of 100 Apple runs took over a second **after** first
output, up from 4 of 100 in the original baseline. The total p95 moved from
2,338 to 4,113 ms even though the median fell from 2,225 to 955 ms.

A 20-run diagnostic reproduced one 4,010 ms run: provisioning took 731 ms,
the session 83 ms, the ownership lookup 21 ms and `container delete --force`
3,170 ms. Apple Container 1.7.1 calls `try await client.stop(options: opts)`
with `signal: "SIGKILL"` for a running container during
[forced deletion](https://github.com/apple/container/blob/1.7.1/Sources/Services/ContainerAPIService/Server/Containers/ContainersService.swift#L850-L865).
That call is distinct from a normal `stop`. The trace locates the delay at
the native CLI boundary; it does not identify the internal cause. OpenSBX
waits for confirmed deletion before returning the guest exit code.

We also ran 60 native `create`, `start`, `exec echo ok` trials, alternating
between forced deletion and an explicit stop followed by deletion. Both
paths took over three seconds once in 30 trials, in `delete` for the first
and `stop` for the second. An extra stop increased median cleanup from 83
to 115 ms, so we kept the single native operation.

## Follow-up: lifecycle controls

### Image verification

On Apple, OpenSBX now hashes every matching compressed layer directly from the
fresh export. This avoids writing a second copy, syncing it and reading it
back to hash again. The verifier still walks the native graph, checks sizes
and identities, and revalidates the local source. Without a validated source,
it still stages and expands the layers. The native export itself stays on
disk: Apple's [stdout path](https://github.com/apple/container/blob/1.7.1/Sources/ContainerCommands/Image/ImageSave.swift)
also creates a temporary tar, then copies it in 4 KiB chunks.

We alternated the old and new verifier in a temporary Go build, reversing
order each round. Both paths used the same daemon, pinned image and running
Node app. After two warm-up pairs, each of 24 pairs included a create,
stop, start, restart, delete and a separate disposable `echo ok` per path.
Native state and cleanup checks ran outside the timers.

| Apple operation | n per path | Before p50 (ms) | Streaming p50 (ms) | Before p95 (ms) | Streaming p95 (ms) |
| --- | ---: | ---: | ---: | ---: | ---: |
| Verify native archive | 48 | 116 | 56 | 144 | 63 |
| Prepare image, including verification | 48 | 254 | 194 | 318 | 218 |
| Create | 24 | 746 | 702 | 792 | 834 |
| Start | 24 | 481 | 477 | 519 | 485 |
| Restart | 24 | 540 | 541 | 612 | 572 |
| First output | 24 | 816 | 760 | 1,038 | 803 |
| Disposable run including cleanup | 24 | 914 | 857 | 4,123 | 4,018 |

Creation was faster in 22 of 24 pairs but its p95 rose in this small sample.
Start and restart do not prepare an image. These are paired diagnostics,
not a replacement for the standard benchmark.

On Docker, 20 rotations of the same 61,518,848-byte SDK export took 288 ms
with SHA-256 and file output, 276 ms with SHA-256 alone and 279 ms just
draining the response (medians). Even removing all client-side verification
would leave the cost of transferring the fresh export. In 100 alternating
HTTP pairs, sharing one inspection between state and ownership checks changed
start from 36.66 to 36.14 ms and stop from 30.29 to 30.81 ms. Neither control
justified changing the Docker path.

### Native start and disposable execution

With the same pinned image, the median of 20 native Apple starts was 449 ms
with the default settings, 450 ms with a quiet kernel and 446 ms without
networking. Removing networking changes the sandbox contract. In one default
boot trace the kernel reached `/sbin/vminitd` at 106 ms of guest uptime. The
agent then took 40 ms to serve its API and another 116 ms to report the
initial process running. These guest timestamps do not include host-side
runtime startup. Apple Container 1.7.1 boots the container on
[start](https://github.com/apple/container/blob/1.7.1/Sources/ContainerCommands/Container/ContainerStart.swift#L84-L105);
the CLI has no VM state restore operation. A filesystem clone is not a VM resume.

We also compared starting a shell that ran `echo ok` via `start --attach`
with a detached idle shell followed by `exec`. Both used a separate create
and forced deletion. The controls checked stdout, stderr and exit 7 separately.
The table sums only the timed native commands per trial, excluding any extra
stop/start probes. It measures through command exit, **not** first output.

| Native CLI path | n | Through command exit, p50 | Including deletion, p50 |
| --- | ---: | ---: | ---: |
| Docker detached + exec | 20 | 105 ms | 156 ms |
| Docker attached | 19 | 105 ms | 133 ms |
| Apple detached + exec | 20 | 552 ms | 645 ms |
| Apple attached | 19 | 535 ms | 582 ms |

The attached controls would run user code before OpenSBX verifies the
running sandbox, adopts it and signals readiness. We kept the separate
session so a failed adoption or disconnected client can prevent execution.
Docker production calls use the SDK. These measurements are not savings
to subtract from the HTTP benchmark.

### Apple idle process I/O

In the Apple controls, six slow native stops/deletes and seven more in a
second experiment each matched **two** runtime log entries for the same
initial process: `timeout waiting for IO to complete`. Apple's
[`waitIoComplete`](https://github.com/apple/containerization/blob/0.54.0/Sources/Containerization/LinuxProcess.swift#L483-L505)
uses `Timeout.run(seconds: 3)` while waiting for stdout and stderr to finish.
Both the [exit monitor](https://github.com/apple/container/blob/1.7.1/Sources/Services/RuntimeLinux/Server/RuntimeService.swift#L963-L976)
and [stop path](https://github.com/apple/container/blob/1.7.1/Sources/Services/RuntimeLinux/Server/RuntimeService.swift#L1368-L1399)
wait for the initial process. Redirecting the idle shell's output to `/dev/null`
did not resolve the problem: 6 of 60 deletes still exceeded a second, versus
1 of 60 alternating controls.

Instead, new sandboxes give only the idle shell a terminal. Apple's
[runtime](https://github.com/apple/container/blob/1.7.1/Sources/Services/RuntimeLinux/Server/RuntimeService.swift#L250-L260)
then configures one output channel for that process. Each
[`exec`](https://github.com/apple/container/blob/1.7.1/Sources/ContainerCommands/Container/ContainerExec.swift#L52-L62)
still selects its own terminal mode (`config.terminal = tty`). In 60
alternating trials per variant, native delete p95 fell from 3,277 to 97 ms.
All five slow control deletions matched the same paired timeout messages.
None of the terminal trials exceeded one second. Both variants exercised
20 stop/start cycles and checked independent stdout, stderr and exit code 7.

In the [standard series](results/2026-12-12-lifecycle/README.md), subtracting
first output from total time **within each run** gave a median of 94 ms
after output, previously 93 ms. The p95 fell from 3,213 to 104 ms, and the
maximum was 157 ms. This interval includes command completion and confirmed
deletion. No stop, restart or delete exceeded one second in the new series.

### Apple stats

In a separate HTTP test, `stats` p50 fell from 4,368 to 2,194 ms. Each
build reported five idle samples, three with one busy core and one after
restart. Apple Container 1.7.1 reports `cpuUtilization` as a fraction of a
core, so one invocation suffices. The new build reported 0% idle and
99.46–100.02% busy, and rejected a sample spanning a restart. Missing or
null utilization (including 1.4.1) still requires two counter readings.

## Method

The follow-up used the same host and image as the original diagnostics,
with `7667056` and local changes. For the original diagnostics on 2026-12-12,
we used the [standard baseline host and image](README.md),
revision `1757fdc` and a local candidate. Temporary Go build overlays placed
monotonic timers around the calls above. The `custom` collector ran one warm-up,
five iterations and a 10-second window at 5 requests/s per backend. We excluded
the expected missing-image request, warm-up and proxy app setup. Native calls
were timed separately against the same pinned ARM64 image with 1 CPU and
1,024 MiB. Both harnesses verified cleanup. [Diagnostic samples](latency-samples.json)
are in milliseconds. The short profiles locate work; use the uninstrumented
standard runs for end-to-end comparisons.
