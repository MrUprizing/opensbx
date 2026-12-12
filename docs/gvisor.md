# gVisor isolation with Docker

Use `--isolation gvisor` on the **daemon** to require Docker's `runsc`
runtime for every sandbox. [gVisor](https://gvisor.dev/docs/architecture_guide/intro/)
implements a Linux-compatible application kernel in userspace, reducing the
guest's direct exposure to the host kernel. It can change syscall behavior
and add overhead, especially for filesystem and networking workloads. Test
your images and workloads before switching.

## Check and start

Use a local Linux Docker engine whose administrator has already
[registered gVisor with Docker](https://gvisor.dev/docs/user_guide/quick_start/docker/)
under the exact name `runsc`. The runtime must be available to the **engine**;
a binary on the client machine is insufficient. OpenSBX does not install
software, modify Docker configuration or start Docker.

```sh
docker info --format 'default={{.DefaultRuntime}} runtimes={{json .Runtimes}}'
opensbx doctor --runtime docker
opensbx start --runtime docker --isolation gvisor
opensbx doctor --runtime docker --json
```

For foreground operation use `opensbx --runtime docker --isolation gvisor`.
`--runtime container` rejects gVisor. There is no per-request runtime override.
Isolation is independent of the [security profile](security.md): `compatible`
still requires `runsc`, and `--minimum-profile restricted` additionally
requires all restricted controls. gVisor alone does not disable networking.

**Copy out files before stopping or restarting.** The default
[gVisor overlay](https://gvisor.dev/docs/user_guide/filesystem/) can discard
guest writes when the sandbox stops. OpenSBX disables filesystem snapshots,
cloning, restoration and writable-layer quotas in this mode. A Docker backing
store alone cannot establish the persistence or size of that overlay.
The PID limit applies to the host cgroup, including runtime tasks. The guest's
virtual `pids.max` can read `max` even when the host enforces the limit.
Exhaustion can stop the whole sandbox.

| Daemon option | Docker configuration | Result |
| --- | --- | --- |
| Omitted or `default` | Default is not `runsc`, even if `runsc` is registered | `default`; Docker chooses its normal runtime |
| Omitted or `default` | Default is registered `runsc` | `gvisor`; OpenSBX pins `runsc` |
| `gvisor` | `runsc` registered | `gvisor`; OpenSBX pins `runsc` |
| Explicit or implicit gVisor | `runsc` absent from the registry | Startup fails |

`doctor` reports Docker registration and its default under `docker-runsc`.
Only the running daemon's `server-isolation` check reports the OpenSBX
selection. With the daemon offline, registration alone cannot establish that
selection. `GET /v1/capabilities` (with the usual Bearer token if configured)
reports `runtime: "docker"`, `isolation: "gvisor"` or `"default"`, and the
minimum `profile` separately. Docker filesystem snapshots are advertised
only for `default` with Docker reporting `runc` or `io.containerd.runc.v2`.

## Verification and recovery

Registration is a prerequisite, not proof that `runsc` can execute a guest.
OpenSBX sets `HostConfig.Runtime` to `runsc` and inspects it before and
after starting a new sandbox, starting a stopped sandbox or restarting one.
An unconfirmed create is rolled back. Recovery checks the stored selection
and native runtime, including for stopped guests; it reconciles interrupted
starts without replaying them. OpenSBX never retries with a weaker runtime.
These checks trust the local Docker daemon and the administrator's runtime
mapping; they are not binary attestation.

The execution database stores the isolation selection separately from the
backend and profile. Legacy rows without a selection count as `default`.
Startup refuses incompatible rows in either direction. To switch, use the
original configuration to remove unwanted sandboxes first, or stop that
daemon and start with a separate `--data-dir`. Stopping a sandbox alone
keeps its row. A separate data directory has its own image catalog.

To exercise the real adapter, prepare `alpine:latest` in the local Docker
image cache, then run:

```sh
go test -tags=integration ./internal/docker -run '^TestIntegrationGVisorLifecycle$' -count=1 -v
```

The test skips when `runsc` is not registered. It checks the runtime and
reads a guest file across create, stop/start, restart and recovery.

## Alternatives evaluated

| Option | Boundary and prerequisites | Fit for OpenSBX |
| --- | --- | --- |
| [gVisor](https://gvisor.dev/) | Userspace application kernel; Docker runtime registration | Reuses Docker image handling, lifecycle, exec, networking and inspection. Selected for this integration. |
| [Kata Containers](https://katacontainers.io/) | Lightweight VMs with a guest Linux kernel; compatible hypervisor, hardware virtualization and guest assets | Worth considering when a separate guest kernel is required. Would need runtime-specific validation of VM configuration, resource limits, mounts, exec and recovery before advertising support. |
| [Firecracker](https://github.com/firecracker-microvm/firecracker) | Linux KVM microVMs with a guest kernel and root filesystem | A direct backend would need image-to-rootfs preparation, guest communication, networking, VM supervision and cleanup. It is not a drop-in `runsc` replacement. |

Kata and Firecracker are design alternatives, not selectable OpenSBX
isolation modes. No comparative performance measurements are implied.
