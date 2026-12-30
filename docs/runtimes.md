# Runtimes

OpenSBX uses one local runtime per server process. The REST API and MCP interface
are the same across backends.

| Runtime | Supported host | Requirements and notes |
| --- | --- | --- |
| Docker | Linux, macOS, Windows | Local Docker daemon already running; default backend |
| Apple container | Apple Silicon, macOS 26+ | Matching `container` CLI and service versions: 1.7.1 or 1.4.1; `linux/arm64` images only |
| [Firecracker](firecracker.md) | Linux amd64 or arm64 | KVM, cgroup v2 and the matching OpenSBX Firecracker kit; native-architecture Linux images |

Select the backend when starting the server (it runs in the background):

```sh
opensbx start --runtime docker
opensbx start --runtime container
opensbx start --runtime firecracker
opensbx stop
```

## Apple container setup

Install Apple's signed `container` CLI from [GitHub Releases](https://github.com/apple/container/releases)
or follow the [official repository](https://github.com/apple/container). OpenSBX
does not install the CLI or start its service. Ensure `container` is on the
launching process's `PATH`, then start the service for the same macOS user:

```sh
container system start
container system status --format json
opensbx doctor --runtime container
```

The configured kernel and trusted vminit image must be available locally before
creating sandboxes. Check `container system property list` for the configured
`vminit.image`. Prepare that image explicitly if missing. The default for 1.7.1
is `0.54.0`; for 1.4.1 use `0.45.0` instead:

```sh
container image pull --platform linux/arm64 --progress plain \
  ghcr.io/apple/containerization/vminit:0.54.0
```

Kernel setup is done using the Apple runtime's `container system kernel` workflow.
OpenSBX does not download either runtime prerequisite during sandbox creation.
Keep the native image cache intact during creation: 1.7.1 can query a registry
for platform metadata if the local index disappears after OpenSBX checks it.

Published ports may require macOS **Local Network** permission for
`container-runtime-linux`. If a loopback connection resets, check
`container system logs --last 2m` for `backend - connect failed` and
`No route to host` ([Apple Container issue #2067](https://github.com/apple/container/issues/2067#issuecomment-5174583878)).

## Runtime differences

- [Managed volumes and immutable versions](volumes.md) work with Docker
  `runc`, Apple Container 1.7.1 and Firecracker. Apple and Firecracker support
  explicit volume quotas. Docker rejects `--size`. Apple Container 1.4.1 and
  Docker with gVisor report volumes as unavailable.
- Docker with `runc`, Firecracker and Apple Container support [filesystem snapshots and
  clones](snapshots.md) of stopped sandboxes. With [gVisor](gvisor.md), copy
  out changes while the sandbox is running: stopping can discard them.
- Apple requires managed `linux/arm64` images and supports whole CPUs from 1 to 4;
  fractional CPU limits and pause/resume are not available there.
- Firecracker supports 1–4 whole CPUs, 128–8192 MiB RAM, pause/resume and
  exact-size prewarming. An initramfs agent runs commands on demand.
- Docker supports fractional CPUs. The `restricted` profile requires Firecracker or Docker
  with PID limits. Writable-layer quotas require `overlay2` on XFS with project
  quotas and are disabled for gVisor. Apple Container can combine `--network none`, `--read-only` and
  `--drop-all-capabilities` but rejects the full `restricted` profile.
  See the [security matrix](security.md#runtime-support).
- Apple guest images need `/bin/sh`, Linux `/proc`, `sleep`, and basic file
  utilities for command and filesystem operations.
- New Apple sandboxes keep `/bin/sh` as PID 1, waiting for `sleep` and handling
  `TERM` and `INT`. The idle shell gets a terminal to avoid shutdown delays.
  Commands still use separate stdout and stderr unless you request a terminal.
  On Docker, OpenSBX requests the engine's init process to
  forward signals and reap children, except with gVisor or a configured PID
  limit (including `restricted`), where it leaves the engine setting alone.
  The helper can add one process. Existing sandboxes keep their original
  startup command and native stop grace period.
- App ports are published on loopback. Sandbox URLs route app traffic; they do not
  expose the management API through the sandbox host.
- OpenSBX does not automatically adopt images from a runtime's native cache.
  Prepare images with `opensbx image pull` or import an OCI archive.

Containers provide isolation but are not a complete security boundary against all
hostile workloads. Keep the host OS and selected runtime up to date.

## Registry failure diagnostics

A failed image pull emits one `registry_pull_failed` log event with only
`category`, `stage`, and `status` fields. No debug environment variable is needed.
Categories are `upstream_status`, `authentication`, `dns`, `timeout`, `read`,
`policy`, or `unknown`. Stages are `registry-ping`, `auth`, `manifest`, `blob`,
`transport`, or `unknown`. Status is the actual HTTP response code when available,
including `200` when a successful response body fails to read; `0` means no
response status is available. Local non-registry pull failures have unknown
metadata. These fields do not identify a host, image reference, URL, or credential.

Registry errors retain the public message
`registry request failed or was rejected by local URL policy`; context cancellation
and deadline errors retain their context semantics. Internal Go callers can use
`errors.As` with an interface declaring
`RegistryDiagnostic() (category string, stage string, status int)`. Sanitized
errors do not unwrap upstream causes. Classification uses typed failures and
controlled request stages, never upstream error-message substrings. A diagnostic
is evidence about the failed operation, not proof of an external outage.
