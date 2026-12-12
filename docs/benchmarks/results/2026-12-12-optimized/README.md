# OpenSBX benchmark results

Warm-cache measurements unless noted. Time in milliseconds. Percentiles pool individual samples, not run averages. p95 requires 20 observations; p99 requires 1,000. HTTP latency includes failed attempts. See the methodology for scope and limitations.

## Apple Container 1.7.1 (build: release, commit: a15b460)

Apple M5 · darwin 27.2.1/arm64 · 10 logical CPUs · 24.0 GiB RAM · go1.26.12

- Revision `1757fdc40a99adac0e41b802655403b18d570f3b` (local changes), binary SHA-256 `663cb4f76bb81eedb5b977ba9fc7d095d06e1f8f0e10db421f0fcc89f4b50a7a`.
- `node:25-alpine` · `sha256:818761312e481165909adaaec0a09e23076e2fed626000c8e286f1d9470e4551`.
- `standard`: runs: 5 · iterations per run: 20 · warm-ups: 3 · 1 CPU / 1024 MiB per sandbox.
- Mixed HTTP: 20 requests/s for 1m0s per run, 6000 offered, 6000 completed (20.00/s), 0 dropped, 0 failed (0.00%), 0 timeouts included in failures.

![Latency and resource measurements](container.svg)

| Operation | n | Min | Mean | p50 | p95 | p99 | Max | Std dev |
|---|---:|---:|---:|---:|---:|---:|---:|---:|
| `exec/acceptance` | 100 | 69.344 | 144.097 | 136.311 | 200.767 | — | 218.694 | 35.525 |
| `exec/completion` | 100 | 272.244 | 347.490 | 340.333 | 403.550 | — | 432.375 | 36.049 |
| `exec/node_version` | 100 | 59.075 | 73.125 | 72.242 | 88.687 | — | 97.611 | 7.321 |
| `exec/true` | 100 | 55.541 | 71.587 | 70.758 | 87.346 | — | 102.615 | 9.507 |
| `http/command_history` | 1200 | 1.290 | 2.357 | 2.230 | 3.239 | 4.012 | 5.136 | 0.483 |
| `http/health` | 1200 | 21.750 | 39.694 | 35.054 | 101.637 | 110.744 | 119.094 | 18.035 |
| `http/load` | 5 | 60000.853 | 60001.529 | 60001.482 | — | — | 60002.420 | 0.514 |
| `http/proxy_app` | 1200 | 14.317 | 28.922 | 28.712 | 34.382 | 38.913 | 126.631 | 5.361 |
| `http/sandbox_inspect` | 1200 | 12.817 | 20.483 | 20.234 | 24.294 | 26.965 | 67.716 | 2.605 |
| `http/sandbox_list` | 1200 | 12.427 | 19.683 | 19.657 | 23.306 | 25.578 | 38.444 | 2.445 |
| `lifecycle/create` | 100 | 693.412 | 776.517 | 774.671 | 855.748 | — | 927.839 | 44.239 |
| `lifecycle/delete` | 100 | 70.000 | 114.989 | 82.748 | 90.906 | — | 3317.058 | 321.866 |
| `lifecycle/first_materialization` | 5 | 1431.685 | 1452.265 | 1451.322 | — | — | 1479.928 | 15.974 |
| `lifecycle/renew` | 100 | 14.286 | 21.960 | 22.008 | 24.966 | — | 26.049 | 2.147 |
| `lifecycle/restart` | 100 | 482.092 | 645.175 | 537.694 | 651.033 | — | 3818.570 | 547.527 |
| `lifecycle/start` | 100 | 435.006 | 485.378 | 472.582 | 532.740 | — | 715.769 | 38.116 |
| `lifecycle/stop` | 100 | 61.717 | 112.586 | 81.479 | 89.703 | — | 3308.635 | 321.275 |
| `logs/first_data` | 100 | 25.877 | 29.799 | 26.730 | 52.544 | — | 55.235 | 8.463 |
| `run/first_result` | 100 | 760.598 | 855.999 | 856.119 | 929.651 | — | 1084.078 | 46.135 |
| `run/total` | 100 | 857.746 | 1229.884 | 951.054 | 4081.864 | — | 4159.441 | 898.274 |

### Daemon only

One-second `ps` samples; excludes the runtime and guests. Unavailable phases are omitted. Peak is the largest observed sample.

| Phase | n | Median CPU % | Median RSS MiB | Peak RSS MiB |
|---|---:|---:|---:|---:|
| after_delete | 15 | 0.00 | 67.91 | 77.77 |
| commands | 175 | 6.00 | 64.69 | 75.92 |
| http | 300 | 5.30 | 67.26 | 77.77 |
| idle | 17 | 0.00 | 64.97 | 65.20 |
| lifecycle | 228 | 2.95 | 71.17 | 73.47 |

## Docker 29.10.1

Apple M5 · darwin 27.2.1/arm64 · 10 logical CPUs · 24.0 GiB RAM · go1.26.12

- Revision `1757fdc40a99adac0e41b802655403b18d570f3b` (local changes), binary SHA-256 `663cb4f76bb81eedb5b977ba9fc7d095d06e1f8f0e10db421f0fcc89f4b50a7a`.
- `node:25-alpine` · `sha256:818761312e481165909adaaec0a09e23076e2fed626000c8e286f1d9470e4551`.
- Runtime capacity: 2 vCPUs, 4107341824 bytes.
- `standard`: runs: 5 · iterations per run: 20 · warm-ups: 3 · 1 CPU / 1024 MiB per sandbox.
- Mixed HTTP: 20 requests/s for 1m0s per run, 6000 offered, 6000 completed (20.00/s), 0 dropped, 0 failed (0.00%), 0 timeouts included in failures.

![Latency and resource measurements](docker.svg)

| Operation | n | Min | Mean | p50 | p95 | p99 | Max | Std dev |
|---|---:|---:|---:|---:|---:|---:|---:|---:|
| `exec/acceptance` | 100 | 17.045 | 31.649 | 32.753 | 37.845 | — | 44.331 | 5.299 |
| `exec/completion` | 100 | 218.647 | 234.900 | 235.033 | 244.969 | — | 267.012 | 8.040 |
| `exec/node_version` | 100 | 15.479 | 19.207 | 17.722 | 29.996 | — | 47.939 | 5.606 |
| `exec/true` | 100 | 13.467 | 26.136 | 25.904 | 39.434 | — | 46.920 | 8.491 |
| `http/command_history` | 1200 | 3.983 | 7.418 | 7.416 | 9.809 | 10.680 | 12.258 | 1.412 |
| `http/health` | 1200 | 1.241 | 3.089 | 3.135 | 4.355 | 4.917 | 15.479 | 0.913 |
| `http/load` | 5 | 60000.836 | 60002.316 | 60002.817 | — | — | 60002.932 | 0.789 |
| `http/proxy_app` | 1200 | 2.742 | 6.597 | 6.648 | 8.898 | 13.038 | 16.400 | 1.724 |
| `http/sandbox_inspect` | 1200 | 1.993 | 4.322 | 4.179 | 6.076 | 7.059 | 13.315 | 1.035 |
| `http/sandbox_list` | 1200 | 9.454 | 17.744 | 17.589 | 23.190 | 26.227 | 30.300 | 2.822 |
| `lifecycle/create` | 100 | 314.619 | 375.117 | 370.742 | 439.600 | — | 477.120 | 33.885 |
| `lifecycle/delete` | 100 | 29.831 | 37.623 | 36.758 | 45.952 | — | 55.891 | 5.113 |
| `lifecycle/first_materialization` | 5 | 2069.145 | 2119.043 | 2138.876 | — | — | 2150.309 | 32.992 |
| `lifecycle/renew` | 100 | 1.290 | 2.521 | 2.260 | 4.670 | — | 6.234 | 0.939 |
| `lifecycle/restart` | 100 | 55.915 | 76.479 | 75.180 | 91.904 | — | 96.676 | 9.716 |
| `lifecycle/start` | 100 | 33.712 | 42.935 | 40.928 | 59.542 | — | 65.263 | 7.224 |
| `lifecycle/stop` | 100 | 23.909 | 33.214 | 32.384 | 42.452 | — | 49.747 | 5.099 |
| `logs/first_data` | 100 | 22.747 | 29.508 | 29.509 | 33.599 | — | 36.360 | 2.546 |
| `run/first_result` | 100 | 338.082 | 389.181 | 383.905 | 449.352 | — | 463.257 | 32.192 |
| `run/total` | 100 | 371.705 | 430.152 | 421.548 | 492.462 | — | 509.288 | 34.697 |

### Daemon only

One-second `ps` samples; excludes the runtime and guests. Unavailable phases are omitted. Peak is the largest observed sample.

| Phase | n | Median CPU % | Median RSS MiB | Peak RSS MiB |
|---|---:|---:|---:|---:|
| after_delete | 15 | 0.00 | 143.98 | 149.62 |
| commands | 74 | 23.95 | 92.28 | 103.50 |
| http | 300 | 4.60 | 141.10 | 149.59 |
| idle | 15 | 0.00 | 65.58 | 66.44 |
| lifecycle | 70 | 20.10 | 76.17 | 90.41 |
