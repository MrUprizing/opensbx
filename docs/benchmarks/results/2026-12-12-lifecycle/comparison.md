# OpenSBX changes

Positive latency and memory deltas are slower or larger. Thresholds are advisory.

## container: `1757fdc40a99adac0e41b802655403b18d570f3b` → `7667056f36000670bd29f984413d93f05e50f722`

| Metric | Before | After | Change | Signal |
|---|---:|---:|---:|---|
| `exec/acceptance p50 ms` | 136.311 | 116.368 | -14.6% | — |
| `exec/acceptance p95 ms` | 200.767 | 171.448 | -14.6% | — |
| `exec/completion p50 ms` | 340.333 | 318.897 | -6.3% | — |
| `exec/completion p95 ms` | 403.550 | 373.435 | -7.5% | — |
| `exec/node_version p50 ms` | 72.242 | 74.906 | +3.7% | — |
| `exec/node_version p95 ms` | 88.687 | 88.343 | -0.4% | — |
| `exec/true p50 ms` | 70.758 | 71.541 | +1.1% | — |
| `exec/true p95 ms` | 87.346 | 87.321 | -0.0% | — |
| `http/command_history p50 ms` | 2.230 | 2.133 | -4.4% | — |
| `http/command_history p95 ms` | 3.239 | 2.602 | -19.7% | — |
| `http/health p50 ms` | 35.054 | 34.464 | -1.7% | — |
| `http/health p95 ms` | 101.637 | 99.366 | -2.2% | — |
| `http/proxy_app p50 ms` | 28.712 | 27.885 | -2.9% | — |
| `http/proxy_app p95 ms` | 34.382 | 30.886 | -10.2% | — |
| `http/sandbox_inspect p50 ms` | 20.234 | 20.942 | +3.5% | — |
| `http/sandbox_inspect p95 ms` | 24.294 | 22.824 | -6.1% | — |
| `http/sandbox_list p50 ms` | 19.657 | 20.364 | +3.6% | — |
| `http/sandbox_list p95 ms` | 23.306 | 21.987 | -5.7% | — |
| `lifecycle/create p50 ms` | 774.671 | 718.247 | -7.3% | — |
| `lifecycle/create p95 ms` | 855.748 | 779.951 | -8.9% | — |
| `lifecycle/delete p50 ms` | 82.748 | 82.787 | +0.0% | — |
| `lifecycle/delete p95 ms` | 90.906 | 88.254 | -2.9% | — |
| `lifecycle/first_materialization p50 ms` | 1451.322 | 1460.901 | +0.7% | — |
| `lifecycle/renew p50 ms` | 22.008 | 21.978 | -0.1% | — |
| `lifecycle/renew p95 ms` | 24.966 | 23.405 | -6.3% | — |
| `lifecycle/restart p50 ms` | 537.694 | 549.452 | +2.2% | — |
| `lifecycle/restart p95 ms` | 651.033 | 610.110 | -6.3% | — |
| `lifecycle/start p50 ms` | 472.582 | 484.333 | +2.5% | — |
| `lifecycle/start p95 ms` | 532.740 | 531.929 | -0.2% | — |
| `lifecycle/stop p50 ms` | 81.479 | 80.968 | -0.6% | — |
| `lifecycle/stop p95 ms` | 89.703 | 84.814 | -5.4% | — |
| `logs/first_data p50 ms` | 26.730 | 26.284 | -1.7% | — |
| `logs/first_data p95 ms` | 52.544 | 26.540 | -49.5% | — |
| `run/first_result p50 ms` | 856.119 | 789.182 | -7.8% | — |
| `run/first_result p95 ms` | 929.651 | 871.072 | -6.3% | — |
| `run/total p50 ms` | 951.054 | 885.503 | -6.9% | — |
| `run/total p95 ms` | 4081.864 | 971.427 | -76.2% | — |
| `after_delete RSS p50 MiB` | 67.906 | 66.578 | -2.0% | — |
| `commands RSS p50 MiB` | 64.688 | 63.562 | -1.7% | — |
| `http RSS p50 MiB` | 67.258 | 65.891 | -2.0% | — |
| `idle RSS p50 MiB` | 64.969 | 65.797 | +1.3% | — |
| `lifecycle RSS p50 MiB` | 71.172 | 62.305 | -12.5% | — |
| `HTTP requests/s` | 20.000 | 20.000 | +0.0% | — |

## docker: `1757fdc40a99adac0e41b802655403b18d570f3b` → `7667056f36000670bd29f984413d93f05e50f722`

| Metric | Before | After | Change | Signal |
|---|---:|---:|---:|---|
| `exec/acceptance p50 ms` | 32.753 | 32.664 | -0.3% | — |
| `exec/acceptance p95 ms` | 37.845 | 36.864 | -2.6% | — |
| `exec/completion p50 ms` | 235.033 | 234.841 | -0.1% | — |
| `exec/completion p95 ms` | 244.969 | 238.770 | -2.5% | — |
| `exec/node_version p50 ms` | 17.722 | 16.575 | -6.5% | — |
| `exec/node_version p95 ms` | 29.996 | 31.285 | +4.3% | — |
| `exec/true p50 ms` | 25.904 | 21.556 | -16.8% | — |
| `exec/true p95 ms` | 39.434 | 35.546 | -9.9% | — |
| `http/command_history p50 ms` | 7.416 | 8.267 | +11.5% | warning |
| `http/command_history p95 ms` | 9.809 | 10.330 | +5.3% | — |
| `http/health p50 ms` | 3.135 | 3.523 | +12.4% | warning |
| `http/health p95 ms` | 4.355 | 4.441 | +2.0% | — |
| `http/proxy_app p50 ms` | 6.648 | 7.427 | +11.7% | warning |
| `http/proxy_app p95 ms` | 8.898 | 8.603 | -3.3% | — |
| `http/sandbox_inspect p50 ms` | 4.179 | 4.214 | +0.8% | — |
| `http/sandbox_inspect p95 ms` | 6.076 | 6.052 | -0.4% | — |
| `http/sandbox_list p50 ms` | 17.589 | 17.959 | +2.1% | — |
| `http/sandbox_list p95 ms` | 23.190 | 23.813 | +2.7% | — |
| `lifecycle/create p50 ms` | 370.742 | 357.043 | -3.7% | — |
| `lifecycle/create p95 ms` | 439.600 | 421.098 | -4.2% | — |
| `lifecycle/delete p50 ms` | 36.758 | 36.022 | -2.0% | — |
| `lifecycle/delete p95 ms` | 45.952 | 43.569 | -5.2% | — |
| `lifecycle/first_materialization p50 ms` | 2138.876 | 2101.285 | -1.8% | — |
| `lifecycle/renew p50 ms` | 2.260 | 2.098 | -7.1% | — |
| `lifecycle/renew p95 ms` | 4.670 | 3.709 | -20.6% | — |
| `lifecycle/restart p50 ms` | 75.180 | 76.372 | +1.6% | — |
| `lifecycle/restart p95 ms` | 91.904 | 90.077 | -2.0% | — |
| `lifecycle/start p50 ms` | 40.928 | 38.581 | -5.7% | — |
| `lifecycle/start p95 ms` | 59.542 | 59.196 | -0.6% | — |
| `lifecycle/stop p50 ms` | 32.384 | 31.981 | -1.2% | — |
| `lifecycle/stop p95 ms` | 42.452 | 41.424 | -2.4% | — |
| `logs/first_data p50 ms` | 29.509 | 28.380 | -3.8% | — |
| `logs/first_data p95 ms` | 33.599 | 31.602 | -5.9% | — |
| `run/first_result p50 ms` | 383.905 | 371.540 | -3.2% | — |
| `run/first_result p95 ms` | 449.352 | 397.796 | -11.5% | — |
| `run/total p50 ms` | 421.548 | 411.948 | -2.3% | — |
| `run/total p95 ms` | 492.462 | 439.003 | -10.9% | — |
| `after_delete RSS p50 MiB` | 143.984 | 142.891 | -0.8% | — |
| `commands RSS p50 MiB` | 92.281 | 95.016 | +3.0% | — |
| `http RSS p50 MiB` | 141.102 | 130.805 | -7.3% | — |
| `idle RSS p50 MiB` | 65.578 | 65.547 | -0.0% | — |
| `lifecycle RSS p50 MiB` | 76.172 | 74.234 | -2.5% | — |
| `HTTP requests/s` | 20.000 | 20.000 | +0.0% | — |
