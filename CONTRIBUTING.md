# Contributing

## Build and run

Use Go **1.26.12 or newer**. A local runtime is required to run the server, but not
for the default unit tests.

```sh
go test ./...
go test -race ./...
go vet ./...
go vet -race ./...
go vet -tags='integration,appleintegration,firecrackerintegration,e2e,performance' ./...
go build ./...
git diff --check
```

Run the pinned analyzers with the CI toolchain, even if a newer Go is installed
locally (analyzer export-data support can lag behind new Go releases):

```sh
GOTOOLCHAIN=go1.26.12 go run honnef.co/go/tools/cmd/staticcheck@v0.8.2 ./...
GOTOOLCHAIN=go1.26.12 go run golang.org/x/vuln/cmd/govulncheck@v1.11.0 ./...
```

The reusable `.github/workflows/verify.yml` is called for PRs, main, manual runs,
weekly scheduled checks, and releases. Every job checks out the supplied exact
commit SHA and uses the Go version in `go.mod`. It defines:

- Hermetic unit and race tests on native Linux, macOS and Windows, with five-minute
  package timeouts, coverage profiles and per-package/function coverage reports.
  CI requires **99% repository-wide statement coverage** across the union of all
  three native profiles and retains the existing 99% macOS 26 baseline. Unit and
  race tests must pass on all three platforms. Windows runs coverage and race
  tests on separate runners in parallel, with diagnostics in `native-windows-2025`
  and `race-windows-2025`, respectively.
- Default, race and integration/E2E/performance-tagged vet, pinned Staticcheck
  `v0.8.2` and govulncheck `v1.11.0`, and runtime-free performance regressions
  (normal and race) and informational API/SQLite microbenchmarks.
- Repository-wide gofmt debt reporting, with enforcement on Go files changed by
  the PR (or current commit for other runs), plus whitespace diff checks. Existing
  formatting debt is not rewritten as a side effect.
- Mandatory Docker integration with `OPENSBX_REQUIRE_DOCKER_INTEGRATION=1` and
  an explicit bounded `docker info` prerequisite. Local optional runs may skip
  without Docker; mandatory runs must fail rather than skip. The prepared-store
  cross-runtime test remains separately opt-in.
- Short fuzz smoke in `internal/proxy`, `internal/client`, `internal/terminaltext`
  and `internal/sandbox`: every package must expose at least one `Fuzz*` target;
  zero targets fails the job. Targets are discovered, then run individually for
  10s (60s on schedule). Scheduled checks also shuffle and repeat sensitive
  runtime/client/proxy/domain package tests under race instrumentation.
- [Real-process E2E](e2e/README.md) on Docker and Firecracker Linux amd64 and, when
  `OPENSBX_APPLE_RUNNER` is configured, Apple macOS 26+ arm64.
  CI builds the **CGO-disabled packages** once with GoReleaser and the Linux
  race daemon once with `CGO_ENABLED=1 go build -race ./cmd/api`. Four isolated
  Linux runners test the two variants on both runtimes in parallel. The optional
  Apple host builds its own race daemon and runs the variants sequentially.
  `OPENSBX_E2E_BINARY` selects the executable. Never run two suites on the
  same runtime concurrently.

To reproduce the native profile on each platform, run from the repository root:

```sh
mkdir -p diagnostics
go test -count=1 -timeout=5m -coverpkg=./... -coverprofile=diagnostics/coverage.out ./...
go tool cover -func=diagnostics/coverage.out
LC_ALL=C awk -f scripts/coverage.awk diagnostics/coverage.out
```

To check the global gate, extract the three `native-*` artifacts from **one CI
run** into matching directories under `diagnostics/`, then run:

```sh
bash scripts/test-coverage.sh
LC_ALL=C awk -v minimum=99 -f scripts/coverage.awk \
  diagnostics/native-{ubuntu-24.04,macos-26,windows-2025}/coverage.out
```

The gate counts each source block once across all binaries and platforms. A
block is covered if any profile hit it. The exact ratio of covered statements
to total statements is compared before rounding; individual files and packages
have no thresholds. The macOS check uses the same command with only its profile.
The default suite includes every package in `./...`; tagged integration and E2E
tests run separately.

Go test commands retain structured JSON output, command failures propagate
through `pipefail`, and diagnostics are uploaded even on failure. Job timeouts
bound infrastructure stalls. Only obsolete PR executions cancel one another;
release executions do not cancel each other.

`CI Gate` explicitly requires successful reusable verification. Its internal
`Verification Gate` requires all mandatory jobs to succeed; skipped, canceled or
failed jobs do not count as success. **Repository maintainers must configure the
GitHub branch ruleset to require `CI Gate`**; workflow files alone cannot enforce
merge protection. This change does not configure GitHub settings.

Test support honors Docker strict mode and rejects child-process race reports,
including reports from intentionally killed or restarted daemons. The E2E harness
explicitly sets `GORACE=halt_on_error=1 exitcode=66` on daemon children and scans
all child logs for `WARNING: DATA RACE`, even when a scenario expects a nonzero
child exit. The four required packages provide fuzz targets. These assertions
remain complementary to the race-daemon build; local hermetic checks and workflow
definition alone are not evidence that hosted native CI or live E2E have passed.

### Security baseline

Verification and publishing both select the exact Go version from `go.mod`.
Go **1.26.12** and `golang.org/x/net` **v0.64.0** cover the HTTP fixes in
[GO-2026-7052](https://pkg.go.dev/vuln/GO-2026-7052) and
[GO-2026-7051](https://pkg.go.dev/vuln/GO-2026-7051).
The module graph also includes the fixes for
[GO-2026-6865](https://pkg.go.dev/vuln/GO-2026-6865) (`compress` v1.20.2)
and [GO-2026-6974](https://pkg.go.dev/vuln/GO-2026-6974) (`otel/trace` v1.47.0).
Run the pinned scanner above against the current vulnerability database. It
checks reachable symbols, not every advisory in the dependency graph.

Run the live Docker integration suite:

```sh
go test -tags=integration ./... -run '^TestIntegration'
```

The [gVisor lifecycle test](docs/gvisor.md#verification-and-recovery) additionally
requires Docker with `runsc` registered and a local `alpine:latest` image.
It skips when `runsc` is absent. It never changes the engine configuration.

Apple live testing requires Apple Silicon macOS, matching Apple Container CLI
and service versions (1.7.1 or 1.4.1), a configured kernel and local vminit.
See [runtime setup](docs/runtimes.md) for the version-specific image and Local
Network permission for published ports. Opt in with an isolated OpenSBX store;
the test pulls the named workload into that store if missing:

```sh
OPENSBX_APPLE_INTEGRATION=1 \
OPENSBX_APPLE_TEST_IMAGE=node:25-alpine \
OPENSBX_APPLE_TEST_DATA_DIR=/absolute/path/to/prepared-data \
go test -tags=appleintegration ./internal/applecontainer \
  -run '^TestAppleRuntimeEndToEnd$' -count=1 -v
```

The prepared-store Docker/Apple portability test is also opt-in. It requires both
runtimes running and a prepared `linux/arm64` `node:25-alpine` image in the
specified isolated store:

```sh
OPENSBX_CROSS_RUNTIME_INTEGRATION=1 \
OPENSBX_CROSS_RUNTIME_DATA_DIR=/absolute/path/to/prepared-data \
go test -tags='integration,appleintegration' ./internal/api \
  -run '^TestIntegration_ManagedOCIImagePortability$' -count=1 -v
```

Live tests use real local resources; use a dedicated test data directory and do
not clean up resources globally.

## Real-process end-to-end tests

The E2E suite starts the actual executable, exercises REST and MCP over HTTP
against a real runtime, visits returned sandbox domains, and verifies runtime
resource cleanup and empty database tables before removing its temporary
database/catalog directory. CI installs the native GoReleaser snapshot through
`scripts/test-install.sh` with offline release downloads, checks that corrupt or
ambiguous packages cannot replace the CLI, and tests both the installed binary
and the separately race-instrumented daemon. Locally it builds
`cmd/api` unless `OPENSBX_E2E_BINARY` names an executable to test. `go test -race`
instruments the harness, **not** a separately packaged child executable:

```sh
go test -tags=e2e ./e2e -run '^TestEndToEnd$' -count=1 -v -timeout=12m
OPENSBX_E2E_RUNTIME=container go test -tags=e2e ./e2e -run '^TestEndToEnd$' -count=1 -v -timeout=12m
OPENSBX_E2E_RUNTIME=firecracker go test -tags=e2e ./e2e -run '^TestEndToEnd$' -count=1 -v -timeout=12m
```

See [E2E prerequisites, scenarios and cleanup guarantees](e2e/README.md).
Prepare the [Firecracker host](docs/firecracker.md) before running Linux KVM
tests. On a dedicated machine, run these sequentially as the operator:

```sh
OPENSBX_TEST_MKE2FS=1 go test ./internal/firecracker/rootfs -run '^TestLinuxFormatter$' -count=1 -v
go test -tags=firecrackerintegration ./internal/firecracker -run '^TestFirecracker(OfflineBoot|Integration)$' -count=1 -v
```

The offline test uses the distribution's static BusyBox. The service test
pulls `alpine:3.22`. Both Firecracker runners use the same packaged kit and
run the root-only network integration and real KVM tests before their E2E suite.
The CI Apple job requires an ephemeral arm64 runner, installs signed Apple
Container 1.7.1, prepares the recommended kernel and vminit, and stops the
ephemeral runtime afterward.

After checkout and before Go setup/builds or the Container installer, the Apple E2E job
performs a two-minute-bounded native Swift preflight using
[`VZVirtualMachine.isSupported`](https://developer.apple.com/documentation/virtualization/vzvirtualmachine/issupported).
Apple defines this as "A Boolean value that indicates whether the system supports
virtualization" and notes that, when unavailable, "no configuration is valid."
The job requires Apple Silicon hardware with usable Virtualization.framework;
a virtualized runner also needs its host to expose supported nested virtualization.
Host/Swift details, the framework result and (when unsupported) its validation
error are uploaded under `diagnostics/apple-virtualization*.log`. CPU counts and
`hw.optional` flags are not used as evidence of support.

To enable Apple Container E2E in CI and releases, set the repository Actions
variable `OPENSBX_APPLE_RUNNER` to the label of an
approved, isolated, disposable macOS 26+ runner with usable virtualization and
passwordless installer access. The job executes PR code and changes system
services; use a fresh host for each run. [GitHub-hosted macOS runners](https://docs.github.com/en/actions/reference/runners/github-hosted-runners)
do not support nested virtualization. With the variable unset, macOS still runs
unit and race tests. With it set, Apple Container E2E failures block publication.
Run `bash scripts/check-apple-virtualization.sh` on a prospective runner. It
compiles and signs the probe with `com.apple.security.virtualization` so an
unentitled interpreter cannot mask the hardware result. A positive preflight
still requires both E2E runs to pass.

On a fresh CI runner, preparation first starts the service with
`--disable-kernel-install --timeout 60`, avoiding the interactive kernel prompt
and waiting up to 60 seconds for the API. It then explicitly installs the
recommended kernel and pulls `ghcr.io/apple/containerization/vminit:0.54.0`.
The preparation step has an eight-minute limit; bootstrap output and service logs
are retained in the E2E diagnostics artifact. Preparation failures block both
E2E runs rather than skipping runtime prerequisites.

## Performance data collection

See [performance commands and prerequisites](docs/performance.md) and
[benchmark results](docs/benchmarks.md). Start with
`scripts/benchmark.sh --profile quick --runtime docker`. Live runs are
sequential, without race instrumentation. `.github/workflows/benchmarks.yml`
is separate from required verification. The weekly run requires a dedicated
runner configured by the maintainer. Timing changes never block releases.

## API documentation

Swagger is generated from annotations in the API handlers. When changing those
annotations, regenerate the checked-in artifacts with the pinned generator:

```sh
go run github.com/swaggo/swag/cmd/swag@v1.16.6 init \
  -g ./cmd/api/main.go -o docs --parseDependency --parseInternal
```

The generated `docs.go`, `swagger.json` and `swagger.yaml` are served at
`/swagger/index.html` when the server is running.

## Releases

Release maintainers create and push a version tag (for example, `v1.2.0`). The
`release.yml` workflow first calls the same reusable verification on the exact
tag commit SHA. Publication requires both Docker and Firecracker E2E variants and, when configured,
both Apple Container variants. It does not trust an unrelated main-branch run.
Only the publishing job has `contents: write`; verification has read permission.
GoReleaser `v2.14.1` builds and publishes binaries and checksums to GitHub Releases;
packaging configuration is in `.goreleaser.yml`. No circular workflow dependency
or release cancellation group is used.

After publication, a read-only job installs the exact release tag on a fresh
Docker runner and runs `bash scripts/test-quickstart.sh`. This exercises the
published downloads, daemon startup, pull, create, list, exec, removal and stop.
A post-publication failure is reported separately and does not undo a release.
