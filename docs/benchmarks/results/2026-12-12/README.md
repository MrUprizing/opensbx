# OpenSBX benchmark results

Warm-cache measurements unless noted. Time in milliseconds. Percentiles pool individual samples, not run averages. p95 requires 20 observations; p99 requires 1,000. HTTP latency includes failed attempts. See the methodology for scope and limitations.

## Apple Container 1.7.1 (build: release, commit: a15b460)

Apple M5 · darwin 27.2.1/arm64 · 10 logical CPUs · 24.0 GiB RAM · go1.26.12

- Revision `c476fab3700ac7647e2d46e80c739e018142ac34` (local changes), binary SHA-256 `6e2448c79c3ac3892266d7b703397080c3b83b83cf2829a2bfd8eb91f05812bb`.
- `node:25-alpine` · `sha256:818761312e481165909adaaec0a09e23076e2fed626000c8e286f1d9470e4551`.
- `standard`: runs: 5 · iterations per run: 20 · warm-ups: 3 · 1 CPU / 1024 MiB per sandbox.
- Mixed HTTP: 20 requests/s for 1m0s per run, 6000 offered, 6000 completed (20.00/s), 0 dropped, 0 failed (0.00%), 0 timeouts included in failures.

![Latency and resource measurements](container.svg)

| Operation | n | Min | Mean | p50 | p95 | p99 | Max | Std dev |
|---|---:|---:|---:|---:|---:|---:|---:|---:|
| `exec/acceptance` | 100 | 78.704 | 119.915 | 112.530 | 190.380 | — | 223.108 | 28.856 |
| `exec/completion` | 100 | 281.770 | 322.206 | 314.793 | 392.598 | — | 425.409 | 28.878 |
| `exec/node_version` | 100 | 57.977 | 76.321 | 75.458 | 87.045 | — | 92.755 | 6.403 |
| `exec/true` | 100 | 60.811 | 74.045 | 72.673 | 84.936 | — | 98.218 | 6.311 |
| `http/command_history` | 1200 | 1.209 | 2.222 | 2.157 | 2.855 | 3.532 | 4.432 | 0.332 |
| `http/health` | 1200 | 21.873 | 36.821 | 34.588 | 42.196 | 102.418 | 109.880 | 12.027 |
| `http/load` | 5 | 60001.421 | 60001.469 | 60001.478 | — | — | 60001.510 | 0.029 |
| `http/proxy_app` | 1200 | 14.152 | 28.662 | 28.300 | 32.590 | 35.506 | 108.929 | 4.192 |
| `http/sandbox_inspect` | 1200 | 11.798 | 20.949 | 20.647 | 23.740 | 26.730 | 131.657 | 5.157 |
| `http/sandbox_list` | 1200 | 11.698 | 20.330 | 20.256 | 22.615 | 25.024 | 36.070 | 1.580 |
| `lifecycle/create` | 100 | 1974.371 | 2052.557 | 2044.850 | 2125.224 | — | 2200.088 | 40.155 |
| `lifecycle/delete` | 100 | 63.743 | 83.583 | 83.497 | 88.052 | — | 98.253 | 4.082 |
| `lifecycle/first_materialization` | 5 | 2530.096 | 2629.756 | 2636.549 | — | — | 2720.407 | 73.904 |
| `lifecycle/renew` | 100 | 16.390 | 22.022 | 21.707 | 24.521 | — | 32.026 | 1.899 |
| `lifecycle/restart` | 100 | 5579.785 | 5978.649 | 5873.212 | 6103.552 | — | 9136.020 | 698.138 |
| `lifecycle/start` | 100 | 455.429 | 501.296 | 492.173 | 555.426 | — | 591.745 | 26.767 |
| `lifecycle/stop` | 100 | 5117.717 | 5365.281 | 5361.836 | 5448.308 | — | 8273.517 | 308.759 |
| `logs/first_data` | 100 | 25.787 | 28.311 | 26.299 | 51.471 | — | 52.191 | 6.888 |
| `run/first_result` | 100 | 2069.296 | 2136.796 | 2130.933 | 2207.358 | — | 2247.010 | 36.606 |
| `run/total` | 100 | 2158.733 | 2357.454 | 2225.216 | 2337.792 | — | 5494.158 | 628.190 |

### Daemon only

One-second `ps` samples; excludes the runtime and guests. Unavailable phases are omitted. Peak is the largest observed sample.

| Phase | n | Median CPU % | Median RSS MiB | Peak RSS MiB |
|---|---:|---:|---:|---:|
| after_delete | 15 | 0.00 | 66.72 | 79.14 |
| commands | 285 | 38.10 | 64.86 | 77.70 |
| http | 300 | 5.30 | 66.48 | 79.14 |
| idle | 15 | 0.00 | 65.16 | 66.19 |
| lifecycle | 1415 | 0.00 | 69.72 | 75.81 |

## Docker 29.10.1

Apple M5 · darwin 27.2.1/arm64 · 10 logical CPUs · 24.0 GiB RAM · go1.26.12

- Revision `c476fab3700ac7647e2d46e80c739e018142ac34` (local changes), binary SHA-256 `6e2448c79c3ac3892266d7b703397080c3b83b83cf2829a2bfd8eb91f05812bb`.
- `node:25-alpine` · `sha256:818761312e481165909adaaec0a09e23076e2fed626000c8e286f1d9470e4551`.
- Runtime capacity: 2 vCPUs, 4107341824 bytes.
- `standard`: runs: 5 · iterations per run: 20 · warm-ups: 3 · 1 CPU / 1024 MiB per sandbox.
- Mixed HTTP: 20 requests/s for 1m0s per run, 6000 offered, 6000 completed (20.00/s), 0 dropped, 0 failed (0.00%), 0 timeouts included in failures.

![Latency and resource measurements](docker.svg)

| Operation | n | Min | Mean | p50 | p95 | p99 | Max | Std dev |
|---|---:|---:|---:|---:|---:|---:|---:|---:|
| `exec/acceptance` | 100 | 14.600 | 31.708 | 31.857 | 39.487 | — | 59.538 | 5.979 |
| `exec/completion` | 100 | 216.854 | 233.552 | 233.585 | 241.088 | — | 260.408 | 5.886 |
| `exec/node_version` | 100 | 14.593 | 16.955 | 16.403 | 20.037 | — | 29.764 | 2.343 |
| `exec/true` | 100 | 13.020 | 23.789 | 20.131 | 36.355 | — | 44.555 | 8.288 |
| `http/command_history` | 1200 | 4.152 | 7.829 | 7.858 | 9.777 | 10.948 | 14.609 | 1.227 |
| `http/health` | 1200 | 0.794 | 3.218 | 3.171 | 4.260 | 5.319 | 11.260 | 0.803 |
| `http/load` | 5 | 60000.944 | 60001.889 | 60001.862 | — | — | 60002.980 | 0.647 |
| `http/proxy_app` | 1200 | 2.227 | 6.805 | 6.764 | 8.550 | 10.207 | 14.131 | 1.148 |
| `http/sandbox_inspect` | 1200 | 2.100 | 4.322 | 4.136 | 5.933 | 6.523 | 18.126 | 1.028 |
| `http/sandbox_list` | 1200 | 9.675 | 17.932 | 17.418 | 22.846 | 26.467 | 40.890 | 2.651 |
| `lifecycle/create` | 100 | 900.832 | 963.898 | 957.565 | 1035.357 | — | 1083.736 | 33.994 |
| `lifecycle/delete` | 100 | 30.850 | 40.576 | 39.191 | 49.182 | — | 75.499 | 6.645 |
| `lifecycle/first_materialization` | 5 | 1999.168 | 2898.183 | 3061.582 | — | — | 3304.144 | 459.243 |
| `lifecycle/renew` | 100 | 1.612 | 2.582 | 2.208 | 4.470 | — | 6.698 | 0.952 |
| `lifecycle/restart` | 100 | 3095.048 | 3113.552 | 3112.906 | 3129.299 | — | 3142.301 | 10.036 |
| `lifecycle/start` | 100 | 36.660 | 43.879 | 43.372 | 51.064 | — | 58.744 | 4.124 |
| `lifecycle/stop` | 100 | 3049.003 | 3068.085 | 3068.050 | 3080.137 | — | 3087.185 | 6.923 |
| `logs/first_data` | 100 | 21.613 | 28.547 | 28.095 | 33.394 | — | 43.137 | 3.016 |
| `run/first_result` | 100 | 932.229 | 991.400 | 988.863 | 1060.831 | — | 1139.394 | 33.245 |
| `run/total` | 100 | 967.963 | 1032.315 | 1028.331 | 1100.343 | — | 1182.914 | 34.243 |

### Daemon only

One-second `ps` samples; excludes the runtime and guests. Unavailable phases are omitted. Peak is the largest observed sample.

| Phase | n | Median CPU % | Median RSS MiB | Peak RSS MiB |
|---|---:|---:|---:|---:|
| after_delete | 15 | 0.00 | 144.75 | 158.39 |
| commands | 133 | 62.60 | 101.59 | 103.39 |
| http | 300 | 4.70 | 137.04 | 158.36 |
| idle | 15 | 0.00 | 66.09 | 66.59 |
| lifecycle | 743 | 0.00 | 98.42 | 101.31 |
