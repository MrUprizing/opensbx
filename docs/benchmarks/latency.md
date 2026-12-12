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

## Method

On 2026-12-12, we used the [standard baseline host and image](README.md),
revision `1757fdc` and a local candidate. Temporary Go build overlays placed
monotonic timers around the calls above. The `custom` collector ran one warm-up,
five iterations and a 10-second window at 5 requests/s per backend. We excluded
the expected missing-image request, warm-up and proxy app setup. Native calls
were timed separately against the same pinned ARM64 image with 1 CPU and
1,024 MiB. Both harnesses verified cleanup. [Diagnostic samples](latency-samples.json)
are in milliseconds. The short profiles locate work; use the uninstrumented
standard runs for end-to-end comparisons.
