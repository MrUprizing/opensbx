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
the ID. To restore from a version 1 template, use
`opensbx create --template opensbx.yaml`:

```yaml
version: 1
snapshot: node-ready
ttl: 30m
resources:
  memory: 512MiB
```

Review the snapshot or template before running `create`. Selecting a snapshot
directly or through a template confirms the restore. The CLI warns on stderr
that files may contain secrets and starts the copy without a prompt.

## Automatic captures

Automatic capture is off by default. **Files can contain secrets.** Enable it
when creating a persistent sandbox with `create`, `sandbox ensure` or `clone`.
Copies have their own policy. For example:

```sh
id=$(opensbx create node:22-alpine --snapshot-on-stop \
  --keep-last-snapshots 3 --snapshot-expiration 7d --quiet)
opensbx exec "$id" -- sh -c 'echo prepared >/status'
opensbx sandbox stop "$id"
opensbx inspect "$id" --json
# Once snapshot_status is ready:
opensbx snapshot tree
```

Each effective `sandbox stop` or TTL expiration queues one capture, including
stops completed by recovery. Repeating a stop, restarting or deleting a sandbox,
and shutting down the daemon do not request a new capture. Ephemeral `run`
and unclaimed warm reserves never produce snapshots. The daemon rejects the
policy on gVisor and images declaring volumes.

Capture runs asynchronously after stop. Check `snapshot_status` with
`opensbx inspect` before starting, restarting or removing it:

- `pending`: the daemon is exporting or waiting to retry. Lifecycle changes
  return 409. Interrupted work resumes on daemon startup.
- `ready`: `last_snapshot_id` identifies the latest available automatic
  version. `snapshot_trigger` records `stop` or `ttl`. Removing this version
  selects the previous automatic copy, or clears the ready status if none remain.
- `failed`: inspect `snapshot_error`. The sandbox stays stopped and usable.
  Temporary failures get up to three retries after 1, 2 and 4 seconds.
  Budget, size and unsupported-source errors fail immediately. Resolve the
  cause and capture manually before restarting if the files are important.

`snapshot tree` shows the source sandbox, trigger, size and ancestry.
Snapshots of a restored sandbox share its `parent_snapshot_id`. A direct
clone records `cloned_from` and carries the source's parent ID. A deleted
parent leaves a marked root; reusing a name cannot reconnect the branch.
Use `snapshot inspect ID --json` to compare `source_generation`, `created_at`
and `expires_at`. To return to a previous version, review it and run
`opensbx create --snapshot ID`. The original sandbox is unchanged.

## Retention and storage

Only automatic captures count toward retention. Manual snapshots survive
until `snapshot rm`, even after deleting their source. The per-sandbox
defaults are three automatic versions and seven days from capture. Both
limits must be positive. Use whole days (`7d`) or a duration resolving to
whole seconds (`12h`, `30m`, `90s`). Pass `--snapshot-budget 10GiB` to
`opensbx start` or the foreground daemon to set the per-runtime budget
(default 10 GiB, whole MiB).

The daemon applies retention on startup, every 15 minutes and when publishing
an automatic capture. Expired versions and those beyond the count limit go
first. If necessary, the oldest remaining automatic versions across sandboxes
are removed to meet the budget. Deleting a sandbox leaves its automatic
versions subject to these rules.

```sh
opensbx snapshot prune --dry-run
# Review candidates and their reasons before applying the current policy.
opensbx snapshot prune --yes
```

The preview is read-only. Applying recalculates the plan. `used_bytes` is
the size before pruning; `reclaimable_bytes` sums candidate OCI content.
Allow extra space for temporary exports, filesystem overhead and runtime
caches. `protected` lists active restores and the last valid automatic copy
while its replacement is pending or failed. `over_budget_bytes` reports
any excess after planned removals. If a new copy cannot fit, publication
and all of its planned removals roll back. `deferred` lists unpublished
artifacts awaiting cleanup on daemon restart.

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
  rejected. Images declaring volumes and unknown persistent mounts are
  unsupported. Verified [managed volumes](volumes.md), their attachments,
  runtime-managed mounts and tmpfs contents are excluded. Files in the root
  filesystem underneath a mount can reappear in the copy. Data explicitly
  copied from a volume to the root filesystem is captured.
- CPU and memory inherit unless explicitly overridden. The stored security
  policy is a floor, including network, privileges, PID and storage controls.
  The current daemon minimum also applies. A stricter profile can be requested.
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
execution database in `<database>.snapshots/`. [Back up the full data
directory](usage.md#existing-installations), including SQLite sidecars,
snapshots and the OCI store, while the daemon is off.

Once a clone is created, failure to remove its temporary capture does not
change the successful result. The daemon logs a warning and retries cleanup
on the next startup. Keep the returned sandbox ID; do not repeat the clone.

## Management operations

| REST under `/v1` | MCP | Input |
| --- | --- | --- |
| `POST /sandboxes/{id}/snapshots` | `snapshot_create` | Optional `name`; MCP uses `sandbox_id` |
| `GET /snapshots` | `snapshot_list` | REST returns an array; MCP wraps it in `snapshots` |
| `GET /snapshots?view=tree` | `snapshot_tree` | `nodes` in parent-first order, each with `snapshot`, `depth` and `missing_parent` |
| `POST /snapshots/prune` | `snapshot_prune` | `{"dry_run":true}` to preview or `{"confirm":true}` to apply |
| `GET /snapshots/{id}` | `snapshot_get` | ID or name |
| `DELETE /snapshots/{id}` | `snapshot_delete` | ID or name |
| `POST /snapshots/{id}/restore` | `snapshot_restore` | ID or name, required `{"confirm":true}`, optional creation overrides |
| `POST /sandboxes/{id}/clone` | `sandbox_clone` | Sandbox ID, optional creation overrides |

Supply `"snapshot_policy":{"on_stop":true,"keep_last":3,"expiration_seconds":604800}`
at creation to enable automatic capture. Both numeric fields are optional.
Repeat the effective policy on ensure. Omit `snapshot_policy` to disable it.
Restore and clone accept `timeout` (seconds), `resources`, `security`, `ports`
and `env` as in a sandbox creation request. The source replaces `image`. MCP
uses `id` except where noted. `opensbx://snapshots/{id}` exposes metadata.
REST returns 409 on name/state conflicts or deletion during restore, 404 on
missing resources, 400 on incompatible settings and 503 when both capture
slots are occupied. If a mutation response is lost, inspect state before
retrying. `image rm` and catalog retagging never remove snapshots.
