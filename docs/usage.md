# Use OpenSBX

## Install and start

Install the latest CLI release on Linux or macOS:

```sh
curl -fsSL https://raw.githubusercontent.com/MrUprizing/opensbx/main/scripts/install.sh | bash
```

The installer downloads the platform archive and `checksums.txt` from the same
release. It requires `sha256sum` or `shasum` and verifies SHA-256 before extracting
the binary. It does not install, start or require Docker. Select the runtime
when starting the server. To install from a checkout without sudo, run
`OPENSBX_INSTALL_DIR="$HOME/.local/bin" bash scripts/install.sh` and ensure that
directory is on `PATH`. Set `OPENSBX_VERSION` to pin an exact release tag.

Upgrading replaces the old shell wrapper. Run `opensbx start` for background
mode or `opensbx` for foreground mode. Use `LOG_FILE` instead of the wrapper's
`OPENSBX_LOG_FILE`.

On Windows, download the matching CLI archive from [GitHub Releases](https://github.com/MrUprizing/opensbx/releases)
and compare `Get-FileHash -Algorithm SHA256` with the published `checksums.txt`.

Start with the default configuration. On Linux, Docker is selected by default;
on supported Apple Silicon Macs, OpenSBX lets you select Docker or Apple
Container:

```sh
opensbx start
```

The server starts in the background and binds to `127.0.0.1:18089` by default.
Ctrl+C during runtime selection or while `start` waits for readiness cancels
that launch and returns exit status 130.
Use `opensbx start --runtime container` to select Apple Container,
`opensbx start --runtime firecracker` on a [prepared KVM host](firecracker.md), or `--addr` to
change the address. Stop the server with `opensbx stop`. See [runtime setup](runtimes.md).
The server binds to loopback only. API, MCP, Swagger and sandbox app URLs share this listener.

Use `opensbx -h` or `opensbx --help` for the command list and options. Add `-h`
to a command, such as `opensbx start -h`, for command-specific help.

## Create and use a sandbox

Prepare an image explicitly. Images already cached by Docker or Apple are not
automatically imported into OpenSBX:

```sh
opensbx image pull node:22
```

Create a sandbox with the image, an exposed app port and a 15-minute timeout:

```sh
SANDBOX_ID=$(opensbx create node:22 --port 3000 --ttl 15m --quiet)
opensbx ls
opensbx inspect "$SANDBOX_ID"
opensbx exec "$SANDBOX_ID" -- node --version
```

When a sandbox exposes a TCP port, its response includes an app URL such as
`http://<sandbox>.localhost:18089`. Delete the sandbox when finished:

```sh
opensbx rm "$SANDBOX_ID"
```

Sandboxes default to 1 CPU, 1 GiB memory and a 15-minute timeout. Limits are 4
CPUs and 8 GiB memory. To capture files on explicit stop or TTL expiry, add
`--snapshot-on-stop` at creation. Files can contain secrets. See
[automatic captures](snapshots.md#automatic-captures) for retention and recovery.

### Choose an isolation policy

With a prepared image, choose the controls at creation. Inspect the policy with
`opensbx inspect "$SANDBOX_ID" --json`. Changing it requires a new sandbox.

```sh
# No external network or published ports; keep the usual writable root.
opensbx create node:22 --network none

# Firecracker or Docker with task limits: restricted, tightened to 64 tasks.
opensbx create node:22 --profile restricted --pids-limit 64

# Individual controls supported across runtimes.
opensbx create node:22 --network none --read-only --drop-all-capabilities
```

Docker also accepts `--no-new-privileges` and, on supported XFS installations,
`--storage 2GiB` for a writable layer. Use `--profile compatible` for the ordinary
defaults. The daemon rejects weaker settings than its minimum and unsupported
requests. See [security](security.md) for the exact REST/MCP fields and limitations.

## Command-line reference

The shortcuts share handlers with their grouped forms:

| Shortcut | Grouped form |
| --- | --- |
| `create IMAGE` | `sandbox create IMAGE` |
| `run IMAGE -- PROGRAM ARGS...` | `sandbox run IMAGE -- PROGRAM ARGS...` |
| `ls` | `sandbox list` |
| `inspect TARGET` | `sandbox inspect TARGET` |
| `exec TARGET -- PROGRAM ARGS...` | `command exec TARGET -- PROGRAM ARGS...` |
| `logs TARGET COMMAND_ID` | `command logs TARGET COMMAND_ID` |
| `rm TARGET` | `sandbox remove TARGET` |

`TARGET` is an exact name, full ID or unique ID prefix, resolved once
per operation to a stable ID. Ambiguity fails with matching choices; the CLI never
selects the first or most recent resource. Command IDs must be complete.

Use `opensbx --help`, `opensbx sandbox --help`, `opensbx exec --help` or
`opensbx help command wait`. Help and completion script generation work offline.
The command tree, flag parser, help and completion are provided by Cobra. Commands
are constructed fresh per invocation; shortcuts and group leaves share operation
handlers, not separate implementations. Use `--long-option` or its documented
single-letter shorthand (`-p`, `-e`, `-q`, `-d`, `-f`, `-i`, `-t`, `-h`). Repeatable ports/env
use string arrays: commas in a value such as `--env VALUES=a,b` remain literal.
Flags may precede or follow resource positionals until a literal `--`. Global
management flags also work before the command (`opensbx --addr 127.0.0.1:18090 ls`).
Exec and run require `--`: everything after it belongs to the guest, including `--help`,
leading dashes and empty arguments. Shell quoting remains your responsibility.
Value-taking flags must have a value before the separator; a missing value is
rejected before any HTTP request. Use `--option=--` for a literal separator value
(for example, `--cwd=--`), or an explicitly quoted empty value when appropriate.

### Project workspaces

Use `create IMAGE` or `sandbox create IMAGE` to populate a new guest directory
before receiving the sandbox ID. Preview a local project without a running
daemon, credentials or an image pull:

```sh
opensbx create node:24 --copy . --dry-run
```

Review the selected paths, file and directory counts, total file bytes and
exclusion count. A skipped subtree counts once. `--json` returns the same
report. A subsequent create reads the directory again. With the daemon running
and the image already pulled:

```sh
id=$(opensbx create node:24 --copy . --network none --quiet)
opensbx exec "$id" --cwd /workspace -- ls -la
opensbx rm "$id"

opensbx create node:24 --git https://github.com/octocat/Hello-World.git --ref master --json
opensbx sandbox create node:24 --tarball "$ARCHIVE_URL" --sha256 "$SHA256" --destination /src
```

Choose one source:

- `--copy DIR` copies the **contents** of the directory, including untracked
  files. It reads `.gitignore` in that directory and its descendants. Patterns
  support `*`, `?`, character ranges, `**`, directory rules, leading `/` and
  `!` exceptions. Excluded directories are skipped. Global Git configuration,
  parent ignore files and the Git index are unused.
- `--git URL` accepts a public `https://github.com/OWNER/REPO` URL with an
  optional `.git` suffix. `--ref` takes a branch, tag or full 40-digit commit
  ID. The default is `HEAD`. The CLI resolves symbolic references through
  GitHub's unauthenticated API and downloads the source archive at that commit,
  stripping its wrapper directory. GitHub rate limits and export rules apply.
  The result includes `commit` in text and JSON; `--quiet` prints only the ID.
  There is no checkout, submodule fetch or separate Git LFS download.
- `--tarball URL` accepts a public HTTPS tar or tar.gz and preserves its
  directory structure. Supply the trusted SHA-256 of the **downloaded bytes**
  as 64 hex digits with `--sha256`. A digest mismatch stops before upload.
  Remote sources have a two-minute budget and a 256 MiB download limit.

All three sources skip [protected names](security.md#project-imports).
Remote archives use their exported contents without applying `.gitignore`.
The transfer accepts directories and regular files only, up to 10,000 entries,
64 path components, 4,096 bytes per path and 1 GiB including tar overhead.
Allow temporary disk space on the host and in the guest. The image needs the
[directory transfer utilities](#binary-files-and-directories).

`--destination` defaults to `/workspace`. Use a clean absolute path below `/`
that does not already exist. The directory does not change the image's default
working directory. Run setup explicitly with `exec --cwd` after creation.
Workspaces require a writable root and cannot publish ports. They are unavailable
with `restricted`, `--template`, snapshots, `run` or `sandbox ensure`.
Preparation uses a fresh guest and consumes its original TTL. A failed or
cancelled preparation rolls back; the name stays reserved until cleanup finishes.

**REST:** Check `GET /v1/capabilities` for `availability.workspace`. Send an
authenticated `POST /v1/sandboxes/workspace` as `multipart/form-data`, with
exactly these parts in order:

1. `config`: a JSON create request (up to 1 MiB), optionally including
   `destination` and `commit`. The latter is echoed as client metadata.
2. `workspace`: an uncompressed `application/x-tar` of the directory contents.
   Use clean relative names and omit protected entries. The server rejects
   unsafe entries and accepts neither host paths nor remote source URLs.

The request shares the binary upload staging limit, 30-second idle read
timeout and 30-minute operation limit. Success returns HTTP 201 with the
standard creation result. For small uploads see [MCP](mcp.md#prepare-and-reuse-a-sandbox).

### Names, tags and ensure

With the daemon running and the image already pulled:

```sh
opensbx create node:24 --name frontend --tag project=opensbx --tag env=dev --port 3000
opensbx ls --tag project=opensbx --tag env=dev
opensbx sandbox ensure frontend --image node:24 --json
opensbx exec frontend -- node --version
opensbx sandbox tags frontend
opensbx sandbox tags frontend --set project=opensbx --set env=staging
opensbx sandbox tags frontend --clear
opensbx sandbox stop frontend
opensbx sandbox ensure frontend --image node:24 --start
```

`create` and `clone` accept `--name` and repeated `--tag`.
Omit the name to generate one. A custom name is a single lowercase DNS label
(1–63 ASCII letters, digits or interior hyphens); `sbx-` is reserved for IDs.
Names are unique per runtime and remain assigned through stops and restarts.
A published primary TCP port uses `http://NAME.localhost:PORT`. Deleting the
sandbox frees the name. A later sandbox can use the same URL with a different
ID; keep the ID when a script must target one specific instance.

The CLI uses full public IDs directly. For names and ID prefixes it calls
`GET /v1/sandboxes/resolve?target=frontend`. This returns at most two
`{"id": "...", "name": "..."}` entries in `sandboxes`, without querying the
runtime. Exact names and IDs take precedence. An empty array means missing;
two entries mean the target is ambiguous.

`sandbox ensure NAME --image IMAGE` creates a missing sandbox or returns the
existing one. Concurrent compatible requests share one sandbox. Each request
resolves the local OCI image and compares its root and platform manifest,
the effective security policy (including PID and storage limits) and runtime
isolation. A changed image tag, different policy or different mounts produce
a conflict. Repeat custom security flags, the [snapshot policy](snapshots.md#automatic-captures)
and [volume mounts](volumes.md) on every call. The environment, ports, CPU,
memory, TTL and tags apply only at
creation. Reuse leaves the deadline alone.
`--start` explicitly starts a stopped sandbox with the usual fresh deadline.
Paused sandboxes stay paused. Use `sandbox resume` to resume them.

Tags are public management metadata. Keep credentials out of them. Supply up
to 32 distinct, case-sensitive keys of 1–63 ASCII letters, digits, `.`, `_`
or `-`, starting with a letter or digit. Values allow up to 256 UTF-8 bytes
without control characters. Empty values, commas and additional `=` are valid.
All list filters must match exactly. `--set` replaces the **entire** set;
`--clear` removes all tags. Copies have independent names and tags. Ephemeral
`run` invocations do not accept either option.

REST uses `POST /v1/sandboxes` and `POST /v1/sandboxes/ensure` with `image`,
`name` and an optional `tags` object. Only ensure accepts `start: true`.
Creation returns HTTP 201; reuse or start returns 200. Both return
`{"action":"created|reused|started","sandbox":{...}}` with the stable ID in
`sandbox.id`. Conflicts return 409. Query `GET /v1/sandboxes?tag=project%3Dopensbx&tag=env%3Ddev`
or inspect `GET /v1/sandboxes/{id}`. Replace tags with
`PUT /v1/sandboxes/{id}/tags` and `{"tags":{"env":"test"}}`; use `{"tags":{}}`
to clear them.

### Diagnostics and terminal output

`opensbx doctor --runtime docker` (or `--runtime container`) checks the host,
local runtime, data directory, disk and catalog without creating files,
pulling images or starting services. Use `--data-dir` for a non-default
location. Offline checks still run when the server
is down. When reachable, doctor checks health and calls `GET /v1/capabilities`
with the configured credentials to compare runtimes and report supported limits.
`--json` returns `version`, `runtime`, `platform` and ordered `checks`, each
with `name`, `status` (`pass`, `warning`, `fail`, `skipped`), `message` and
optional `fix`. A failed check sets exit status 1; warnings alone do not.

On a terminal, `ls`, `command list`, `sandbox stats`, `image list` and
`image inspect` use tables. Set `NO_COLOR=1` to disable styling. Redirected
output retains the existing formats, including tab-separated `ls` and image
JSON. `--json` selects structured output even in a terminal. `ls -q` prints IDs.
Only interactive `ls` requests original image references with `?display=true`;
the `image` field continues to identify the resolved image.

### Templates and one-off runs

```sh
opensbx template init                     # writes opensbx.yaml exclusively
opensbx template validate opensbx.yaml    # offline
opensbx image pull node:22-alpine
opensbx run --template opensbx.yaml -- node --version
opensbx run node:22-alpine --ttl 2m -- sh -c 'echo hello; exit 7'
opensbx create --template opensbx.yaml --memory 512MiB -e NODE_ENV=test
```

Use one local YAML or JSON document (up to 1 MiB). Specify `version: 1` and
exactly one source: `image` or `snapshot`. For example:

```yaml
version: 1
image: node:22-alpine
resources: {cpus: 2, memory: 1GiB}
ttl: 30m
env: {NODE_ENV: development}
security: {network: none, read_only: true}
```

`resources` also accepts `pids` and `storage`; `security` also accepts
`profile`, `drop_all_capabilities` and `no_new_privileges`. For
published ports use the default network and set e.g. `ports: ["3000/tcp"]`.
The template is data: no shell evaluation, host variable substitution, or
implicit image download. Both `create` and `run` accept an image or an image
template. To start a copy of a snapshot, use `create --snapshot NAME` or
`create --template PATH` with `snapshot:` in place of `image:`. Review the
source first: the copy starts immediately and its files may contain secrets.
See [snapshots and clones](snapshots.md) for inherited settings and storage limits.
Explicit flags override template settings; `-e` merges by key and `-p` replaces
the complete port list. Omit `--cpus`, `--memory` or `--ttl` to inherit a setting.
An empty value for any of these flags is an error. The daemon always enforces
its minimum profile and runtime capabilities.

`run` streams stdout and stderr, then returns the guest exit status after
removal. `--json` returns one `{exit_code, stdout, stderr}` object (UTF-8,
8 MiB total). The daemon owns cleanup on errors, disconnect, TTL expiry and
shutdown. After a crash it resumes verified removal at startup. A lost final
response does not confirm success. A normal `create` sandbox instead stops on
expiry. `run` does not support detached execution or retained command history.

### Prewarming

Prepare a fresh sandbox before the next `run` or `create`. Automatic warming
is opt-in at daemon startup. Manual reservations also work with a plain
`opensbx start`.

```sh
opensbx start --prewarm
opensbx image pull node:22-alpine
opensbx warm node:22-alpine --count 2
opensbx warm ls
opensbx run node:22-alpine -- node --version
opensbx warm rm node:22-alpine
opensbx warm rm --all
```

`warm IMAGE` waits for the requested idle count (default 1). Running it again
sets a new target. An explicit target takes priority over automatic warming
and lasts until removal or daemon shutdown. `warm ls` shows ready and target
counts, mode, network and last use. All warm commands support `--json`.

To prepare an offline sandbox, use the same security options
on the reserve and the request:

```sh
opensbx image pull node:24
opensbx warm node:24 --network none
opensbx run node:24 --network none -- node --version
```

Each image reference has one active target. A new `warm IMAGE` sets its
policy (daemon defaults if omitted). A different policy on `create` or `run`
leaves a manual target intact and uses normal creation. Automatic targets
use the daemon's default security policy.

With `--prewarm`, the daemon starts with one spare per recent image. Overlapping
creations or repeated requests faster than the measured refill time can raise
the target to **four spares per image
on Docker** or **two on Apple Container or Firecracker** for the next burst. A smaller burst
reduces the target by at most one. For example, four simultaneous Docker
requests can raise the target to four; a later isolated request brings it
down to three. Learned counts reset on restart.

When automatic targets compete for extra slots, each keeps one spare.
After at least three cold creations and three hits for a target in the
current session, the daemon favors targets with larger measured time savings.
It uses recency to break ties and to rank targets without enough samples.

Each hit consumes a fresh instance and starts the requested TTL. A miss uses
normal creation immediately. New refills wait until foreground creations
finish, then run up to two at a time. Each verified automatic spare is available
as soon as it is ready, even if another is still starting. The eight slots shared by manual and
automatic targets limit idle capacity, not concurrent user workloads.
Manual counts take priority. The daemon evicts the least recently used
automatic image when necessary. Targets do not expire with inactivity.
`warm rm` releases current reserves; later use can train the daemon again.

| Runtime | Automatic images | Idle size and assignment |
| --- | ---: | --- |
| Docker with `runc` and CPU, memory and swap limits | 3 | 0.25 CPU and 256 MiB. OpenSBX raises the limits and verifies them before assignment. Requests below either minimum use normal creation. |
| Other Docker configurations | 3 | Only the default 1 CPU and 1 GiB size is eligible. |
| Apple Container or Firecracker | 1 | The last successful eligible size for the image. A different size uses normal creation and replaces the reserve for next time. |

For example, `opensbx run node:22-alpine --cpus 2 --memory 2GiB -- node --version`
can use a smaller Docker reserve. On Apple Container or Firecracker, a new manual target starts
at 1 CPU and 1 GiB unless there is already a target for the image. Changing the
size preserves the requested manual count.

Under host memory pressure the daemon releases automatic spares and suspends
their preparation. `warm ls` shows `auto (memory pressure)` (`paused: true`
in JSON). Automatic warming resumes after 30 seconds of normal readings.
Manual targets and assigned sandboxes are unaffected. Running reserves can
keep Docker Desktop's Resource Saver from stopping its VM. Use `opensbx warm
rm --all` to release all reserves.

The image reference, pinned OCI content and effective security policy must
match. Published ports, [managed volumes](volumes.md) and creation environment
overrides bypass prewarming.
Docker images declaring `VOLUME` also bypass prewarming to avoid creating
unused anonymous volumes. Other requests,
including snapshot restores, follow normal creation. Prewarming starts real
containers or VMs. The image's startup code can run before a request arrives
and can access the network under `network: default`. No image is pulled implicitly.

```sh
opensbx warm history ls      # Show the preference and remembered images
opensbx warm history off     # Disable learning across restarts, keep session warming
opensbx warm history on      # Enable persistence again
opensbx warm history clear   # Forget images without changing the preference
opensbx warm metrics --json  # Creation times and reserve hits and misses
```

History is enabled by default and scoped to the runtime's execution database.
It remembers up to three eligible default-policy image references, digests, isolation
defaults, idle sizes and use times, never command arguments, injected environment values
or sandbox contents. `off` preserves previous entries for explicit inspection
but prevents automatic replay and recording. `clear` leaves live reserves
alone. On the next `--prewarm` start, eligible entries are prepared in the
background from scratch, up to the runtime's automatic image limit.
Changed or missing images and incompatible isolation settings are skipped.
If the latest image was removed or retagged, Apple Container and Firecracker
try the next most recent eligible image. A plain start never replays history.

`opensbx warm metrics` (`GET /v1/warm/metrics`) lists the 64 most recently
used image digests for this runtime. Each entry counts successful image
allocations, including one-off runs, and reports mean provisioning time in
milliseconds. Private fills, workspaces, snapshot restores and clones are
excluded. A hit consumes a reserve. A miss is an eligible request with
automatic warming or a matching manual target that used cold creation.
Requests that bypass warming count only toward creations and mean time.
Aggregates survive sandbox removal and restart, even without `--prewarm`.
`warm history off` freezes them and `warm history clear` deletes them.

The same reserves serve REST and MCP creation and one-off runs. Authenticated
REST controls: `GET /v1/warm`, `POST /v1/warm` with `{"image":"node:22-alpine","count":2}`
and an optional `security` object as in sandbox creation,
`DELETE /v1/warm` with `{"image":"node:22-alpine"}` or `{"all":true}`,
`GET /v1/warm/history` and `POST /v1/warm/history/{on|off|clear}`.

### Interactive sessions

```sh
opensbx exec -it "$SANDBOX_ID" -- sh
opensbx run -it node:22-alpine -- sh
printf 'hello\n' | opensbx exec -i "$SANDBOX_ID" -- cat
```

`-i` connects stdin; `-t` requests a pseudo-terminal with merged stdout/stderr
and terminal resizing (80×24 if no local terminal). Use `-i` alone for binary
pipes. When input ends (immediately with `-t` alone), OpenSBX sends terminal
EOF, flushing a partial line first. This assumes canonical mode with Ctrl+D
as EOF and Ctrl+V as literal-next (`VLNEXT`). A final unpaired Ctrl+V is
delivered as a literal Ctrl+V before EOF. Raw mode and custom terminal
settings can deliver the EOF control bytes as data.
These flags exclude `--json`, `--quiet` and `--detach`. With `-it`,
Ctrl+C travels through the terminal to the guest. This direct session has no
retained command ID, log replay or separate signal helper. Disconnecting from
`exec` closes the attachment; it does not guarantee the guest process stopped.

### Sandbox lifecycle

```sh
opensbx create node:22 --port 3000 -p 8080/tcp --ttl 15m --memory 1GiB --cpus 2 -e NODE_ENV=development
opensbx sandbox stop "$SANDBOX_ID"
opensbx sandbox start "$SANDBOX_ID"
opensbx sandbox restart "$SANDBOX_ID"
opensbx sandbox pause "$SANDBOX_ID"
opensbx sandbox resume "$SANDBOX_ID"
opensbx sandbox renew "$SANDBOX_ID" --ttl 30m
opensbx sandbox stats "$SANDBOX_ID"
opensbx sandbox network "$SANDBOX_ID"
```

Create supports repeatable `--port/-p` (guest ports 1–65535, optional `/tcp` or
`/udp`) and `--env/-e KEY=VALUE`. The backend assigns host ports and enforces its
own limits. Apple Container supports guest ports 2–65535.
`--ttl` uses Go durations such as `30s`, `15m` or `2h`, must resolve to whole seconds
and fit the duration/integer range. Create `0s` uses the backend default; renew
requires a positive TTL and returns HTTP 409 for a stopped sandbox.
`opensbx inspect TARGET` includes `created_at` (public assignment), `prewarmed`,
`initial_resources` (CPU and MiB), `initial_ttl_seconds`, and
`provisioning_duration_ms` (service entry to publication, excluding upload
staging and idle reserve time). `last_started_at`, `last_stopped_at` and
`stop_reason` (`manual`, `ttl_expired` or `shutdown`) describe the last
confirmed management transitions. Recovery records confirmation time.
Apple Container does not supply a native stop time; `finished_at` can use
the persisted stop observation for a stopped sandbox across daemon restarts.

`source_type` is `image`, `workspace`, `snapshot` or `clone`. Inspect a
restored sandbox's `parent_snapshot_id` or a clone's `cloned_from` for
lineage. Workspace metadata includes the guest destination, normalized tar
size in bytes, its SHA-256 digest and the optional client-reported commit.
The digest identifies the uploaded archive, not the live guest filesystem.
Host paths, source URLs and archive contents are excluded from this record.

`inspect` also reports `activity.commands` (including running commands),
`failed_commands` (known nonzero exits), and `active_time_ms` (wall time
across managed starts, restarts and stops, including pauses). This is an
estimate: an unobserved exit can leave the last interval uncounted.
`peak_memory_bytes` is the largest observed memory usage across sessions.
It is absent until sampled. There is no periodic sampling.

### Events and session history

```sh
opensbx events                    # Recent events across this runtime
opensbx events frontend --json    # Sessions, events and pending work
opensbx events --follow           # Snapshot and live updates
opensbx events frontend -f --json # One JSON object per line
```

`opensbx events` and `opensbx sandbox events` share one handler. Without a
target the snapshot shows the latest 128 runtime events. Following starts
with that same window and optionally filters by the resolved public ID.
Direct attachments and one-off runs record a confirmed exit without a command
ID, argument list, or output. Failed observation does not imply completion.

`GET /v1/events` returns JSON. Send `Accept: text/event-stream` for SSE.
Resume with `Last-Event-ID` from the same runtime and data directory. IDs
increase in commit order. A cursor outside the replay window returns HTTP
410. A subscriber falling behind receives a stream error and must take a
fresh snapshot. The CLI retries interrupted reads with bounded backoff.
Warnings are scheduled 60 seconds before expiry, immediately for shorter
TTLs. Renewal replaces the scheduled warning. SSE skips superseded warnings
with an ID-only frame. Historical JSON retains their original `expires_at`.

`opensbx events TARGET [--json]` shows the most recent 128 creations,
starts, restarts, stops, renewals, command results and snapshot publications
in commit order. JSON includes the last 128 sessions, starting at public
assignment or a confirmed start or restart. Each includes command and failure
counts. A confirmed end includes its reason, time and duration in milliseconds.
An unobserved end has no invented timestamp or duration. Event durations
measure individual operations. A pending operation appears separately with its creation time,
failed recovery count, last failed attempt time and sanitized error category.
Durations for lifecycle operations include time spent awaiting recovery.
Use `GET /v1/sandboxes/{id}/events` or the `sandbox_events` MCP tool for
these per-sandbox records. Removal clears them. A separate runtime history
retains up to 4,096 events including removals. `opensbx doctor` reports the number of
pending and retrying operations and the age of the oldest intent via the
authenticated capabilities response. A pending operation may still be in flight.

Read the most recent session with `opensbx events frontend --json | jq '.sessions[-1]'`.
`memory_mib` is the allocation. `peak_memory_bytes` is the largest observed
usage and can miss short spikes. `cpu_ns` is cumulative CPU time across
cores; `rx_bytes` and `tx_bytes` count received and transmitted bytes.
`sampled_at` timestamps the latest observation. Unsupported counters are
omitted. A measured zero is returned as `0`.

`sandbox stats` refreshes the observation. OpenSBX also attempts a sample
before a managed stop or restart. A fresh boot includes runtime startup
costs. A prewarmed sandbox subtracts counters taken at handoff; if that
baseline is unavailable, the affected counters stay absent. Firecracker
uses guest-wide CPU time and `eth0` traffic; older guest kits can report
memory only. These measurements can differ between runtimes.

Apple Container reads cumulative counters directly from its local XPC service
at handoff, stop and restart. Only explicit `sandbox stats` needs the CLI's
CPU utilization interval (about two seconds on 1.7.1). For TTL expiry, a
cancellable read starts 400 ms early and never holds up the timer.
Short TTLs, shutdown or an unavailable runtime can leave only an earlier
observation or none at all.

### Resource limits

Memory requires explicit units: `MiB/GiB/KiB` are binary,
`MB/GB/KB` decimal, `B` bytes. The result must be an exact whole MiB within 0–8192
(for example, `1GiB` = 1024 MiB; `512MB` is not an exact whole MiB and is rejected).
Backend memory fields are MiB despite historical “MB” labels. `--cpus` accepts
finite values from 0 to 4. Zero resource values use backend defaults.
Docker requires at least 0.01 CPU and 6 MiB for explicit positive limits.
Apple Container and Firecracker require whole CPUs.

**Daemon versus resource:** root `opensbx start` and `opensbx stop` only control
the server, never a sandbox based on argument count. `sandbox start/stop TARGET`
control a sandbox. No arguments still runs the foreground server; standalone
server flags such as `opensbx --runtime docker --addr 127.0.0.1:18089` also
run in the foreground. Use two dashes for long options and one for documented
short options. Guest arguments after the literal `--` pass through unchanged.

### Commands, output and interruption

```sh
opensbx exec "$SANDBOX_ID" --cwd /tmp -e MODE=demo -- node -e 'console.log(process.env.MODE)'
COMMAND_ID=$(opensbx exec "$SANDBOX_ID" --detach --quiet -- node -e 'setTimeout(() => {}, 30000)')
opensbx command list "$SANDBOX_ID"
opensbx command inspect "$SANDBOX_ID" "$COMMAND_ID"
opensbx logs "$SANDBOX_ID" "$COMMAND_ID"  # add --follow to observe until exit
# Optional: requires backend support for a verified guest process identity
opensbx command kill "$SANDBOX_ID" "$COMMAND_ID" --signal TERM
opensbx command wait "$SANDBOX_ID" "$COMMAND_ID"
```

`command list` returns up to 50 commands by default. To continue,
copy `next_cursor` from the JSON result into `--cursor`
on the next call. The terminal table also prints the continuation flag.

```sh
opensbx command list "$SANDBOX_ID" --limit 50 --json
opensbx command list "$SANDBOX_ID" --cursor "$NEXT_CURSOR" --json
```

REST uses `GET /v1/sandboxes/{id}/cmd?limit=50` followed by
`GET /v1/sandboxes/{id}/cmd?cursor={next_cursor}`. A limit of 1–200 is
valid; a cursor alone selects 50 commands. Stop when `next_cursor` is absent.
Use a cursor only with the same sandbox. Results are oldest first, with
command ID breaking ties. Each page reads current data: new commands after
the cursor can appear, and earlier entries are never repeated.

Foreground exec streams guest stdout/stderr to the corresponding local streams,
waits for a confirmed exit code and exits with the guest's status, including failure.
`--detach/-d` returns details immediately. `--cwd` selects the guest working directory.
Docker requires an existing absolute guest directory. Apple Container handles
relative and missing paths according to its native working-directory behavior.
Omit `--cwd` to use the image default. Repeat `--env/-e` to override inherited
variables for this execution, including empty values. On Apple Container,
`exec -i` with overrides uses the guest's `/bin/sh`, as do monitored and TTY
commands. Apple Container limits a command to 64 KiB and 1024 entries total,
counting the executable, arguments,
explicit working directory and `KEY=VALUE` entries with their NUL terminators.
`command wait` also returns the confirmed guest status. Kill
defaults to TERM and accepts familiar names (with or without `SIG`) or POSIX numbers
1–64. Names use Linux guest signal numbering rather than host numbering.

**Safe signaling:** `command kill` and the foreground Ctrl+C SIGINT request target
only the selected guest process, not matching argv, a process group or all its
descendants. Docker probes `/bin/sh` builtins and readable `/proc` before each
payload (five-second probe budget, no permanent capability cache). On supported
images such as normal node/Alpine images, an internal wrapper records its guest
PID/start-time before `exec` replaces it with the requested program. A bounded
nonce-validated initial stderr preamble is stripped; all subsequent guest stderr
and all stdout are preserved. The signal helper verifies the guest start-time
again and uses builtin `kill` for that single positive PID. Docker's ExecInspect
host PID is a startup acknowledgment only, never a guest signal target.

Confirmed missing prerequisites use the original direct argv instead: shell-free
images still run, but signaling that command reports an unsupported capability.
Timeouts, native failures and invalid protocol responses **do not** silently fall
back. Once a wrapped payload starts, protocol failure never re-executes it. Identity
readiness and each signal helper have five-second budgets (earlier caller deadlines
win). Failed signaling remains fail-closed; the command can still be running.

The wrapper preserves requested argv (including empty/quoted/newline/dash arguments),
cwd, original stored command metadata and exportable environment values. Scratch
calculations are in subshells so exported `stat`, `rest` and `start` are not overwritten.
`ENV`/`BASH_ENV` hooks are disabled for internal shell startup and restored as data
before the payload: hooks execute only when the requested program would invoke them.
To avoid altering explicitly configured shell-owned/readonly values, environments
containing `PWD`, `SHLVL`, `_`, `SHELLOPTS`, shell-specific `BASH*` (except `BASH_ENV`),
`ZSH*`/`KSH*`, or other special shell state such as `UID`, `PPID`, `RANDOM` and
`PIPESTATUS` execute directly without signal support. Non-exportable environment keys
also use direct execution. Shell-created variables not explicitly configured are
not a byte-for-byte environment snapshot guarantee. No external guest utilities
or host-native helpers are installed or required.

Firecracker's agent captures a guest pidfd and verifies the process start time
before signaling. Apple retains its guest identity handshake. Docker and Apple's `/proc`
start-time checks narrow but do not eliminate the guest-local check-to-kill/PID-reuse
race; they are not a host isolation guarantee. After refusal/failure, inspect/wait
explicitly or choose a sandbox lifecycle action deliberately, never as an automatic
fallback. Canceling observation or the helper never cancels the payload; canceling a
helper response cannot undo a signal that was already delivered.

New management commands default to readable output. `--json` returns structured
API-shaped output; foreground exec returns **one** final `{command,stdout,stderr}`
object even for nonzero guest exits, without raw log chunks. `--quiet/-q` prints
only IDs for create, clone, sandbox ensure/list, snapshot create/ls, volume and
volume version create/ls, and detached exec. `--json` and `--quiet` are
incompatible; foreground exec cannot be quiet. Diagnostics go to stderr.

Ctrl+C on an owned foreground exec cancels observation and makes a bounded,
best-effort SIGINT request only for that command, then exits 130. The CLI reports
the command ID and does not claim termination is confirmed. Inspect or wait again
if needed. Ctrl+C on `command wait` or `logs --follow/-f` only detaches observation;
it does not signal another process, stop the sandbox or stop the server. Transport
failures detach without automatically retrying execution. A wait stream ending
without an exit code is an error, never success. Long observation streams have no
whole-request timeout. Ordinary synchronous HTTP operations have a **five-minute
total budget**, including cold native create/start/restart; an earlier caller
deadline still wins. Connection establishment is limited to **five seconds**,
stream response headers to **ten seconds**, and SIGINT cleanup to **three seconds**.
A lost mutation response reports an **uncertain outcome**, preserving the network
or timeout cause: inspect resources/command history before retrying. It does not
mean the daemon is unavailable, and the CLI never retries the mutation. After
confirmed completion, a log stream that fails to close within
five seconds produces an honest observation error.

If the daemon loses track of a command before confirming its exit, `command list`
shows `unknown` in a terminal. The JSON history marks the entry `"unobserved":true`
and omits the unconfirmed exit code. The process may still be running.

Logs default to a snapshot; `--follow/-f` consumes retained NDJSON records.
`--json --follow` is rejected (use a JSON snapshot or raw follow). Logs exist only
while the current server retains them; history surviving a restart does not imply
old logs remain available. Retention is bounded **per command, per stream**:
Docker retains a **1 MiB tail each of stdout and stderr**, and Apple and Firecracker a **256 KiB
tail each**. Docker normally evicts completed in-memory commands after five minutes;
Apple and Firecracker retain up to 128 tracked commands and can evict completed ones to make room.
Snapshot endpoints return only these bounded tails, not a promise of complete
history; an overwritten tail can begin inside a multibyte character. A snapshot
containing invalid UTF-8 fails with `INVALID_OUTPUT` (HTTP 422).

Streaming emits available text promptly, including carriage-return progress and
final unterminated text, in chunks of at most **32 KiB**, carrying only incomplete
UTF-8 suffixes. Every successful text frame is valid UTF-8. Initial attachment after
history loss or an active reader falling behind produces an explicit **truncation
error**, not a silent jump to a tail. Source failures also produce error records.
The CLI detaches with a failed observation instead of claiming exit 0 with full
logs or emitting successful/partial foreground JSON. Readers are closed and joined
on cancellation, source failure or downstream write failure.

Foreground `--json` captures at most **8 MiB TOTAL** of stdout plus stderr (UTF-8
bytes, not characters). Exactly 8 MiB is accepted. Exceeding it cancels observers
and fails with the command ID and inspect instructions, without signaling the
guest, emitting partial JSON or pretending Ctrl+C occurred. Use raw streaming for
larger output, and attach early enough to avoid overrunning the runtime retention.
The client independently bounds each **encoded NDJSON record to 1 MiB** for both
logs and wait streams. Before starting a tracked command, REST and MCP check that
its name, arguments and working directory fit a wait record with JSON escaping,
IDs, timestamps and exit code. This applies to detached commands too.
Oversized/malformed records are observation errors.
For binary streams and PTYs see [interactive sessions](#interactive-sessions).

Human metadata and diagnostics escape terminal controls (including ESC/OSC and
invisible formatting), so hostile names/argv/URLs cannot execute terminal effects.
JSON preserves the original values with JSON escaping. **Raw exec/log stdout/stderr
and file reads remain exact guest data** and can contain terminal controls; redirect
them to a file or use JSON when the producer is untrusted.

### Text files

```sh
printf 'hello\n' | opensbx file write "$SANDBOX_ID" /tmp/message.txt
opensbx file write "$SANDBOX_ID" /tmp/script.js --input ./script.js
opensbx file read "$SANDBOX_ID" /tmp/message.txt > ./message.txt
opensbx file list "$SANDBOX_ID"          # defaults to /
opensbx file list "$SANDBOX_ID" /tmp
opensbx file remove "$SANDBOX_ID" /tmp/message.txt
printf '' | opensbx file write "$SANDBOX_ID" /tmp/empty.txt
```

Guest paths must be valid UTF-8 for all file operations, including transfers.
Invalid paths return `BAD_REQUEST` (HTTP 400) before the guest is accessed.
Write consumes exact UTF-8 text, including empty text, from redirected stdin or
explicit `--input PATH`. An empty `--input` path is rejected before reading stdin.
Interactive terminal stdin is rejected with a usage example. Read returns exact
unadorned text without adding a newline. Directory listings preserve newline/tab layout but visibly escape
ESC/OSC and other harmful controls; `--json` retains the wrapper and original text
for both read and list. Invalid UTF-8 in either response results in
`INVALID_OUTPUT` (HTTP 422). Use [push and pull](#binary-files-and-directories) for
binary data or recursive copying.
On Docker and Apple Container, reading or listing a missing path returns
`NOT_FOUND` (404). Reading a directory, listing a regular file, or writing to
a path ending in `/` returns `BAD_REQUEST` (400). File operations require a
running sandbox (`CONFLICT`, 409). Removing an absent path succeeds.
Remove uses backend deletion semantics (directories may be removed recursively);
review the guest path first.

### Binary files and directories

```sh
opensbx file push "$SANDBOX_ID" ./project /tmp/project
opensbx file pull "$SANDBOX_ID" /tmp/project ./project-copy
```

Use a clean absolute guest path and a **new** destination. A directory copies
its contents to that exact destination. The local destination parent must
exist. A guest needs `/bin/sh`, `tar` and ordinary Unix file utilities.
The CLI reports progress on terminal stderr; `--json` returns a completion
record. Only regular files and directories are supported. Links, path
traversal, special files and conflicting entries fail. If two directory names
refer to the same directory on the local filesystem (for example, `Docs` and
`docs` on a case-insensitive volume), `pull` fails before publishing the copy.

Single-file `push` sets mode `0755` if any executable bit is set, otherwise
`0644`. This can widen access to private files. Use a directory transfer to
carry individual file permissions in the archive.

Transfers are bounded to 1 GiB (including tar overhead) and 30 minutes.
A directory can contain up to 10,000 archive entries, with at most 64 path
components and 4,096 bytes per relative path. The enclosing directory in a
download is checked separately. The guest and local filesystem may impose
shorter path limits.
Allow temporary disk space for staging. The daemon shares 1 GiB of staging
space across up to four simultaneous uploads.

### Completion

Generate scripts explicitly and load them yourself; no shell configuration is edited:

```sh
# Bash, with bash-completion helpers loaded by your shell
source <(opensbx completion bash)

# Zsh, after completion initialization
autoload -Uz compinit && compinit
source <(opensbx completion zsh)

# Fish
opensbx completion fish | source
```

These commands emit Cobra's native shell generators (not custom scripts) and never
install shell configuration. Bash's generator uses the standard bash-completion
helpers; load the bash-completion package supplied by your system first if needed.
Zsh setup still requires `compinit`; Fish can load the emitted script directly.

Completion derives commands/options from the Cobra tree and uses native dynamic
providers. Resource hints are
read-only, sanitized and best-effort with a 300ms budget against the configured
loopback endpoint; no server is started when offline. Guest paths and command-ID
prefix completion are not inferred. Suggestions respect the typed prefix; no
resource query occurs after guest `--`. Native `__complete` responses include
shell directive records and are an internal protocol, not stable CLI data output.

## Images

The `opensbx image` commands manage OpenSBX's shared local OCI catalog and need
neither a running server nor a runtime. Use `--json` or redirect list/inspect
to retain the original JSON; pull/import/export/remove retain their standalone syntax:

```sh
opensbx image pull node:22
opensbx image list
opensbx image inspect node:22
opensbx image export --output node.tar node:22
opensbx image import --reference node:22 node.tar
opensbx image remove node:22
opensbx image remove node:22 --force
```

For an offline machine, import an OCI layout archive. Docker legacy `save` archives
are not OCI archives. Set `OPENSBX_DATA_DIR` or use `--data-dir` to share a
non-default image catalog with the server. See `opensbx image help` for options.
Commands accept `--data-dir` and `--platform linux/arch[/variant]` (default
`linux/<host architecture>`). Import accepts `--reference`; export requires
`--output` and optionally `--all-platforms` (fails if any required blob is missing).
Flags may precede or follow positionals; `--` ends flag parsing. Remove `--force`
only ignores a missing catalog reference, never deletes native images or pinned
blobs. Pull is always explicit; create never downloads or starts a runtime.

## Configuration

| Setting | Default | Purpose |
| --- | --- | --- |
| `ADDR` / `--addr` | `127.0.0.1:18089` | Loopback address for API and sandbox URLs |
| `OPENSBX_DATA_DIR` / `--data-dir` | `~/.local/share/opensbx` | Image catalog and runtime state |
| `LOG_FILE` / `--log-file` | `opensbx.log` | Server log file |
| `API_KEY` | automatic | Override the generated management token on the daemon and CLI |
| `--runtime` | Docker | `docker`, `container` (Apple) or `firecracker` (Linux KVM) |
| `--isolation` | `default` | `gvisor` requires Docker with `runsc` registered; guest writes may disappear on stop |
| `--minimum-profile` | `compatible` | `restricted` requires every existing and new sandbox to meet that profile |

Use `127.0.0.1:<port>` or `[::1]:<port>`; wildcard addresses are rejected.
The daemon generates `api.key` in its data directory and the CLI reads it
automatically unless you supply `API_KEY`. For a custom directory, export
`OPENSBX_DATA_DIR` once or pass the same `--data-dir` to management commands.
Keep the directory private to the local user, on a local filesystem, and
back it up with the server stopped.

Management uses `--addr`/`ADDR` (default `127.0.0.1:18089`), with a nonzero port and
a numeric loopback IP, including `[::1]:18089`. The client sends the key as a
Bearer token, bypasses environment HTTP proxies and refuses redirects so the token
cannot escape to another endpoint. Endpoint errors identify the selected address;
custom ports must match the server. There is no remote/cloud mode, automatic
retry of mutations, automatic image pull or server startup. Only the server owns
runtime connections, SQLite locks, recovery and TTL management.

## API and MCP

Direct REST and MCP clients must send `Authorization: Bearer <key>`.
See [management authentication](security.md#management-authentication) for
the key location, a curl example and rotation instructions.

See [agent workflows](mcp.md), [snapshot endpoints](snapshots.md) and
[gVisor isolation](gvisor.md) for runtime-specific capabilities.

- Interactive REST API: `http://localhost:18089/swagger/index.html`
- MCP endpoint: `http://localhost:18089/v1/mcp`
- Health check: `http://localhost:18089/v1/health`

The MCP server also exposes `opensbx://docs/quickstart` and
`opensbx://docs/how-it-works` resources to connected clients.

`POST /v1/runs` accepts `{"sandbox":{"image":"node:22"},"exec":{"command":"node","args":["--version"]}}`.
It streams NDJSON records with `type: stdout|stderr` and base64 `data`, ending
with `type: exit` and `exit_code` after cleanup, or `type: error` and `error`.
MCP `sandbox_run` takes `image`, `command` and optional `args`, `cwd`, `env`,
`ports`, `timeout`, `security` and `resources`, returning the bounded JSON result.

Upgrade `GET /v1/sandboxes/{id}/terminal` or `GET /v1/runs/terminal` to WebSocket
using the same Bearer header. Within 10 seconds send one text message such as
`{"type":"start","interactive":true,"width":80,"height":24,"exec":{"command":"sh"}}`
(1 MiB maximum). Include `sandbox` only for runs. Omit both dimensions for
non-PTY. Send binary stdin in chunks up to 32 KiB, `{"type":"eof"}` to close
input and `{"type":"resize","width":100,"height":30}` for size changes.
Binary output starts with byte 1 (stdout) or 2 (stderr); the final text message
uses the same exit/error format as runs.

`PUT /v1/sandboxes/{id}/files/transfer?path=...` accepts `application/octet-stream`
(optional `executable=true`) or `application/x-tar` under the separate binary
limits above, with a 30-second idle read timeout. `GET` returns untrusted tar;
require the `X-OpenSBX-Transfer-Status: complete` trailer and validate before
publishing. MCP `file_push` takes `sandbox_id`, `path`, `format` (`binary`
or `tar`) and `data_base64`. `file_pull` takes `sandbox_id`, `path` and returns
base64 tar. MCP transfers have a 4 MiB decoded ceiling; the encoded request
limit below further restricts uploads.

REST endpoints that accept JSON expect a single document, with only whitespace
after it. REST and MCP reject malformed UTF-8 and unpaired UTF-16 surrogate
escapes with HTTP 400 before dispatch. A literal U+FFFD is valid.

REST and MCP JSON management request bodies are limited to **1 MiB** and must finish
reading within **10 seconds** before dispatch. The limit includes JSON escaping
and envelope fields, so `file write` may accept less than 1 MiB of text.
Oversized bodies return HTTP 413; read
timeouts return 408 and other body-read errors return 400. Accepted bytes and
request context are preserved. This read deadline is cleared after body reading;
it does not limit response streaming or sandbox reverse-proxy requests. MCP
metadata logs sanitize controls/whitespace and bound method batches, paths and
client IPs; request bodies are not logged.

The global HTTP access logger also quotes, escapes and bounds method, path/query,
client IP and private error metadata, including requests rejected by authentication
before MCP middleware runs. Access log lines are at most **2048 bytes**, including
their trailing newline, and do not use terminal colors. Status and duration remain
available; request bodies and headers are not included.

## Existing installations

OpenSBX uses only `runtimes/<runtime>/sandbox.db` under the selected data
directory. It ignores databases in the working directory. At startup, OpenSBX
checks both the schema version (5) and the database structure. It rejects
incompatible execution databases without migrating or deleting them.

Use a local filesystem with SQLite shared-memory locking. The execution
database uses write-ahead logging (WAL). Keep `sandbox.db`, `sandbox.db-wal`
and `sandbox.db-shm` together when present. After a crash, leave them in
place for recovery. Copying only the main file can lose committed changes.
Stop the daemon and close other database readers before copying or restoring
the entire data directory. Keep backups private.

Before upgrading, stop or remove sandboxes with the version that created
them, stop the daemon and back up the data directory. To start fresh, use
a new directory for both the daemon and the CLI:

```sh
export OPENSBX_DATA_DIR="$HOME/.local/share/opensbx-new"
opensbx start --runtime docker
```

The new directory has its own image catalog and credentials. Pull or import
images again. The daemon cannot manage sandboxes from another directory.
