# Firecracker on Linux

`opensbx start --runtime firecracker` runs a jailed microVM per sandbox.
The daemon uses KVM directly through Firecracker, without Docker, containerd
or a Kubernetes control plane. Use a dedicated, single-operator Linux host.
Docker remains the default.

## Prepare the host

Use Linux amd64 or arm64 with hardware virtualization exposed through
`/dev/kvm`, cgroup v2 (`cpu`, `memory` and `cgroup.kill`), `/dev/net/tun`,
network namespaces, bridge conntrack, a local filesystem with POSIX ACLs
and **Landlock ABI 3 or newer** enabled on the host (Linux 6.2+ or a
backport). This requirement applies to the host, not the bundled guest kernel.
Inside a VM the outer hypervisor must expose nested virtualization. The
guest image must match the host architecture. Reserve UIDs and GIDs
1000000000–1268435455 for the jailer. Each live jail reserves one unique ID.

On Ubuntu 24.04 install the host utilities:

```sh
sudo apt-get update
sudo apt-get install -y busybox-static cpio acl curl iproute2 nftables \
  slirp4netns util-linux e2fsprogs
sudo usermod -aG kvm "$USER"
```

Start a new login session after changing groups. The operator needs direct
read/write access to `/dev/kvm` for offline disk conversion. Check with
`test -r /dev/kvm && test -w /dev/kvm`. The converter has no network, API
socket or attached host directory. It runs trusted GNU tar and BusyBox in
a separate, short-lived VM with only disposable block devices. The converter
runs without `sudo`. Before executing Firecracker it sets `no_new_privs`
and applies a Landlock file allowlist for the VMM binary, `/dev/kvm`, kernel,
converter initramfs, generated configuration and three conversion files.
The input archive is read-only. A separate seccomp filter blocks socket
creation, connections and io_uring in the host converter process. A failed
restriction aborts conversion.

Install the regular OpenSBX CLI. Download `opensbx-firecracker_VERSION_linux_ARCH.tar.gz`
for the **same version** from [Releases](https://github.com/MrUprizing/opensbx/releases),
compare its SHA-256 with `checksums.txt`, and unpack it into a clean directory.
Run this command in that directory, or from the matching source checkout
with the Go toolchain from `go.mod`:

```sh
bash scripts/setup-firecracker.sh
```

The script verifies the architecture-specific SHA-256 hashes of the
Firecracker and Jailer v1.18.0 release and Linux 6.1.155 kernel. It packs
the static OpenSBX guest agent and the distribution's static BusyBox into
an initramfs. It installs root-owned assets in
`/usr/local/lib/opensbx/firecracker/` and reserves `/srv/opensbx/` for jails.
Stop the daemon and its VMs before replacing these assets. Upgrade the CLI
and kit together: the launcher protocol has changed. The kit files and
parent directories must be root-owned, without symlinks or write access
for group or others. The helper also checks the jail directory hierarchy.

Run the HTTP daemon as the ordinary operator. It needs non-interactive
`sudo` access to the fixed, root-owned helper. For a dedicated host, an
administrator can use `visudo` to grant just this executable to the
operator (replace `sbxoperator` with the local account):

```sudoers
sbxoperator ALL=(root) NOPASSWD: /usr/local/lib/opensbx/firecracker/host
```

The operator is trusted to allocate host resources. Keep the installation,
jail hierarchy and their parents under administrative control. The helper
is not setuid. The daemon passes the request, including the ownership
token, over a private Unix socket on standard input, not as command-line
arguments. The `sudo` policy must preserve that socket. The helper receives
the root disk descriptor and up to eight optional volume descriptors on
the same channel and validates the operator,
disk type, limits and native identity. It never accepts a path to a program,
kernel, initramfs or arbitrary host mount from the API.

For [managed volumes](volumes.md), use a local data directory with `O_TMPFILE`,
user extended attributes and POSIX ACLs. Each volume is a separate sparse
ext4 file. The daemon formats only new empty disks. When a stopped writer
leaves a journal to replay, the offline converter prepares the unpublished
version inside a VM. Each reader gets a private disk with a read-only jail
mount and a read-only guest filesystem. Budget space for those copies as well
as the persistent versions. Stopping a reader removes its private copy.
Rebuild both the launcher and guest kit before using mounts.

## Try it

```sh
opensbx doctor --runtime firecracker
opensbx image pull alpine:3.22
opensbx start --runtime firecracker
opensbx run alpine:3.22 --network none -- /bin/sh -c 'uname -m; echo ready'
opensbx run alpine:3.22 --profile restricted -- /bin/sh -c 'cat /sys/fs/cgroup/pids.max'
opensbx stop
```

The `none` sandbox has loopback only. The second command should print
`128`. The control channel uses vsock, so exec and file operations still
work with no NIC. Use `--minimum-profile restricted` at daemon startup
to require all [restricted controls](security.md#runtime-support).
`--isolation gvisor`, fractional CPUs and writable-layer
quotas are rejected. Choose 1–4 vCPUs and 128–8192 MiB RAM.

## Boot performance

On hosts where `/sys/kernel/mm/transparent_hugepage/enabled` selects
`[madvise]` or `[always]`, OpenSBX requests [transparent huge pages](https://github.com/firecracker-microvm/firecracker/blob/v1.18.0/docs/hugepages.md)
for the conversion VM and sandboxes with an even number of MiB. This is a
per-VM hint, with no reserved page pool or host policy change. Odd sizes
keep the exact requested RAM and use the default page policy. The benefit
can be especially large on nested KVM.

For fresh sandboxes the kernel boots from the trusted initramfs while
OpenSBX prepares the private disk. Firecracker starts with a separate
zero-capacity drive. The jail pins the staging inode, but its VMM gets
access only after the clone passes verification and is synced and published.
Verification, the jail mount and the ACL grant use the same open file.
For read-only guests the VMM gets read access only, and its disk bind mount
is also read-only. Stopping the sandbox revokes that access before UID reuse.
Once PID 1 is listening, OpenSBX [replaces the empty drive](https://github.com/firecracker-microvm/firecracker/blob/v1.18.0/docs/api_requests/patch-block.md)
before requesting any guest mounts. A failed replacement aborts creation.
Restarts boot directly from the existing private disk.

On reflink-capable filesystems such as XFS and Btrfs, keep the disk cache
and instances on the same filesystem to allow copy-on-write clones.
Otherwise OpenSBX copies the sparse disk. Both paths verify the private
copy. Reflinks save copying and disk space, but verifying a new inode
can still require reading its data.

The native disk cache uses a versioned proof. The first creation after
upgrading from the v2 development cache rebuilds the disk from the local
OCI catalog. Existing private disks are independent of this cache. To
compare cached creation with a ready reserve, run the [single-use reserve
benchmark](performance.md#single-use-reserve-comparison) with the matching
CLI and host kit.

## Lifecycle and isolation

- Images come from the shared, explicitly populated OCI catalog. The
  adapter verifies layers and the local cache, applies whiteouts and gives
  each sandbox a private ext4 clone. Both the cached disk and its clone
  are authenticated: four parallel SHA-256 streams cover the positions
  and contents of nonzero chunks, and an HMAC binds the ordered digests,
  disk size, configuration and image identity. The daemon never mounts the guest
  filesystem on the host. The boot agent uses the OCI environment, working
  directory and user but does not start the image entrypoint or CMD.
- Jailer creates a PID namespace and a cgroup at
  `/sys/fs/cgroup/opensbx/<native-id>` with a CPU quota and a memory
  ceiling of guest RAM plus 128 MiB for the VMM. The Firecracker API and
  vsock endpoints are local Unix sockets. A root-owned marker binds each
  jail to the operator, native ID and creation token.
- PID 1 runs the agent outside the workload PID namespace. It checks a
  pidfd and process start time before signaling. Workloads run without
  new privileges, with a restricted capability set and a seccomp filter
  blocking guest access to vsock and io_uring. The startup probe checks both
  restrictions on the workload thread before accepting commands. A configured PID limit
  counts workload threads, including command launch helpers. Very small
  limits can prevent the startup probe from succeeding.
- Default networking uses a per-VM namespace, TAP, bridge and sandboxed
  `slirp4netns`. TCP and UDP forwards listen on IPv4 loopback. UDP forwarding
  requires nftables bridge conntrack. Default egress can reach services on
  the local network. Use `--network none` to omit the NIC entirely.
- Pause/resume uses the Firecracker API. Stop and restart tear down the
  VMM, sockets and network; the private disk remains. A stopped filesystem
  snapshot excludes memory, process state, tmpfs and network identity.
  Prewarmed guests are private, exact-size and consumed once. OpenSBX
  does not clone live VM memory or reuse a guest after assignment.
- Execution state lives in `runtimes/firecracker/` below the data
  directory. After an unexpected daemon exit, restart with the same
  runtime, operator and data directory. OpenSBX reconciles owned intents,
  preserves absolute deadlines and deletes interrupted ephemeral runs.
  The supervisor must not kill the network helpers independently of VMMs.

## Troubleshooting

Check `sudo -n /usr/local/lib/opensbx/firecracker/host check` as the
operator for KVM access. `doctor` reports the architecture, installed
version and missing artifacts. If a jail cannot be authenticated or an
orphaned cgroup remains, recovery retains the intent. Inspect the daemon
log and the corresponding `/srv/opensbx/firecracker/<native-id>` with
the host administrator. Do not delete live jails, bind mounts or the
execution database to clear an error.
