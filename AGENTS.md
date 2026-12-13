# OpenSBX

## Local runs

- `go build -o ./bin/opensbx ./cmd/api` builds both CLI and daemon. Use the Go version in `go.mod` for CI parity, especially for the pinned analyzers in `CONTRIBUTING.md`.
- For manual smoke tests, launch the binary from a clean working directory and export a fresh `OPENSBX_DATA_DIR` for the whole session. Either `sandbox.db` or `sandbox-container.db` in the working directory blocks normal startup even with a new data directory. Leave legacy databases in place.
- Sandbox commands use `internal/client` against a running daemon. `opensbx image` uses `internal/images` directly. Pull explicitly with `opensbx image pull IMAGE`; a native runtime cache hit does not populate the shared OCI catalog.

## Change boundaries

- Convert public `models` in `internal/api`. Put shared REST/MCP policy in `internal/service`, runtime contracts in `internal/sandbox`, and public-to-native ID translation in `internal/runtimeio`.
- For lifecycle changes, check both `internal/docker` and `internal/applecontainer`. Persist operation intents before native create/start/restart/stop/delete, keep native I/O outside SQLite transactions, and preserve explicit recovery before listen. See `docs/architecture.md` for ownership and locking rules.
- `proxy.LocalHandler` dispatches by original Host before Gin sees the path. Even `/v1/mcp` and `/swagger/` on sandbox hosts must reach the sandbox.
- After changing Swagger annotations or documented schemas, regenerate `docs/docs.go`, `docs/swagger.json` and `docs/swagger.yaml` from the repo root:
  ```sh
  go run github.com/swaggo/swag/cmd/swag@v1.16.6 init -g ./cmd/api/main.go -o docs --parseDependency --parseInternal
  ```

## Verification

- `go test ./...` and `go test -race ./...` need no container runtime. Focused example: `go test ./internal/proxy -run '^TestLocalHandlerDispatchesOriginalHostAndPreservesEveryPath$' -count=1`.
- CI enforces gofmt on changed Go files only. The macOS 26 gate requires 99% aggregate statement coverage using `-coverpkg=./...` and `scripts/coverage.awk`. See `CONTRIBUTING.md` for reproduction and `.github/workflows/verify.yml` for tagged vet and fuzz checks.
- Docker integration can silently skip without Docker. Require it as CI does: `OPENSBX_REQUIRE_DOCKER_INTEGRATION=1 go test -tags=integration ./... -run '^TestIntegration' -count=1 -timeout=15m`.
- Run `go test -tags=e2e ./e2e -run '^TestEndToEnd$' -count=1 -timeout=12m` as a whole, alone on its runtime. Scenarios share state. Docker is the default; see `e2e/README.md` for Apple Container and registry prerequisites.
- E2E `go test -race` instruments only the harness. To check the daemon, build it with `CGO_ENABLED=1 go build -race -o ./bin/opensbx-race ./cmd/api` and pass `OPENSBX_E2E_BINARY="$PWD/bin/opensbx-race"` to the E2E command.
