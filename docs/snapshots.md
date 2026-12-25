# Filesystem snapshots and clones

Capture a prepared, stopped sandbox once and start independent copies. For
example, with a daemon running and `node:22-alpine` already pulled:

```sh
source_id=$(opensbx create node:22-alpine --network none --quiet)
opensbx exec "$source_id" -- sh -c 'mkdir /work && echo ready > /work/status'
opensbx sandbox stop "$source_id"
opensbx snapshot create "$source_id" --name node-ready
opensbx snapshot ls
opensbx snapshot inspect node-ready --json

# A direct clone does not leave a named snapshot.
clone_id=$(opensbx clone "$source_id" --quiet)
opensbx rm "$source_id"
copy_id=$(opensbx create --snapshot node-ready --name frontend --tag env=dev --ttl 30m --cpus 2 --quiet)
opensbx exec "$copy_id" -- cat /work/status
opensbx snapshot rm node-ready
opensbx rm "$clone_id"
opensbx rm "$copy_id"
```

Cloning and restoring create a new sandbox with its own [name and tags](usage.md#names-tags-and-ensure).
The source's name and tags are never inherited. The snapshot and sandbox
names belong to separate namespaces.

Use a full snapshot ID or exact name. Snapshot names are 1–64 ASCII letters, digits,
periods, underscores or hyphens, starting with a letter or digit. The generated
`snap-` plus 32 lowercase hex digits format is reserved. Omit `--name` to use
the ID. The following version 1 template works with `opensbx create --template
opensbx.yaml`:

```yaml
version: 1
snapshot: node-ready
ttl: 30m
resources:
  memory: 512MiB
```

## State and isolation

| Source | Capture | Restored state |
| --- | --- | --- |
| Docker with `runc` | Docker Engine filesystem export | Root filesystem and base image configuration |
| Apple Container | `container export` | Linux arm64 root filesystem and base image configuration |
| Firecracker | Offline export of the private ext4 disk | Filesystem and base image configuration, without guest RAM, running processes or the initramfs |
| Docker with gVisor | Unsupported | Guest writes can be discarded on stop or restart; copy files out first |

Check `availability.snapshots` in `GET /v1/capabilities` or MCP
`system_capabilities`. Capture requires an adopted, non-ephemeral sandbox,
no pending lifecycle operation and a confirmed stopped state. Stop cleanly
after flushing application data. An export is not a memory checkpoint.
Only restore on the original backend and platform, using the same execution DB.

- Files, installed packages, modes, owners and supported links come from the
  exported root filesystem. Device nodes and ambiguous layer entries are
  rejected. Images declaring volumes and additional persistent mounts are
  unsupported. Runtime-managed mounts and tmpfs contents are not captured.
- CPU and memory inherit unless explicitly overridden. The stored security
  policy is a floor, including network, privileges, PID and storage controls.
  The current daemon minimum also applies. A stricter profile can be requested.
  For `network: allowlist`, restores and clones can keep exactly the same
  normalized rules or switch to `none`. A new proxy attachment replaces the
  guest CA certificate. The private key never enters the filesystem capture.
- Each copy starts fresh with a new identity, default or explicit TTL, no
  command history, no logs, no connections and no published ports unless
  requested. No processes or RAM resume. The base image's startup behavior
  may run again. Injected environment variables must be supplied again.
- **Files containing secrets are copied.** Treat snapshots and restored images
  as sensitive. The local operator and management token have access to all
  snapshots. Deleting a snapshot removes its private filesystem artifact, not
  existing copies or the runtime's native image cache. It is not secure erasure.

The daemon permits two captures at once, including direct clones, with a
4 GiB input limit and at most 1,000,000 entries per export (HTTP 413).
Capture, clone and restore have a four-minute operation deadline. Each
capture is a full, compressed copy, not a delta. Allow additional disk space
for native image loading and verification. Snapshot storage lives beside the
execution database in `<database>.snapshots/`. Back up the execution database,
that directory and the OCI store together while the daemon is off.

Once a clone is created, failure to remove its temporary capture does not
change the successful result. The daemon logs a warning and retries cleanup
on the next startup. Keep the returned sandbox ID; do not repeat the clone.

## Management operations

| REST under `/v1` | MCP | Input |
| --- | --- | --- |
| `POST /sandboxes/{id}/snapshots` | `snapshot_create` | Optional `name`; MCP uses `sandbox_id` |
| `GET /snapshots` | `snapshot_list` | REST returns an array; MCP wraps it in `snapshots` |
| `GET /snapshots/{id}` | `snapshot_get` | ID or name |
| `DELETE /snapshots/{id}` | `snapshot_delete` | ID or name |
| `POST /snapshots/{id}/restore` | `snapshot_restore` | ID or name, optional creation overrides |
| `POST /sandboxes/{id}/clone` | `sandbox_clone` | Sandbox ID, optional creation overrides |

Restore and clone accept `timeout` (seconds), `resources`, `security`, `ports`
and `env` as in a sandbox creation request. The source replaces `image`. MCP
uses `id` except where noted. `opensbx://snapshots/{id}` exposes metadata.
REST returns 409 on name/state conflicts or deletion during restore, 404 on
missing resources, 400 on incompatible settings and 503 when both capture
slots are occupied. If a mutation response is lost, inspect state before
retrying. `image rm` and catalog retagging never remove snapshots.
