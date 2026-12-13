# Sandbox security

OpenSBX is a local, single-operator service. The default `compatible` profile
lets development servers, builds and package installs use the network and a
writable root without extra flags. Management authentication
controls who can operate the daemon; it does not restrict guest traffic.

Use `--network none` to disconnect a guest. On Firecracker or Docker with
PID limits, choose `--profile restricted` for code that can also run with a
read-only root. To enforce it for every sandbox, [set a daemon minimum](#require-a-minimum).
Unsupported controls fail creation; there is no automatic fallback to a weaker profile.

## Management authentication

The daemon listens only on loopback and requires a Bearer token for REST
management, WebSocket terminals and MCP. The CLI, `opensbx doctor` and shell
completion authenticate automatically. Health and Swagger remain public.

Unless you supply `API_KEY`, the daemon generates a random 256-bit key on
first start in `~/.local/share/opensbx/api.key` (mode `0600` on Unix, a
private ACL on Windows). It reuses the key across restarts. If the file
is invalid or insecure, startup fails rather than serving without authentication.
Keep the directory and its backups private.

- **Custom directory or port:** use the same `OPENSBX_DATA_DIR` and `ADDR` in
  each shell, or match `--data-dir` and `--addr` on the server and CLI. The CLI
  uses a generated key only for the active endpoint in that directory.
- **Direct integrations:** read the first line of `api.key` in the selected
  data directory and send `Authorization: Bearer <key>` on each request.
  Existing REST and MCP clients that previously omitted the header must add it.
  For example, with the generated key and default address:

  ```sh
  key_file="${OPENSBX_DATA_DIR:-$HOME/.local/share/opensbx}/api.key"
  printf 'Authorization: Bearer %s\n' "$(cat "$key_file")" |
    curl -fsS -H @- http://127.0.0.1:18089/v1/capabilities
  ```

- **Explicit credentials:** a nonempty `API_KEY` overrides the local key on
  both server and CLI. Set the same value for each. The daemon does not save
  the override to disk or replace an existing generated key.
- **Rotation:** stop the daemon, remove `api.key` and restart without `API_KEY`.
  Update external clients with the new token. For an explicit override, change
  it on the server and clients and restart the daemon.

## Threat model

See [gVisor](gvisor.md) for the optional Docker isolation mechanism and
[snapshots](snapshots.md) for filesystem retention and restoration rules.

The controls limit what guest processes can reach, change and consume. Trust
the host, runtime, daemon, local state directory and anyone with management
access. Docker containers share the Linux kernel of the host or Docker VM.
Apple Container and Firecracker run Linux guests in lightweight VMs. No runtime protects against
every kernel, hypervisor or runtime flaw. Keep those components up to date.

- The token grants management of **all** local sandboxes; there is no per-user
  authorization. Do not pass it to guests. Sandbox app URLs and published ports
  are separate from management authentication; protect app data in the app.
- Treat images, commands, files and output as untrusted. Guests may run as
  root inside the container. Dropping capabilities and preventing privilege
  gains do not select a non-root user. Images can supply startup behavior.
- Network isolation applies to guest traffic. It does not restrict explicit
  image pulls by the daemon, management operations, or data copied through
  files and logs. Default networking may reach local services and the Internet.
- CPU, memory, task and filesystem limits are per sandbox. They do not bound
  the number of sandboxes, host log or catalog growth, or aggregate resource
  use. TTL stops a sandbox; remove it to reclaim its writable layer.

## Prewarming

`opensbx warm IMAGE` and `opensbx start --prewarm` start real guests before
assignment. Docker retains the image entrypoint. Startup code can change the
guest filesystem, consume resources and use the configured network while the
guest is idle. Use trusted images and account for the cost of idle guests.
Each guest serves at most one `run` or `create`; it is never recycled.

The management key also controls reserves and their history. Idle IDs are
private to the daemon. The [history controls](usage.md#prewarming) apply to
image references, digests, effective isolation settings, idle CPU and memory
limits and last-use times in
the execution database. Use `warm history off` followed by `warm history clear`
to disable persistence and remove existing entries. Use `warm rm --all` to
release live reserves. A daemon started with `--prewarm` can still prepare
new guests during that session.

## Profiles and controls

Both profiles default to 1 CPU, 1 GiB of memory and a 15-minute TTL. Omitting
a control inherits the profile. `compatible` adds no restrictions beyond the
usual OpenSBX and runtime defaults. `restricted` requires every setting below
except a writable-layer quota.

| CLI flag | REST / MCP input | `restricted` |
| --- | --- | --- |
| `--profile` | `security.profile` | `restricted` |
| `--network` | `security.network` | `none` |
| `--pids-limit` | `resources.pids` | 128, or a smaller positive limit |
| `--read-only` | `security.read_only` | `true`, with 64 MiB temporary `/tmp` |
| `--drop-all-capabilities` | `security.drop_all_capabilities` | `true` |
| `--no-new-privileges` | `security.no_new_privileges` | `true` |
| `--storage 2GiB` | `resources.storage_mib` (2048) | Incompatible with a read-only root |

`network` accepts `default` or `none`. With `none`, only guest loopback is
available; `ports` must be empty and there is no sandbox URL. No per-domain
or per-address exceptions are supported. The task count includes threads,
including those used by startup and command helpers. Very low limits can
prevent commands from starting. Limits must be positive integers; use explicit
size units on the CLI.

Every read-only root gets a writable, non-executable `/tmp` tmpfs. Its contents
are ephemeral and can disappear at stop or restart. Runtime-managed mounts
such as `/dev/shm` are separate from the root filesystem. A writable-layer
quota covers only the layer, not image data, tmpfs, logs or the entire host.
Images declaring `VOLUME` are rejected with either filesystem control to
avoid unaccounted writable storage.

## Runtime support

| Control | Docker (Linux) | Apple Container 1.7.1 / 1.4.1 | [Firecracker](firecracker.md) |
| --- | --- | --- | --- |
| Network `none` | Yes | Yes | No NIC |
| Read-only root and bounded `/tmp` | Yes | Yes | Yes |
| Drop all capabilities | Yes | Yes | Yes |
| No new privileges on exec | Yes | Rejected | Always enforced |
| Sandbox-wide task limit | Requires PID cgroup support | Rejected | Guest workload cgroup |
| Writable-layer quota | `overlay2` on XFS with project quotas, except gVisor | Rejected | Rejected |
| Full `restricted` profile | Requires PID cgroup support | Rejected | Yes |

With [gVisor](gvisor.md), the Docker PID cgroup also covers the runtime's
own tasks. Exhausting it can stop the sandbox and discard guest writes.
Docker's `overlayfs` snapshotter is distinct from `overlay2`. OpenSBX checks
the reported driver and backing filesystem; Docker must accept the quota and
report the requested size. See [Docker storage options](https://docs.docker.com/reference/cli/dockerd/#overlay2-options).
For Apple, see the [1.7.1](https://github.com/apple/container/blob/1.7.1/docs/command-reference.md)
and [1.4.1](https://github.com/apple/container/blob/1.4.1/docs/command-reference.md) command references.
The adapters check native configuration before and after starting a constrained
sandbox. They do not continuously monitor out-of-band runtime changes. Manage
the sandbox through OpenSBX, not directly through its runtime.

## Require a minimum

```sh
opensbx start --runtime docker --minimum-profile restricted
```

Pass this flag on each daemon launch, including foreground launches. Clients
that omit the profile inherit it. Explicit `compatible`, network `default`,
published ports, false overrides or a higher PID limit cannot weaken it. Before
listening, the daemon rejects an unsupported minimum or any incompatible
record, even for a stopped sandbox. Remove incompatible sandboxes using the
previous configuration or use a separate `--data-dir`. The daemon does not
upgrade old sandboxes in place or stop unrelated native containers.

## Create and inspect

After `opensbx image pull node:22`, use `opensbx create node:22 --profile restricted`,
or send the following body to `POST /v1/sandboxes/secure` or as
the arguments of MCP `sandbox_create`:

```json
{
  "image": "node:22",
  "security": {"profile": "restricted"},
  "resources": {"pids": 64}
}
```

`/v1/sandboxes/secure` requires an explicit security option, task limit or
quota. The CLI uses this path for such requests so an older daemon cannot
silently ignore new fields on `POST /v1/sandboxes`. A 404 is not a reason to
retry on that older route. For MCP, check that `tools/list` advertises the
requested fields before using a server of unknown version.

Use `opensbx inspect ID --json`, `GET /v1/sandboxes/{id}` or `sandbox_get`.
`security` shows the versioned policy, including `tmp_mib` when applicable;
`resources` contains effective OpenSBX limits. Missing `security` means an
older sandbox has no recorded policy. The policy is immutable across starts,
restarts, renewals and daemon recovery. Create a new sandbox to change it.

JSON management bodies are limited to 1 MiB of encoded data and 10 seconds
of reading. Binary uploads have a separate authenticated endpoint, bounded
staging and an idle read deadline. Treat raw tar responses as untrusted:
the CLI rejects links and special entries, validates paths and stages downloads
before publication. Raw PTY output can contain terminal controls. See
[HTTP errors and streaming](usage.md#api-and-mcp).
