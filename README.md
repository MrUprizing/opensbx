# OpenSBX

Run code you do not trust in disposable local sandboxes.

OpenSBX provides a local CLI, REST API and MCP tools to create sandboxes, run commands,
manage files, and expose app ports on your local machine.

**Start here:** [Use OpenSBX](docs/usage.md) · [Choose a runtime](docs/runtimes.md) · [Contribute](CONTRIBUTING.md) · [Architecture](docs/architecture.md)

## Quick start

Start a local [Docker or Apple Container runtime](docs/runtimes.md).
On Linux or macOS, install the [latest CLI release](https://github.com/MrUprizing/opensbx/releases/latest):

```sh
curl -fsSL https://raw.githubusercontent.com/MrUprizing/opensbx/main/scripts/install.sh | bash
```

The [installer](docs/usage.md#install-and-start) verifies the archive's SHA-256
checksum and installs the binary directly. Alternatively, build from a checkout
with **Go 1.26.12+**:

```sh
go build -o ./bin/opensbx ./cmd/api
export PATH="$PWD/bin:$PATH"
```

In the same terminal, start OpenSBX, prepare an image, run a command and delete
the sandbox. On Apple Container, replace `--runtime docker` with `--runtime container`.
If your working directory contains a legacy `sandbox.db` or `sandbox-container.db`,
follow the [migration instructions](docs/usage.md#existing-installations) first.

```sh
opensbx start --runtime docker
opensbx image pull node:22-alpine

SANDBOX_ID=$(opensbx create node:22-alpine --ttl 15m --quiet)
opensbx ls
opensbx exec "$SANDBOX_ID" -- node --version
opensbx rm "$SANDBOX_ID"
```

Stop the server gracefully when you are done:

```sh
opensbx stop
```

Image pulls are explicit; images already cached by the runtime are not imported
automatically. Use `opensbx doctor` to check local prerequisites and server access.
For a one-off command, `opensbx run node:22 -- node --version` removes its sandbox
after execution. Use `opensbx run -it node:22 -- sh` for an interactive shell.
See [templates and one-off runs](docs/usage.md#templates-and-one-off-runs) and
[binary files and directories](docs/usage.md#binary-files-and-directories).
Reuse a prepared filesystem with [snapshots and clones](docs/snapshots.md),
check [gVisor isolation](docs/gvisor.md), or use the [MCP agent tools](docs/mcp.md).
Use `opensbx help exec` for options. Management never auto-starts the server.
`opensbx stop` stops the daemon; `opensbx sandbox stop TARGET` stops one sandbox.
The CLI uses Cobra for command discovery, contextual help, interspersed flags and
native Bash/Zsh/Fish completion; run `opensbx completion --help` for setup commands.
For configuration, image import/export, completion, MCP and migration, see
[Usage](docs/usage.md). The API reference is available at
`http://localhost:18089/swagger/index.html` while the server is running.

For offline work, use `opensbx create node:22 --network none` without published
ports. On Docker with PID limits, `--profile restricted` also makes the root
read-only, bounds `/tmp` and process count, drops all capabilities and prevents
privilege gains on exec. See [isolation profiles and runtime limits](docs/security.md)
before running untrusted code.

Command signals use verified guest PID/start-time identity, never argv matching
or guessed host PIDs. Docker prepares identity when shell/proc support is available;
shell-free images still execute directly, with signals unavailable for those commands.
Logs have bounded retention, and foreground
JSON capture is limited to 8 MiB total; see [output and safety limits](docs/usage.md#commands-output-and-interruption).

## Performance

On an Apple M5 with 24 GiB of RAM, a new disposable sandbox produced its
first `echo ok` output in **384 ms on Docker Desktop** and **856 ms on Apple
Container** (medians, prepared image). Each backend ran five rounds of 20
iterations with the same ARM64 Node image, one CPU and 1 GiB per sandbox.

| Local operation | Docker Desktop 29.10.1 p50 / p95 | Apple Container 1.7.1 p50 / p95 |
| --- | ---: | ---: |
| Create a sandbox | 371 / 440 ms | 775 / 856 ms |
| First output in a new sandbox | 384 / 449 ms | 856 / 930 ms |
| Ephemeral run including deletion | 422 / 492 ms | 951 / 4,082 ms |
| Run `true` in an existing sandbox | 26 / 39 ms | 71 / 87 ms |
| Start a stopped sandbox | 41 / 60 ms | 473 / 533 ms |
| Stop a sandbox | 32 / 42 ms | 81 / 90 ms |
| Restart a running sandbox | 75 / 92 ms | 538 / 651 ms |
| Delete a running sandbox | 37 / 46 ms | 83 / 91 ms |

Both completed 6,000 mixed HTTP requests at 20 requests/s without errors or
drops. This is a local baseline, not a capacity limit. Docker Desktop used
a two-vCPU VM with 3.83 GiB; Apple Container runs individual Linux VMs.

On Apple, [occasional slow native cleanup](docs/benchmarks/latency.md#apple-cleanup-after-first-output)
increased the p95 for disposable runs despite faster first output.

[Results and raw samples](docs/benchmarks/results/2026-12-12-optimized/README.md) ·
[Before and after](docs/benchmarks/results/2026-12-12-optimized/comparison.md) ·
[Reproduce the benchmarks](docs/benchmarks/README.md) ·
[Methodology](docs/benchmarks/methodology.md)

## Sponsors

Thanks to these amazing people for supporting this project:

<table>
  <tr>
    <td align="center">
      <a href="https://github.com/camilocbarrera">
        <img src="https://avatars.githubusercontent.com/u/85809276?v=4" width="80" alt="camilocbarrera" /><br />
        <sub><b>Cris</b></sub>
      </a>
    </td>
    <td align="center">
      <a href="https://github.com/cuevaio">
        <img src="https://avatars.githubusercontent.com/u/83598208?v=4" width="80" alt="cuevaio" /><br />
        <sub><b>anthony</b></sub>
      </a>
    </td>
  </tr>
</table>

Become a sponsor on [GitHub Sponsors](https://github.com/sponsors/MrUprizing).

## License

[Apache License 2.0](LICENSE)
