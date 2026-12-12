# Benchmarks

Time in milliseconds, **median / p95** across 100 runs per operation with a
prepared image. The p95 is the time within which 95% of runs finished.

| Operation | Docker Desktop 29.10.1 | Apple Container 1.7.1 |
| --- | ---: | ---: |
| Create a sandbox | 357 / 421 | 718 / 780 |
| First output from `echo ok` in a new sandbox | 372 / 398 | 789 / 871 |
| Same run, including deletion | 412 / 439 | 886 / 971 |
| Run `true` in an existing sandbox | 22 / 36 | 72 / 87 |
| Start | 39 / 59 | 484 / 532 |
| Restart | 76 / 90 | 549 / 610 |
| Stop | 32 / 41 | 81 / 85 |
| Delete | 36 / 44 | 83 / 88 |

**Setup:** Apple M5, 24 GiB RAM, macOS 27.2.1, `node:25-alpine` (ARM64),
1 CPU and 1 GiB per sandbox. Measured December 12, 2026.
Each backend also completed 6,000 HTTP requests at 20 requests/s with no
errors or drops.

To reproduce with [both runtimes running](performance.md#live-prerequisites):

```sh
scripts/benchmark.sh --profile standard --runtime all
```
