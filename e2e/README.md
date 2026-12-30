# Real-process end-to-end suite

This suite compiles `cmd/api`, launches the resulting binary as a separate
process, and drives its public REST and MCP interfaces over a real loopback
listener. Runtime operations use actual Docker containers, Apple containers or
Firecracker microVMs.
The `e2e` build tag keeps these tests out of `go test ./...`.

CI builds the GoReleaser archives and a Linux race daemon in parallel from the
same commit. The packaged jobs verify and install the native archive and test
that exact executable. The packaged daemon uses `CGO_ENABLED=0`: `go test -race`
instruments the harness, **not** that child. The race jobs use a daemon built
with `CGO_ENABLED=1 go build -race`. Each combination of Docker or Firecracker
and packaged or race daemon runs the full suite on a separate Linux runner.
Both Firecracker runners install the same kit. Never run suites concurrently
on one runtime or split the ordered scenarios of `TestEndToEnd`.

Docker and Firecracker are required. Setting
`OPENSBX_APPLE_RUNNER` adds a required Apple Container job on an ephemeral
[virtualization-capable macOS runner](../CONTRIBUTING.md#real-process-end-to-end-tests)
with the pinned signed runtime and kernel prerequisites. On that host the
packaged suite finishes cleanup before the native race-daemon suite starts.
When `OPENSBX_E2E_BINARY` is unset, local runs build `cmd/api` directly.

CI sets `GORACE=halt_on_error=1 exitcode=66` for the harness; the harness explicitly
sets the same options on daemon children. Cleanup rejects `WARNING: DATA RACE`
in every child log (also abrupt kill/restart scenarios), rather than relying
only on the final daemon exit status. These assertions are separate from building
the race daemon; hosted execution is not certified by the workflow definition.

## Run

Docker (also mandatory in CI):

```sh
go test -tags=e2e ./e2e -run '^TestEndToEnd$' -count=1 -v -timeout=12m
```

On Docker with `overlay2` on XFS and project quotas enabled, set
`OPENSBX_E2E_XFS_QUOTA=1` to require a successful 32 MiB writable-layer quota
and verify a bounded 40 MiB write is refused. Non-`overlay2` engines exercise
the rejection path by default. The Docker isolation scenario requires PID limits.

Apple Silicon macOS with Apple Container
[1.7.1 or 1.4.1](../docs/runtimes.md#apple-container-setup) already running,
its configured kernel installed and trusted vminit image locally available:

```sh
OPENSBX_E2E_RUNTIME=container \
go test -tags=e2e ./e2e -run '^TestEndToEnd$' -count=1 -v -timeout=12m
```

Linux amd64/arm64 with a [prepared Firecracker host](../docs/firecracker.md):

```sh
OPENSBX_E2E_RUNTIME=firecracker \
go test -tags=e2e ./e2e -run '^TestEndToEnd$' -count=1 -v -timeout=12m
```

Firecracker runs require Linux amd64/arm64, Firecracker v1.18.0 at
`/usr/local/lib/opensbx/firecracker/firecracker`, kernel and network
prerequisites, registry access to pull `node:25-alpine`, and `curl`. Owned
instances are checked through the isolated
`runtimes/firecracker/instances` directory because Firecracker has no native
inventory CLI; lifecycle state is verified independently through `cgroup.events`
and REST. Fallback cleanup uses the privileged helper and exact creation token.
The managed rootfs
cache is scoped to the isolated data directory.

Requirements: the project's Go toolchain, runtime CLI, running local runtime,
`curl` with `.localhost` support, and registry access to pull `node:25-alpine`.
The suite never silently skips a missing prerequisite. Use the same local Docker
endpoint for the CLI and server (`DOCKER_HOST` when needed); remote daemons are
unsupported. Run the whole suite: the named subtests deliberately share the
prepared image, and later phases depend on earlier phases succeeding.

CI sets `OPENSBX_E2E_LOCAL_REGISTRY=1` for both binaries. The harness fetches
the pinned native Node manifest anonymously, seeds a temporary loopback registry
and checks the digest after the daemon pulls through its real REST endpoint.
This still needs network access for fixture setup. The separate mandatory
Docker integration suite and default local E2E runs pull directly from Docker Hub
through OpenSBX. To refresh the pins, update both native digests in
`registry_test.go` from the same verified `node:25-alpine` index.

Use a dedicated runtime environment and do not run this suite concurrently with
another test or tool changing its resources. Existing native cache references are
preserved. If Docker already has the workload config without its exact OpenSBX
cache tag, the suite rejects that ambiguous ownership case before creating a
sandbox: deleting the new tag could otherwise also remove an existing untagged
image. Use an isolated Docker daemon for that case.

## Performance data collection

The separate `TestPerformance` requires both `e2e` and `performance` tags and uses
a native Go HTTP load generator. See [performance documentation](../docs/performance.md)
for exact commands, bounded settings, report interpretation and sequential
Docker/Apple/Firecracker runs without race instrumentation. Use
`scripts/benchmark.sh --profile quick --runtime docker` from the repository root
to generate a local report. See [benchmark results](../docs/benchmarks.md). Ordinary
E2E runs do not execute live performance tests.
`TestParallelLifecycle` uses the same tags and harness for batches of 1, 2 and
4 sandboxes. It checks status codes, ownership and cleanup, and logs batch
throughput. Run it separately from other native suites; see
[lifecycle contention](../docs/performance.md#lifecycle-contention).

## Scenarios

| Subtest | Assertions |
| --- | --- |
| AuthenticationAndOrigins | Health/readiness, valid API key, missing/wrong keys rejected on REST and MCP, foreign Origin rejected |
| ImagesPullExportImport | Missing image rejected, explicit pull/list/inspect, CLI export/remove/import/inspect, selected OCI manifest preserved |
| Prewarming | Private manual slots, override bypass, single-use run and create, Docker resizing, Apple VM sizing, TTL reset, refill, pressure status, crash cleanup, history replay and opt-out |
| PersistentVolumes | Writer conflicts after expiry and daemon recovery, optional quotas, capacity enforcement or explicit rejection, mixed mounts, persistence after removal and two concurrent read-only readers. Apple Container 1.4.1 checks rejection of unsupported volumes |
| SnapshotAndClone | Stopped source, immutable filesystem, exclusion of mounted data and attachments, rejected policy downgrade, fresh CLI and MCP restores after daemon restart and source removal, inherited file deletion, binary data and permissions, second generation after parent deletion, exact cache cleanup |
| AutomaticSnapshots | Policy persistence across daemon shutdown, explicit stop and TTL capture, confirmed independent restore, version retention, manual preservation, tree, prune and cleanup |
| IsolationPolicy | Constrained CLI creation, inspection, guest network, capabilities and mounts across restart; Docker also checks no-new-privileges, PID and tmpfs limits and daemon minimum after reopening SQLite |
| NamedSandboxLifecycle | Concurrent ensure, name and policy conflicts, tag filters and replacement, explicit start, deletion and URL reuse with a new owner |
| Workspace | Reject an existing destination, reuse the released name, copy filtered project files and execute from `/workspace` offline |
| CLITransportWorkflow | Real binary CLI authentication/create/exec/file operations, empty and large Unicode text, guest exit status, detached kill/wait, a >10-second silent `logs --follow`, API/MCP visibility of the CLI-owned resource, and two identical-argv commands where CLI signaling must terminate only the selected command |
| DeveloperWorkflow | Authenticated doctor, offline template validation and overrides, ephemeral cleanup after nonzero exit and TTL, PTY, direct binary stdin, terminal size, and 1.5 MB file and directory round-trips including an empty directory and executable bits |
| SandboxCommandsFilesDomainAndLifecycle | Actual running resource and public/native identities, inventory/network/stats, stdout/stderr/exit code, log streaming, kill, file CRUD, app URL, stop/start/restart and file persistence; Docker pause/resume or Apple unsupported response |
| ExpirationRenewal | Sandbox survives the superseded deadline, then really stops after the renewed deadline; native state confirms the stop |
| ConcurrentSandboxOperations | Three real sandboxes receive overlapping renew-expiration and exec requests, then each must stay running and return its own successful command result |
| MCPOverHTTP | SDK initialization and tool discovery, sandbox creation, disposable runs, command execution/logs, text and base64 file transfers, deletion through authenticated streamable HTTP |
| AbruptProcessRecovery | Disconnect from a live run and verify removal. SIGKILL the daemon during another run, restart against the same DB, verify ephemeral cleanup and persistent sandbox identity, files and command history, then stop and delete the persistent sandbox |
| AbruptExpirationRecovery | SIGKILL the process while a short-TTL sandbox is live, wait past its persisted deadline, restart, then verify the listener remains available while same-process background recovery stops the exact owned resource and clears its deadline |
| ShutdownAndPersistence | SIGTERM exits within budget and stops the native sandbox, restart using the same DB preserves identity/history/files, API deletion clears state |

`SnapshotAndClone` and `AutomaticSnapshots` remove the Node toolchain from
their own writable sandboxes before capture. This keeps repeated compression
and restores small under `-race`.
Every clone and restore must preserve the deletion. The shared image stays intact
for the Node application scenarios and the separate performance benchmarks.

The domain test passes the **exact URL returned by OpenSBX** to curl, without a
Host override, `--resolve`, `--connect-to`, or a custom dialer. It checks the
execution-specific app response at `/`, `/v1/health`, `/swagger/index.html`, and
`/v1/mcp`. These sandbox-host paths must never reach management handlers. Stopped
and deleted sandboxes must no longer serve the app. Curl's built-in localhost
handling is exercised; this is not a browser compatibility or OS DNS resolver test.

## Isolation and cleanup

Each run uses a fresh temporary directory, separate SQLite database/catalog/logs,
API key, native IDs, and OS-assigned listener ports. It does not open the user's
OpenSBX database. The runtime image catalog is snapshotted before materialization.

Cleanup is registered before process startup and runs even after assertion
failures. It reads ownership from the isolated database (including recovery rows),
deletes through the API, stops the process, and verifies native absence. If API
cleanup fails, an exact-ID native fallback is attempted; that failure still fails
the test. The suite opens the existing database read-only, without migrations
or repairs. Sandbox, command, operation, tag, snapshot (including temporary
clones), volume and attachment tables must be empty. Newly introduced
private cache references are removed and pre-existing references checked. Finally
the temporary database/catalog directory is removed and its absence verified.

No global prune, runtime service stop, or deletion of unrelated resources is used.
An unresponsive runtime can prevent resource removal: the suite reports that as a
cleanup failure, not success. Abruptly killing the test runner bypasses Go cleanup;
allow the per-operation and suite deadlines to complete normally.

Set `OPENSBX_E2E_ARTIFACTS=/path/to/diagnostics` to retain process logs outside the
temporary state directory. CI uploads these logs even on failure. Without this
option, failed runs print process logs to the test output. Databases and workload
archives are not retained as artifacts.

The existing prepared-store cross-runtime portability test remains complementary:
it checks shared-image identity and offline native-cache recovery across both
backends. See [Contributing](../CONTRIBUTING.md) for its invocation.

Abrupt-failure cases deliberately kill only the OpenSBX server process; they do
not kill the runtime or the test runner. The general recovery case verifies that
resources survive and remain manageable after restart. The expiration-recovery
case waits past the saved absolute deadline while the server is down, then verifies
startup stops the exact test-owned resource. Both cases remove their exact
test-owned resources afterward.
