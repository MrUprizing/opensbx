# OpenSBX changes

Positive latency and memory deltas are slower or larger. Thresholds are advisory.

## container: `c476fab3700ac7647e2d46e80c739e018142ac34` → `1757fdc40a99adac0e41b802655403b18d570f3b`

| Metric | Before | After | Change | Signal |
|---|---:|---:|---:|---|
| `exec/acceptance p50 ms` | 112.530 | 136.311 | +21.1% | warning |
| `exec/acceptance p95 ms` | 190.380 | 200.767 | +5.5% | — |
| `exec/completion p50 ms` | 314.793 | 340.333 | +8.1% | — |
| `exec/completion p95 ms` | 392.598 | 403.550 | +2.8% | — |
| `exec/node_version p50 ms` | 75.458 | 72.242 | -4.3% | — |
| `exec/node_version p95 ms` | 87.045 | 88.687 | +1.9% | — |
| `exec/true p50 ms` | 72.673 | 70.758 | -2.6% | — |
| `exec/true p95 ms` | 84.936 | 87.346 | +2.8% | — |
| `http/command_history p50 ms` | 2.157 | 2.230 | +3.4% | — |
| `http/command_history p95 ms` | 2.855 | 3.239 | +13.5% | warning |
| `http/health p50 ms` | 34.588 | 35.054 | +1.3% | — |
| `http/health p95 ms` | 42.196 | 101.637 | +140.9% | critical |
| `http/proxy_app p50 ms` | 28.300 | 28.712 | +1.5% | — |
| `http/proxy_app p95 ms` | 32.590 | 34.382 | +5.5% | — |
| `http/sandbox_inspect p50 ms` | 20.647 | 20.234 | -2.0% | — |
| `http/sandbox_inspect p95 ms` | 23.740 | 24.294 | +2.3% | — |
| `http/sandbox_list p50 ms` | 20.256 | 19.657 | -3.0% | — |
| `http/sandbox_list p95 ms` | 22.615 | 23.306 | +3.1% | — |
| `lifecycle/create p50 ms` | 2044.850 | 774.671 | -62.1% | — |
| `lifecycle/create p95 ms` | 2125.224 | 855.748 | -59.7% | — |
| `lifecycle/delete p50 ms` | 83.497 | 82.748 | -0.9% | — |
| `lifecycle/delete p95 ms` | 88.052 | 90.906 | +3.2% | — |
| `lifecycle/first_materialization p50 ms` | 2636.549 | 1451.322 | -45.0% | — |
| `lifecycle/renew p50 ms` | 21.707 | 22.008 | +1.4% | — |
| `lifecycle/renew p95 ms` | 24.521 | 24.966 | +1.8% | — |
| `lifecycle/restart p50 ms` | 5873.212 | 537.694 | -90.8% | — |
| `lifecycle/restart p95 ms` | 6103.552 | 651.033 | -89.3% | — |
| `lifecycle/start p50 ms` | 492.173 | 472.582 | -4.0% | — |
| `lifecycle/start p95 ms` | 555.426 | 532.740 | -4.1% | — |
| `lifecycle/stop p50 ms` | 5361.836 | 81.479 | -98.5% | — |
| `lifecycle/stop p95 ms` | 5448.308 | 89.703 | -98.4% | — |
| `logs/first_data p50 ms` | 26.299 | 26.730 | +1.6% | — |
| `logs/first_data p95 ms` | 51.471 | 52.544 | +2.1% | — |
| `run/first_result p50 ms` | 2130.933 | 856.119 | -59.8% | — |
| `run/first_result p95 ms` | 2207.358 | 929.651 | -57.9% | — |
| `run/total p50 ms` | 2225.216 | 951.054 | -57.3% | — |
| `run/total p95 ms` | 2337.792 | 4081.864 | +74.6% | critical |
| `after_delete RSS p50 MiB` | 66.719 | 67.906 | +1.8% | — |
| `commands RSS p50 MiB` | 64.859 | 64.688 | -0.3% | — |
| `http RSS p50 MiB` | 66.477 | 67.258 | +1.2% | — |
| `idle RSS p50 MiB` | 65.156 | 64.969 | -0.3% | — |
| `lifecycle RSS p50 MiB` | 69.719 | 71.172 | +2.1% | — |
| `HTTP requests/s` | 20.000 | 20.000 | +0.0% | — |

## docker: `c476fab3700ac7647e2d46e80c739e018142ac34` → `1757fdc40a99adac0e41b802655403b18d570f3b`

| Metric | Before | After | Change | Signal |
|---|---:|---:|---:|---|
| `exec/acceptance p50 ms` | 31.857 | 32.753 | +2.8% | — |
| `exec/acceptance p95 ms` | 39.487 | 37.845 | -4.2% | — |
| `exec/completion p50 ms` | 233.585 | 235.033 | +0.6% | — |
| `exec/completion p95 ms` | 241.088 | 244.969 | +1.6% | — |
| `exec/node_version p50 ms` | 16.403 | 17.722 | +8.0% | — |
| `exec/node_version p95 ms` | 20.037 | 29.996 | +49.7% | critical |
| `exec/true p50 ms` | 20.131 | 25.904 | +28.7% | critical |
| `exec/true p95 ms` | 36.355 | 39.434 | +8.5% | — |
| `http/command_history p50 ms` | 7.858 | 7.416 | -5.6% | — |
| `http/command_history p95 ms` | 9.777 | 9.809 | +0.3% | — |
| `http/health p50 ms` | 3.171 | 3.135 | -1.2% | — |
| `http/health p95 ms` | 4.260 | 4.355 | +2.2% | — |
| `http/proxy_app p50 ms` | 6.764 | 6.648 | -1.7% | — |
| `http/proxy_app p95 ms` | 8.550 | 8.898 | +4.1% | — |
| `http/sandbox_inspect p50 ms` | 4.136 | 4.179 | +1.0% | — |
| `http/sandbox_inspect p95 ms` | 5.933 | 6.076 | +2.4% | — |
| `http/sandbox_list p50 ms` | 17.418 | 17.589 | +1.0% | — |
| `http/sandbox_list p95 ms` | 22.846 | 23.190 | +1.5% | — |
| `lifecycle/create p50 ms` | 957.565 | 370.742 | -61.3% | — |
| `lifecycle/create p95 ms` | 1035.357 | 439.600 | -57.5% | — |
| `lifecycle/delete p50 ms` | 39.191 | 36.758 | -6.2% | — |
| `lifecycle/delete p95 ms` | 49.182 | 45.952 | -6.6% | — |
| `lifecycle/first_materialization p50 ms` | 3061.582 | 2138.876 | -30.1% | — |
| `lifecycle/renew p50 ms` | 2.208 | 2.260 | +2.3% | — |
| `lifecycle/renew p95 ms` | 4.470 | 4.670 | +4.5% | — |
| `lifecycle/restart p50 ms` | 3112.906 | 75.180 | -97.6% | — |
| `lifecycle/restart p95 ms` | 3129.299 | 91.904 | -97.1% | — |
| `lifecycle/start p50 ms` | 43.372 | 40.928 | -5.6% | — |
| `lifecycle/start p95 ms` | 51.064 | 59.542 | +16.6% | warning |
| `lifecycle/stop p50 ms` | 3068.050 | 32.384 | -98.9% | — |
| `lifecycle/stop p95 ms` | 3080.137 | 42.452 | -98.6% | — |
| `logs/first_data p50 ms` | 28.095 | 29.509 | +5.0% | — |
| `logs/first_data p95 ms` | 33.394 | 33.599 | +0.6% | — |
| `run/first_result p50 ms` | 988.863 | 383.905 | -61.2% | — |
| `run/first_result p95 ms` | 1060.831 | 449.352 | -57.6% | — |
| `run/total p50 ms` | 1028.331 | 421.548 | -59.0% | — |
| `run/total p95 ms` | 1100.343 | 492.462 | -55.2% | — |
| `after_delete RSS p50 MiB` | 144.750 | 143.984 | -0.5% | — |
| `commands RSS p50 MiB` | 101.594 | 92.281 | -9.2% | — |
| `http RSS p50 MiB` | 137.039 | 141.102 | +3.0% | — |
| `idle RSS p50 MiB` | 66.094 | 65.578 | -0.8% | — |
| `lifecycle RSS p50 MiB` | 98.422 | 76.172 | -22.6% | — |
| `HTTP requests/s` | 20.000 | 20.000 | +0.0% | — |
