# OpenSBX benchmark results

Warm-cache measurements unless noted. Time in milliseconds. Percentiles pool individual samples, not run averages. p95 requires 20 observations; p99 requires 1,000. HTTP latency includes failed attempts. See the methodology for scope and limitations.

## Apple Container 1.7.1 (build: release, commit: a15b460)

Apple M5 · darwin 27.2.1/arm64 · 10 logical CPUs · 24.0 GiB RAM · go1.26.12

- Revision `7667056f36000670bd29f984413d93f05e50f722` (local changes), binary SHA-256 `ddf2408767379234e15712cebe5caad6297d84d0a196a1a6464c5cf134aa19de`.
- `node:25-alpine` · `sha256:818761312e481165909adaaec0a09e23076e2fed626000c8e286f1d9470e4551`.
- `standard`: runs: 5 · iterations per run: 20 · warm-ups: 3 · 1 CPU / 1024 MiB per sandbox.
- Mixed HTTP: 20 requests/s for 1m0s per run, 6000 offered, 6000 completed (20.00/s), 0 dropped, 0 failed (0.00%), 0 timeouts included in failures.

![Latency and resource measurements](container.svg)

| Operation | n | Min | Mean | p50 | p95 | p99 | Max | Std dev |
|---|---:|---:|---:|---:|---:|---:|---:|---:|
| `exec/acceptance` | 100 | 81.087 | 123.382 | 116.368 | 171.448 | — | 195.464 | 23.213 |
| `exec/completion` | 100 | 283.365 | 325.842 | 318.897 | 373.435 | — | 398.076 | 23.211 |
| `exec/node_version` | 100 | 60.699 | 76.733 | 74.906 | 88.343 | — | 98.414 | 6.297 |
| `exec/true` | 100 | 59.515 | 73.200 | 71.541 | 87.321 | — | 97.460 | 6.538 |
| `http/command_history` | 1200 | 1.245 | 2.189 | 2.133 | 2.602 | 3.599 | 5.852 | 0.319 |
| `http/health` | 1200 | 22.766 | 38.757 | 34.464 | 99.366 | 103.114 | 114.336 | 16.482 |
| `http/load` | 5 | 60001.407 | 60001.668 | 60001.484 | — | — | 60002.487 | 0.412 |
| `http/proxy_app` | 1200 | 16.357 | 28.052 | 27.885 | 30.886 | 34.997 | 107.987 | 3.809 |
| `http/sandbox_inspect` | 1200 | 11.435 | 20.954 | 20.942 | 22.824 | 23.935 | 46.268 | 1.565 |
| `http/sandbox_list` | 1200 | 12.465 | 20.382 | 20.364 | 21.987 | 23.167 | 53.563 | 1.653 |
| `lifecycle/create` | 100 | 653.204 | 716.223 | 718.247 | 779.951 | — | 856.176 | 40.879 |
| `lifecycle/delete` | 100 | 68.153 | 82.624 | 82.787 | 88.254 | — | 99.474 | 3.942 |
| `lifecycle/first_materialization` | 5 | 1419.769 | 1453.586 | 1460.901 | — | — | 1468.651 | 17.660 |
| `lifecycle/renew` | 100 | 14.873 | 21.629 | 21.978 | 23.405 | — | 26.507 | 1.672 |
| `lifecycle/restart` | 100 | 527.577 | 560.982 | 549.452 | 610.110 | — | 647.276 | 27.266 |
| `lifecycle/start` | 100 | 465.528 | 498.781 | 484.333 | 531.929 | — | 721.347 | 32.873 |
| `lifecycle/stop` | 100 | 63.206 | 80.347 | 80.968 | 84.814 | — | 92.458 | 4.072 |
| `logs/first_data` | 100 | 25.830 | 26.535 | 26.284 | 26.540 | — | 51.360 | 2.501 |
| `run/first_result` | 100 | 727.887 | 799.782 | 789.182 | 871.072 | — | 993.405 | 46.991 |
| `run/total` | 100 | 830.808 | 894.916 | 885.503 | 971.427 | — | 1084.182 | 49.262 |

### Daemon only

One-second `ps` samples; excludes the runtime and guests. Unavailable phases are omitted. Peak is the largest observed sample.

| Phase | n | Median CPU % | Median RSS MiB | Peak RSS MiB |
|---|---:|---:|---:|---:|
| after_delete | 15 | 0.00 | 66.58 | 71.17 |
| commands | 139 | 4.90 | 63.56 | 74.25 |
| http | 300 | 5.10 | 65.89 | 71.17 |
| idle | 15 | 0.00 | 65.80 | 66.12 |
| lifecycle | 208 | 2.90 | 62.30 | 73.56 |

## Docker 29.10.1

Apple M5 · darwin 27.2.1/arm64 · 10 logical CPUs · 24.0 GiB RAM · go1.26.12

- Revision `7667056f36000670bd29f984413d93f05e50f722` (local changes), binary SHA-256 `ddf2408767379234e15712cebe5caad6297d84d0a196a1a6464c5cf134aa19de`.
- `node:25-alpine` · `sha256:818761312e481165909adaaec0a09e23076e2fed626000c8e286f1d9470e4551`.
- Runtime capacity: 2 vCPUs, 4107341824 bytes.
- `standard`: runs: 5 · iterations per run: 20 · warm-ups: 3 · 1 CPU / 1024 MiB per sandbox.
- Mixed HTTP: 20 requests/s for 1m0s per run, 6000 offered, 6000 completed (20.00/s), 0 dropped, 0 failed (0.00%), 0 timeouts included in failures.

![Latency and resource measurements](docker.svg)

| Operation | n | Min | Mean | p50 | p95 | p99 | Max | Std dev |
|---|---:|---:|---:|---:|---:|---:|---:|---:|
| `exec/acceptance` | 100 | 15.888 | 32.021 | 32.664 | 36.864 | — | 40.871 | 4.244 |
| `exec/completion` | 100 | 218.084 | 234.011 | 234.841 | 238.770 | — | 242.589 | 4.143 |
| `exec/node_version` | 100 | 15.373 | 18.133 | 16.575 | 31.285 | — | 34.614 | 4.661 |
| `exec/true` | 100 | 13.748 | 23.938 | 21.556 | 35.546 | — | 39.769 | 8.073 |
| `http/command_history` | 1200 | 4.449 | 8.126 | 8.267 | 10.330 | 11.066 | 21.549 | 1.485 |
| `http/health` | 1200 | 1.186 | 3.431 | 3.523 | 4.441 | 5.355 | 11.868 | 0.882 |
| `http/load` | 5 | 60001.115 | 60001.746 | 60001.884 | — | — | 60001.931 | 0.317 |
| `http/proxy_app` | 1200 | 2.632 | 7.176 | 7.427 | 8.603 | 10.691 | 22.438 | 1.415 |
| `http/sandbox_inspect` | 1200 | 2.116 | 4.364 | 4.214 | 6.052 | 6.866 | 22.602 | 1.174 |
| `http/sandbox_list` | 1200 | 7.884 | 18.486 | 17.959 | 23.813 | 27.301 | 84.569 | 3.587 |
| `lifecycle/create` | 100 | 314.798 | 359.869 | 357.043 | 421.098 | — | 477.951 | 29.752 |
| `lifecycle/delete` | 100 | 27.633 | 36.752 | 36.022 | 43.569 | — | 53.581 | 4.946 |
| `lifecycle/first_materialization` | 5 | 2000.983 | 2095.347 | 2101.285 | — | — | 2200.262 | 73.764 |
| `lifecycle/renew` | 100 | 1.427 | 2.261 | 2.098 | 3.709 | — | 5.694 | 0.698 |
| `lifecycle/restart` | 100 | 54.630 | 75.507 | 76.372 | 90.077 | — | 101.199 | 10.044 |
| `lifecycle/start` | 100 | 33.088 | 40.693 | 38.581 | 59.196 | — | 66.192 | 7.005 |
| `lifecycle/stop` | 100 | 22.627 | 32.396 | 31.981 | 41.424 | — | 46.934 | 5.018 |
| `logs/first_data` | 100 | 22.093 | 28.603 | 28.380 | 31.602 | — | 35.581 | 1.972 |
| `run/first_result` | 100 | 313.259 | 367.120 | 371.540 | 397.796 | — | 418.744 | 22.056 |
| `run/total` | 100 | 344.796 | 407.132 | 411.948 | 439.003 | — | 468.166 | 23.067 |

### Daemon only

One-second `ps` samples; excludes the runtime and guests. Unavailable phases are omitted. Peak is the largest observed sample.

| Phase | n | Median CPU % | Median RSS MiB | Peak RSS MiB |
|---|---:|---:|---:|---:|
| after_delete | 15 | 0.00 | 142.89 | 151.92 |
| commands | 71 | 22.90 | 95.02 | 102.89 |
| http | 300 | 5.00 | 130.80 | 151.92 |
| idle | 15 | 0.00 | 65.55 | 66.14 |
| lifecycle | 67 | 20.50 | 74.23 | 89.31 |
