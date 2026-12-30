# Managed volumes

A volume keeps files across sandbox removal. Each volume belongs to one runtime
and one OpenSBX execution database. Use the same daemon data directory to find
it again. Choose a separate volume for each project and trust level.

**Upgrading:** the new schema requires a fresh `--data-dir`. Before switching,
use the previous binary to export anything you need and remove old sandboxes.
Keep the old directory intact. OpenSBX does not migrate or adopt existing storage.

Start the daemon and run `opensbx image pull node:24` first. This example
needs no guest network:

```sh
opensbx volume create npm-cache
opensbx run node:24 --network none --mount npm-cache:/root/.npm -- \
  sh -c 'echo ready >/root/.npm/status'
opensbx volume inspect npm-cache --json
opensbx volume version create npm-cache --name stable
opensbx run node:24 --network none --mount npm-cache@stable:/cache:ro -- \
  cat /cache/status
opensbx volume ls
opensbx volume version ls npm-cache
opensbx volume version inspect npm-cache stable
opensbx volume version rm npm-cache stable
opensbx volume rm npm-cache
```

## Ownership and access

- Names use 1–64 ASCII letters, digits, periods, underscores or hyphens,
  starting with a letter or digit. `vol-` followed by 32 lowercase hex digits
  is reserved for IDs. Use exact names or full IDs. Version names are local to
  the parent volume. A recreated name can refer to completely different data.
- Use `--mount VOLUME:/path` on `create`, `sandbox ensure` or `run`. One
  sandbox holds the writer slot until its removal is confirmed, even when
  stopped, paused or expired. `run` releases it during cleanup. A stopped
  sandbox can start again with the same mounts. `ensure` compares resolved
  IDs, paths and access modes independent of flag order.
- Flush application data and stop the writer before creating a version.
  A version is an independent point-in-time copy. Multiple readers can mount
  `VOLUME@VERSION:/path:ro` while the writer changes the original. Delete
  readers before deleting the version. Delete all versions and remove the
  writer before deleting the volume. Each version can consume additional disk
  space up to the size of the original. There is no automatic pruning.
- Specify up to eight mounts. Mount each volume or version at most once
  per sandbox. Choose distinct absolute Linux paths
  (letters, digits, `.`, `_`, `-`, `/`; up to 1024 bytes). Avoid overlaps
  with other mounts or the workspace. `/`, `/etc`, `/proc`, `/dev`, `/sys`,
  `/run`, `/tmp` and their managed subtrees are reserved. The host never
  accepts a user-supplied source path. Mounts hide existing files at the
  target. Choose a directory accessible to the guest user.
- A read-only root and the `restricted` profile allow only immutable versions.
  Use images without OCI `VOLUME` declarations. Mounts bypass prewarming.
  [Snapshots and clones](snapshots.md) capture just the root filesystem;
  neither mounted data nor associations are inherited.
- Guest commands have access to mounted data from startup. A failed
  creation or interrupted command can leave writes behind.
  Keep secrets out of shared caches and review [security](security.md).
  A read-only version prevents modification; it does not establish trust.
  Avoid native volume removal, editing or runtime-wide pruning outside OpenSBX.

## Quotas

Use `opensbx volume create data --size 1GiB` to require a quota. The daemon
rejects unsupported sizes and runtimes. `--storage` limits the sandbox's
writable layer separately. If you set it, every writable volume must also
have an explicit quota. `size_mib: 0` in inspection means the operator did
not request a quota. `capacity_mib` reports the effective disk capacity, or
zero if unknown. Filesystem overhead can reduce usable space. Neither value
measures current disk usage or reserves host space.

Check `opensbx doctor` or `GET /v1/capabilities` for `availability.volumes`,
`availability.volume_quota` and `availability.volume_versions`.

| Runtime | Without `--size` | Explicit size | Version storage |
| --- | --- | --- | --- |
| Docker `runc` | Local Docker volume | Unsupported | Docker archive copy between two temporary containers that never start |
| Apple Container 1.7.1 | Native sparse disk; inspect its capacity | 128 MiB to less than 16 TiB | Offline filesystem clone of the native ext4 image; requires cloning support such as APFS |
| [Firecracker](firecracker.md) | 1 GiB sparse disk | 1 MiB to 1 TiB | Independent ext4 disk with a private copy per active reader |

Docker with gVisor and Apple Container 1.4.1 do not offer managed volumes.
Docker uses its archive API for version copies. Do not depend on preservation
of filesystem-specific metadata such as ACLs or extended attributes.

## Management API

| REST under `/v1` | MCP | Input |
| --- | --- | --- |
| `POST /volumes` | `volume_create` | `name`, optional positive `size_mib` |
| `GET /volumes` | `volume_list` | None |
| `GET /volumes/{id}` | `volume_get` | `id` |
| `DELETE /volumes/{id}` | `volume_delete` | `id` |
| `POST /volumes/{id}/versions` | `volume_version_create` | `id`, `name` |
| `GET /volumes/{id}/versions` | `volume_version_list` | `id` |
| `GET /volumes/{id}/versions/{version}` | `volume_version_get` | `id`, `version` |
| `DELETE /volumes/{id}/versions/{version}` | `volume_version_delete` | `id`, `version` |

REST lists return arrays. MCP wraps them in `volumes` or `versions`. Inspection
includes public sandbox IDs in `attachments`. In-flight operations can still
block deletion. Check state after losing a mutation response. A failed cleanup
can keep a name reserved until startup recovery.

Use `mounts` in sandbox creation options (inside `sandbox` for REST runs):

```json
{
  "image": "node:24",
  "mounts": [
    {"volume": "npm-cache", "destination": "/root/.npm"},
    {"volume": "npm-cache", "version": "stable", "destination": "/cache", "read_only": true}
  ]
}
```
