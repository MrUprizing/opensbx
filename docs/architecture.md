# Architecture

```text
REST / MCP models
        |
internal/api: transport and domain conversion
        |
internal/service: application policy
        |
internal/sandbox: runtime, process, filesystem and cache contracts
        |
internal/runtimeio: native IDs, ownership and runtime records
        |
Docker engine client, Apple container CLI or Firecracker launcher + vsock
```

```text
Same opensbx binary: CLI shortcuts / resource groups
        |
internal/cli: shared metadata, argument validation, rendering and observation
        |
internal/client: authenticated, redirect-free, proxy-free loopback HTTP
        |
internal/api -> service -> runtimeio -> selected runtime (server process only)

Standalone image CLI -> internal/images (no server/runtime required)
```

## Boundaries

- `models` defines the public REST/MCP JSON contract. Domain and runtime packages
  use their own types; HTTP DTOs stay at the API/client/CLI transport edges.
- `internal/cli` constructs a fresh Cobra command tree per invocation, with native
  command groups, persistent/local pflag bindings, contextual help and completion
  generators/providers. Separate shortcut/group nodes share operation handlers.
  Exec and run split argv with ArgsLenAtDash and preserve every guest value after `--`.
  It resolves names/unique ID prefixes
  once, renders human/JSON/quiet output and coordinates cancellable observations.
- `internal/client` performs local HTTP operations without importing service,
  runtime or database packages. It validates loopback IP/port, bypasses proxies,
  refuses redirects and never automatically retries mutations. Ordinary requests
  have a five-minute total/header budget; connection establishment is bounded to
  five seconds. Wait/log streams have a separate ten-second header budget and
  caller-controlled body lifetime. Connections are single-request so Transport
  cannot implicitly retry a mutation on a stale reused connection. Lost mutation
  responses retain a sanitized underlying cause and report uncertain outcome
  rather than implying no work ran.
- The daemon owns runtime mutations, SQLite locks, recovery and TTL. `doctor`
  can independently probe local runtime status with a bounded read-only check.
  Management never starts a server or pulls an image implicitly. Root
  start/stop remain daemon operations; sandbox start/stop are HTTP resource operations.
- `internal/template` parses versioned YAML or JSON locally. The CLI applies
  explicit flag overrides before submitting the ordinary creation options.
  The daemon enforces isolation and resource limits regardless of their source.
- `internal/cli` checks flag arity before parsing so a missing value cannot
  consume the literal `--`. `exec` and `run` use Cobra's `ArgsLenAtDash` to
  pass guest arguments through unchanged.
- Daemon hooks are injected by `cmd/api`, so the Cobra CLI owns root start/stop
  and foreground flag parsing without importing runtime/service constructors.
  Hooks receive typed configuration. Only a background launch serializes
  options into child arguments. Offline image operations mount their own Cobra subtree.
- Native completion providers account for pinned Cobra/pflag's double-parse
  separator metadata: execution uses ArgsLenAtDash, while completion guards capture
  only the actual completed literal-separator boundary. No server query occurs
  during help/script generation or after guest arguments begin.
- `internal/terminaltext` escapes untrusted human metadata/diagnostics without
  changing raw guest streams, file reads or JSON values. Directory layout retains
  newline/tab but cannot introduce terminal escape effects.
- `internal/service` owns application policy and sandbox creation compensation.
- Workspace creation stages a bounded, normalized tar before provisioning.
  The CLI resolves sources locally; REST and MCP accept bytes only. An upload
  uses a fresh guest, bypassing warm claims. Only the creation lease may start
  the fixed guest transfer while the matching live and durable create attempts
  agree. The existing absolute deadline covers transfer and adoption. Public
  inventory and ID lookups exclude unadopted owners, including failed creations
  converted to delete intents. Startup rolls back an interrupted creation.
- `Service.Run` marks ownership ephemeral before native adoption. Completion,
  stream cancellation, expiry and shutdown converge on the same verified
  deletion path. Startup turns interrupted runs into durable delete intents
  before admission; ordinary owners retain stop-only expiration. An exit event
  follows successful cleanup, never just stream EOF.
- Direct sessions carry binary streams and optional window changes. They bypass
  retained text logs and never infer a guest PID. The API tracks upgraded
  sockets separately from HTTP shutdown. Transfers use guest processes with
  fixed positional arguments; `internal/transfer` repacks directory uploads
  and extracts downloads under a private `os.Root` before publication.
- `internal/sandbox` defines the interfaces implemented by the runtime adapters.
- `internal/runtimeio` translates public IDs into native references and keeps
  adapter-specific persistence details out of the service.
- `internal/images` manages a shared OCI catalog independent of the selected
  runtime's native image cache.
- `internal/firecracker` owns private ext4 clones and per-sandbox VMMs. The
  daemon calls `cmd/fchost` for privileged setup and cleanup. `cmd/guest`
  runs as PID 1 in the microVM; `internal/guestprotocol` frames command,
  file and stats operations over vsock. See [the host boundary](firecracker.md).

When adding behavior, start at the layer that owns it: HTTP or MCP conversion in
`internal/api`, shared policy in `internal/service`, runtime-specific behavior in
the relevant adapter, and OCI image operations in `internal/images`.

## Invariants

- The public REST/MCP contract is independent of native runtime identifiers.
- `internal/service` resolves the daemon minimum, requested profile, overrides
  and runtime capabilities before materialization. Runtime adapters translate
  the resulting value, check the native configuration and persist the versioned
  policy with ownership in SQLite. Lifecycle operations reuse that policy, never
  current defaults. See [security](security.md).
- `internal/localauth` creates a [private key](security.md#management-authentication)
  under the server lock unless `API_KEY` overrides it. A separate lock identifies
  the live listener. The CLI checks that lock before reading the key and again
  after connecting, before sending headers.
- REST management and MCP share one bounded request reader after Bearer
  authentication. Its deadline applies only to reading the management body.
  The app reverse proxy is selected outside the management router.
- Each runtime opens `runtimes/<runtime>/sandbox.db` under the data directory.
  An empty database acquires its schema, application ID and version atomically.
  Startup rejects incompatible state without migrating it.
  Pre-release databases without automatic snapshot metadata or with a network
  constraint including `allowlist` are incompatible. Use the previous binary to
  clean up its guests before switching, keep the old state and select a
  fresh `--data-dir`.
- Ownership records require public and native IDs, runtime, attempt token,
  security policy and, for Docker, isolation. Native lookups never fall back
  to a public key. Listing native resources does not adopt them.
- Sandbox creation retains a bounded compensation/recovery path if adoption fails.
- Create, start, restart, stop and delete use durable, runtime-scoped operation
  intents before native mutation. This is recoverable orchestration, not a
  distributed transaction.
- Ownership and command history are deleted together. Command registration shares
  the sandbox's lifecycle lock with removal; provenance updates cannot recreate a
  deleted owner or overwrite its expiration.
- App-host routing happens before path routing; a sandbox URL cannot reach
  management API or MCP routes.
- The image catalog is separate from runtime caches. Pull/import validate OCI
  content before publication; retagging cannot redirect an already-resolved image.
- Each caller validates its local image. Overlapping materializations on the
  same adapter can share one in-flight native export verification only when
  root, manifest, config and platform match. Each gets a separate prepared
  handle. A canceled initiator lets live waiters retry with their own source.
  Later requests require a fresh export. Docker hashes the full
  stream and reuses layer verification only for identical bytes, source manifest,
  config and platform (up to 64 proofs per client). A miss checks the exported
  config and ordered expanded layer hashes. Apple loads only on a confirmed
  local miss. It verifies the exported OCI graph, selected manifest and config
  against the validated source. Matching compressed blobs need no second
  expansion. Native index IDs alone never prove content identity.
- Registry requests validate destinations and do not forward credentials across
  hosts. Custom cross-origin token/CDN services fail closed by default.
- `internal/snapshots` reserves SQLite metadata before exporting a stopped
  sandbox under the native lifecycle lock. `internal/images` rebuilds a private
  single-layer OCI graph using the pinned base config, never native environment
  or ownership labels. Only verified graphs become visible. The daemon removes
  unfinished captures, direct-clone staging and unpublished snapshots on startup
  under the execution DB lock. In-flight restores pin their immutable ID until
  provisioning returns. See [filesystem snapshots](snapshots.md).
- With automatic capture enabled, the stop intent records the trigger and
  evidence that the sandbox was running before native mutation. Stop completion
  clears the deadline and queues the generation on its owner in one transaction.
  The worker starts after recovery and profile validation. Publication checks
  the owner, generation and attempt, then retires eligible versions in the
  same transaction. Removing the latest version selects the previous published
  automatic copy for protection. Filesystem cleanup follows commit.
- For [volumes](volumes.md), SQLite reserves every attachment inside the
  sandbox create transaction. A partial unique index enforces one writer.
  Adoption preserves the reservation; confirmed rollback or removal releases
  it. A version reserves an unpublished child row before checking the native
  writer state. This blocks fresh writers, starts and restarts until the copy
  is published or discarded. Native volume operations run outside transactions.
  Startup reclaims unpublished storage by ID and ownership token. The new
  tables require a fresh execution database; clean up with the previous binary
  and keep existing state intact when changing `--data-dir`.

## Command identity and bounded observations

Docker command creation probes shell builtins and readable `/proc` with a five-second
bounded helper before starting a payload, without a permanent capability cache.
Confirmed absence retains direct original argv with command-specific unsupported
signals; native errors/timeouts are not absence and abort before payload creation.
Positive capability selects an optional constant-source wrapper, retaining original
persisted metadata/cwd/argv. Its first stderr record has a nonce/guest PID/start-time
identity, filtered under a 256-byte bound; remaining stderr and all stdout pass through.
DB registration and tracking precede payload attach. Invalid/missing protocol never
starts another copy. Demux errors wake readiness and propagate to stream readers/wait
without claiming an unconfirmed native process exited.

Effective `Config.Env` plus request overrides are carried as quoted positional
restore data. Internal startup suppresses ENV/BASH_ENV; the payload receives their
original values. Subshell-only scratch variables preserve caller exports. Shell-owned,
readonly or non-exportable explicitly configured environment values select direct
exec to avoid silently changing them. Signal helpers inherit only the container
environment with startup hooks suppressed; they never cancel the payload's context.

Docker's ExecInspect PID acknowledges startup only: it is not a guest signal target.
The signal path waits for native startup and verified identity, then checks `/proc`
start-time and uses builtin kill with a single positive guest PID. Apple's wrapper
publishes the PID and start time in a private directory, waits for the daemon's
acknowledgement and removes the directory before executing the payload. Its
private umask applies only to the handshake. These checks narrow but do not eliminate the
guest-local kernel check-to-kill/PID-reuse race and never target descendants as a group.
Neither observation failure nor local capture overflow authorizes a sandbox/server
kill. See [Docker helper protocol](docker-command-identity.md) for fixture contracts.

Docker installs an observer before inserting the command into SQLite. Apple
reserves the command ID before insertion and publishes the observer when the
handshake ends. While registration is pending, list and detail queries can
return the unfinished row. Log readers and waiters can cancel their own wait
without interrupting registration. `unobserved` indicates a command with
neither an observer nor a confirmed exit after registration.

Log retention remains bounded (Docker 1MiB/stream, Apple and Firecracker 256KiB/stream). A streaming
reader that missed output returns `sandbox.ErrLogTruncated` before reading any
overwritten tail. API log readers emit available chunks up to32KiB, retaining only
an incomplete UTF-8 suffix. Truncation/source failures become `{type:"error",data}`
records and close/join both sources. Snapshot endpoints retain bounded-tail semantics;
they do not certify complete history. The client bounds encoded NDJSON records to
1MiB, and foreground JSON capture shares an 8MiB aggregate stdout/stderr budget.
Exceeding either fails observation and cancels attachment, without partial successful
JSON, guest signaling or inferring terminal success from EOF.

## Single-use prewarming

`Service.StartWarming` starts after recovery and minimum-profile checks.
The daemon keeps target counts and ready IDs in memory. A target worker
resolves a local image and uses the regular provisioning transaction, including
native image verification. At most two fills run across the daemon, including
fills for the same image. Foreground creations defer new fills until the last
creation finishes; in-progress fills can finish. The database
marks each reserve `warm` and `ephemeral` at creation, before adoption.
Inventory, direct public operations and proxy routing exclude warm owners.

Ordinary creation resolves the current catalog entry and effective policy
before looking for a compatible instance. A caller removes one candidate under
the manager lock and releases the lock before native I/O. Under the native
lifecycle lock, the adapter verifies ownership, image, policy, resources,
running state and deadline. A conditional SQLite update clears `warm`, sets
`ephemeral` according to the request and replaces the idle watchdog with the
requested expiration. The runtime replaces its timer under the same lock.
Rejected candidates are discarded; a miss follows the normal creation path.
There is no path from a user-owned instance back to a reserve.

Apple reads the full inventory via `containerList` over XPC, mapping the
snapshot's status and boot date to the same fields as CLI JSON. Both paths
reject duplicate identities and conflicting ownership labels before lookup.
Only transport unavailability permits a CLI fallback. Health checks still
validate the live CLI and service versions.

On supported Docker `runc` hosts, the idle size is 0.25 CPU and 256 MiB.
Before the ownership update, `ContainerUpdate` raises CPU, RAM and combined
RAM + swap limits. A second inspect must confirm the limits, policy, owner,
PID, start time and restart count. Warnings and ambiguous outcomes reject
the guest. Apple Container and Firecracker require an exact size match and learn a new
size only after successful creation.

Firecracker may open one vsock stream per verified reserve. `prepareStats`
admits a single read-only request and does not read counters. Only a persistent
claim requests a fresh baseline, after checking the owner, boot and running
state under the lifecycle lock. Older kits and disconnected streams use a
fresh stats connection. Discard, expiration and shutdown close idle streams.

For each compatible image, the daemon tracks overlapping creations, including
reserve hits. When the last caller finishes, the peak concurrency, capped by
successful creations and the runtime limit (four on Docker, two on Apple or Firecracker),
sets a floor for the next automatic target. After two measured refills and
two gaps between successful bursts, the daemon also estimates the number of
arrivals during one mean refill using the longer gap. Queueing behind other
fills and foreground requests is excluded. Automatic workers publish verified
guests individually; manual reservations wait for the batch. The target
shrinks by at most one per burst. Failed
bursts do not train it. Of eight slots, manual counts are allocated first,
then one per automatic image, then extra slots by measured savings and recency.

The least recently used automatic image yields to new targets (three images
on Docker, one on Apple Container or Firecracker). The 24-hour watchdog applies to individual
guests. Every five seconds the daemon checks for macOS warning/critical
pressure or Linux `MemAvailable` below 5% of `MemTotal`. It cancels automatic
fills and releases idle automatic guests while retaining the targets. Thirty
seconds of normal readings allow fills to restart. Manual targets take priority.

The [history preference and recent image list](usage.md#prewarming) are stored
together per runtime. Eligible creations and claims update recent images in a
savepoint inside the publication transaction. A failed history statement can
be rolled back independently. Preference changes and clears read the latest
committed list in their own transaction. Restart recovery deletes interrupted ephemeral owners
and a new `--prewarm` session builds fresh instances from eligible entries.
History never restores manual target counts or extends a sandbox's lifetime.

## Lifecycle concurrency

All adapters use `runtimeio.Lifecycle`. A mutation takes shared admission and
then a cancelable lock for its native ID. The key stays registered until its
last owner or waiter leaves. Commands and file operations check for pending
work and hold the lock through registration, releasing it before waiting for
guest completion or streaming output. An accepted creation holds admission before the
native ID is known and binds the key before publishing ownership.
Private image references have their own keyed locks.

The service serializes explicit `create` and `ensure` requests by name before
resolving each caller's local image. SQLite reserves the public name in the
runtime-scoped create intent before any native creation. The intent survives
until provenance adoption or confirmed cleanup. Docker's recovery name and
ownership token remain independent of the public name. A unique index protects
committed owner names. A warm claim publishes the requested name and tags in the
same transaction as the new deadline. Tags belong to the public ID and are
removed with ownership. Each committed start, restart or stop advances the
owner's lifecycle generation in the same transaction as the deadline and ports.
Name reuse checks ownership and generation again after native inspection.

Startup recovery and shutdown take exclusive admission. A background attempt
uses its sandbox key, except for lost create responses that require exclusive
identity discovery. Timer callbacks verify the generation after acquiring the
key. Startup rechecks persisted deadlines after reconciling pending restarts.

Each execution database queues short transactions on one SQLite connection.
After schema validation, file databases use WAL with `synchronous=FULL`.
Each connection enables automatic checkpoints at 1,000 pages. SQLite
checkpoints on final clean close and recovers committed WAL frames on reopen.
External readers can delay checkpoints. Keep the directory on local storage
and follow the [offline backup procedure](usage.md#existing-installations).
This prevents competing read-to-write upgrades. The 250 ms busy timeout bounds
waits for other connections, not the entire request. Native IO is outside the
transaction. A list call pins one read-only ownership snapshot across service,
adapter and runtime; a concurrent removal can appear in that list and disappear
on the next one. Mutations and routing always use live ownership checks.

## Startup recovery and expiration

Execution schema version 5 stores publication and transition metadata in
`sandbox_metadata`, keyed by public ID. This keeps inspection data out of
ownership lookups. Publication, warm assignment and confirmed lifecycle
changes update metadata in the same transaction as ownership. Deleting
ownership removes the metadata. Use a fresh data directory for this version;
finish cleanup with the previous binary before switching.

Command registration binds the command to the current session and increments
its counters. Only the first durable result records a completion event and
counts a nonzero exit, even when observation finishes in a later session.
Inspection reads the counters with one primary-key lookup. Managed runtime accumulates at confirmed
transitions; inspection adds the current live interval without writing.

A stats request reads the active session ID before native I/O. It updates
only that open session when no lifecycle intent is pending. The session
stores the largest observed memory usage and cumulative CPU and network
deltas. This keeps out-of-order samples from reducing the recorded totals.
Warm claims record baselines under the native lock. Final samples commit
with the lifecycle transition. Apple Container uses the read-only
[`containerStats` XPC route](https://github.com/apple/container/blob/1.7.1/Sources/Services/ContainerAPIService/Client/ContainerClient.swift#L355-L368)
for a single cumulative reading. The CLI [waits for a second sample](https://github.com/apple/container/blob/1.7.1/Sources/ContainerCommands/Container/ContainerStats.swift#L264-L271)
to calculate CPU utilization. A failed XPC read leaves the observation
unavailable; it never starts the slower CLI under a lifecycle lock. The
pre-expiry read is cancellable and runs outside that lock.
Session reads join the immutable allocation by public ID and use primary-key
order. `inspect` retains the lifetime memory peak after old sessions age out.

`image_metrics` aggregates successful image allocations by runtime and OCI
root digest in the publication transaction. One upsert maintains the count,
duration sum and hit/miss counters. An ordered index bounds retention to
64 digests per runtime. The warm history preference gates writes and clearing
history removes both records and counters in one transaction.

`event_feed` orders the most recent 4,096 events per runtime by a contiguous
ID. It survives removal. `sandbox_events` and `sandbox_sessions` each retain
128 entries per existing sandbox, independently of other sandboxes' traffic.
All three use clustered primary keys and evict one entry by exact key.
Followers subscribe before reading a bounded page. Commit notifications
coalesce in memory; the page cursor is durable. Slow clients hold neither a
transaction nor a per-client event queue. One daemon timer uses the partial
warning index and rechecks the current deadline and pending intents inside
the warning transaction. Empty runtimes need no periodic SQLite reads.
Events and lifecycle changes commit together; pending intents are separate.
Docker and Apple recovery compare the native start marker with the one saved
before restart. An ambiguous result can restore ports and the absolute deadline
without inventing a new session. Firecracker checks the boot operation ID.
Only failed recovery
attempts increment diagnostics, guarded by the original token, operation ID,
kind and public ID. Diagnostic writes cannot reset the absolute deadline.
Execution intents require non-null names and native IDs.
An empty native ID is valid while a Docker create response is unknown.
On reopen, the daemon compares table, index and trigger definitions with a
fresh in-memory schema. It rejects incompatible stores without migrating them.
After recovery, both minimum profiles validate each persisted policy against
creation rules and the runtime's supported controls before serving requests.

The server explicitly calls the selected client's `Recover(ctx)` after acquiring
process/database locks and validating the runtime and image store, before opening
listeners. Constructors do not perform recovery. All durable intents and deadlines
are registered before native work. Synchronous startup warm-up has an independent
one-second budget; exhausting it defers work rather than terminating the server.
Explicit caller cancellation and database/ownership/invalid-intent errors remain
startup failures. Operational native errors are logged and deferred.

Incomplete creation is rolled back only by its exact persisted native reference
and ownership token (Docker also persists its chosen name before creation).
Creation intents survive until provenance adoption commits. Delete retries also
work when the native resource is already missing. Start/restart recovery observes
the actual state and refreshes ports; it does not blindly restart a workload again.
Required database writes and intent completion share a transaction. A failed
operation retains its intent and blocks conflicting lifecycle changes until
recovery. Failed work is retried in the same process every 30 seconds, independently
of its TTL or request cancellation. Each background attempt has a two-second
budget including lifecycle-lock acquisition. The dispatcher runs one attempt at a
time with a 100ms yield between attempts. Waiters wake on completion of that
window or cancellation. Shutdown cancels recovery workers before draining
admitted operations and leaves unfinished durable work for the next process.

Successful creates awaiting service adoption are not registered for rollback.
Only failed create/adoption/compensation paths (or startup's interrupted intents)
authorize that recovery. Workers re-read the exact intent ID under the lifecycle
lock; a retired or superseded attempt cannot roll back a newer successful mutation.

TTL is an absolute persisted deadline. Recovery restores future deadlines without
extending them and attempts to stop overdue resources. Transient overdue-stop
failures are logged and retried after 30 seconds without changing the original
deadline. Stop/remove clear the deadline only with successful metadata persistence.
Stopped owners have no active deadline. Recovery never
replays another backend's intents or discovers new ownership from an inventory.

## Proxy admission during recovery

`Service.Route` admits a route only while ownership still matches the selected
runtime, no lifecycle intent is pending, any active deadline is still in the
future, and the live native routing snapshot reports running.
Only requests for the same owner and lifecycle generation share an in-flight
native lookup. Ownership, generation, pending work and expiration are checked
before resolution and again after its result; DB lookup failures deny admission. This
also blocks unconfirmed start/restart and unknown intent kinds, not only deletes.
Management inspection of adopted owners and recovery remain usable, as do
unrelated healthy routes.

This isolates newly admitted OpenSBX proxy requests, not the runtime itself: a
resource can continue running until cleanup succeeds. It does not revoke already
admitted requests/open connections or restrict direct access to native loopback
ports. No lifecycle lock is held across proxy traffic or native route resolution.
