# OpenSBX Agent Guide

## Workflow

- PRs and pushes to `main` run [shared verification](.github/workflows/verify.yml). CI reports repository-wide gofmt debt but enforces formatting only on changed Go files.
- Pushing a `v*` tag triggers [release.yml](.github/workflows/release.yml). It verifies the exact tagged SHA before GoReleaser publishes, then smoke-tests the published CLI.
- After changing Swagger annotations or documented schemas, regenerate and include `docs/docs.go`, `docs/swagger.json` and `docs/swagger.yaml` together:
  ```sh
  go run github.com/swaggo/swag/cmd/swag@v1.16.6 init \
    -g ./cmd/api/main.go -o docs --parseDependency --parseInternal
  ```

## Product & Surface Rules

- Root `start`/`stop` control the daemon; `sandbox start`/`sandbox stop` use its HTTP API. Management commands never auto-start the daemon or pull missing images.
- `opensbx image` operates directly on the shared OCI catalog without a daemon. A runtime cache hit does not populate it; use `opensbx image pull IMAGE`.
- CLI shortcuts and grouped commands share handlers. For `exec` and `run`, use Cobra's `ArgsLenAtDash()` and preserve guest arguments after `--` verbatim.
- Resolve [isolation policy](docs/security.md) in the service before provisioning. Default to `compatible` unless the daemon requires `restricted`. Reject unsupported controls rather than weakening them: full `restricted` needs Docker PID limits or Firecracker's guest cgroup and is unavailable on Apple Container.

## Repo Map

- **One binary:** `cmd/api/cli.go` injects daemon hooks into `internal/cli`; `cmd/api/main.go` wires the server. Sandbox management goes through `internal/client`.
- **REST and MCP:** Keep public `models` at transport boundaries. Convert them in `internal/api`; put shared policy in `internal/service` and runtime contracts in `internal/sandbox`.
- **Backends:** `internal/runtimeio` maps public IDs to owned native resources. Check `internal/docker`, `internal/applecontainer` and `internal/firecracker` when changing lifecycle behavior.
- **State:** `internal/database` stores per-runtime ownership and intents. `internal/images` owns shared OCI content; `internal/snapshots` manages private captures and restores.

## Cross-Cutting Invariants

- **Local authentication:** Keep `internal/client` on numeric loopback without proxies, redirects or mutation retries. For automatic credentials, check `localauth.Active` before reading the key and again after dialing, before sending headers.
- **Routing:** `proxy.LocalHandler` dispatches by original Host before Gin. Even `/v1/mcp` and `/swagger/` on sandbox hosts belong to the guest. `Service.Route` rechecks ownership, pending intents and expiry after native resolution.
- **Ownership:** Never adopt runtime inventory. Persist runtime-scoped create/start/restart/stop/delete intents before native mutation. Keep native I/O outside SQLite transactions.
- **Lock order:** Acquire `runtimeio.Lifecycle` admission before the native-ID lock. Bind new IDs before publishing ownership. Hold the lock through command registration, not guest execution or streaming.
- **Recovery:** Call `Recover` after locking and validating stores, then `RequireProfile`, then listen. Restore absolute deadlines without extending them. Expired persistent sandboxes stop; interrupted ephemeral runs are deleted. See [startup recovery](docs/architecture.md#startup-recovery-and-expiration).
- **Images:** Validate each caller's OCI source and verify native exports even on cache hits. Tags and native IDs alone cannot prove content identity.
- **Prewarming:** Keep reserves private and single-use. `ClaimWarm` replaces the idle deadline under the lifecycle lock. Never return a user sandbox to the pool.
- **Commands:** Verify both guest PID and process start time before signaling. Never target a host PID or match by argv. See the [Docker identity protocol](docs/docker-command-identity.md).
- **Output:** Report overwritten stream data as `sandbox.ErrLogTruncated`. Foreground CLI JSON shares one 8 MiB budget across stdout and stderr. Observation failure does not imply process exit.

## Development & Verification

Run from the repository root. Default and race tests need no container runtime.

```sh
go build -o ./bin/opensbx ./cmd/api
go test ./internal/proxy -run '^TestLocalHandlerDispatchesOriginalHostAndPreservesEveryPath$' -count=1
go test ./...
go test -race ./...
go vet ./...
go vet -race ./...
go vet -tags='integration,appleintegration,firecrackerintegration,e2e,performance' ./...
GOTOOLCHAIN=go1.26.12 go run honnef.co/go/tools/cmd/staticcheck@v0.8.2 ./...
GOTOOLCHAIN=go1.26.12 go run golang.org/x/vuln/cmd/govulncheck@v1.11.0 ./...
```

- **Manual runs:** Launch the built binary from a clean working directory with a fresh `OPENSBX_DATA_DIR` exported for the session. Either `sandbox.db` or `sandbox-container.db` in the working directory blocks normal startup even with a new data directory. Leave legacy databases in place.
- **CI parity:** Match the analyzer toolchain to `go.mod`. Require 99% aggregate statement coverage across the union of the Linux, macOS and Windows profiles, plus the existing macOS 26 baseline. Use `-coverpkg=./...` and `scripts/coverage.awk` on profiles from the same commit. See [CONTRIBUTING.md](CONTRIBUTING.md) for reproduction and opt-in Apple and cross-runtime tests.
- **Fuzzing:** CI discovers and runs each `Fuzz*` target separately. Zero targets in any of `internal/{proxy,client,terminaltext,sandbox}` fails verification.
- **Performance:** With `-tags='e2e performance'`, use the `SYNTHETIC_TESTS` filter from [verify.yml](.github/workflows/verify.yml) for runtime-free tests. An unfiltered run also selects [live benchmarks](docs/performance.md).

Run live suites sequentially on a dedicated runtime. The Docker integration flag makes missing Docker fail instead of skip. Run all of `TestEndToEnd`; later scenarios depend on earlier ones.

```sh
OPENSBX_REQUIRE_DOCKER_INTEGRATION=1 go test -tags=integration ./... -run '^TestIntegration' -count=1 -timeout=15m
go test -tags=e2e ./e2e -run '^TestEndToEnd$' -count=1 -timeout=12m
```

- **E2E runtime:** Docker is the default. Set `OPENSBX_E2E_RUNTIME=container` for Apple or `OPENSBX_E2E_RUNTIME=firecracker` on a [prepared Linux host](docs/firecracker.md). Run `go test -tags=firecrackerintegration ./internal/firecracker -run '^TestFirecracker(OfflineBoot|Integration)$' -count=1 -v` before Firecracker E2E. See [E2E prerequisites](e2e/README.md#run) for runtime and registry setup.
- **Daemon races:** `go test -race` instruments only the harness. Build the child with `CGO_ENABLED=1 go build -race -o ./bin/opensbx-race ./cmd/api` and prefix the E2E command with `OPENSBX_E2E_BINARY="$PWD/bin/opensbx-race"`.
