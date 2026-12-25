# OpenSBX

Run code you do not trust in disposable local sandboxes.

OpenSBX provides a local CLI, REST API and MCP tools to create sandboxes, run commands,
manage files, and expose app ports on your local machine.

**Start here:** [Use OpenSBX](docs/usage.md) · [Choose a runtime](docs/runtimes.md) · [Contribute](CONTRIBUTING.md) · [Architecture](docs/architecture.md)

## Quick start

Choose a local [runtime](docs/runtimes.md): Docker, Apple Container or
[Firecracker on Linux with KVM](docs/firecracker.md).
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
If you have existing state, see [execution database compatibility](docs/usage.md#existing-installations).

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
For a [named sandbox](docs/usage.md#names-tags-and-ensure), run
`opensbx sandbox ensure frontend --image node:22-alpine --tag project=demo`.
Repeat the command to reuse the same ID. Add `--start` to start a stopped sandbox.
Preview a [project workspace](docs/usage.md#project-workspaces) offline with
`opensbx create node:22-alpine --copy . --dry-run`. Remove `--dry-run` to
create the sandbox with the selected files in `/workspace`.
For a one-off command, `opensbx run node:22 -- node --version` removes its sandbox
after execution. Use `opensbx run -it node:22 -- sh` for an interactive shell.
See [templates and one-off runs](docs/usage.md#templates-and-one-off-runs) and
[binary files and directories](docs/usage.md#binary-files-and-directories).
For repeated short tasks, use `opensbx start --prewarm` or prepare an already
pulled image with `opensbx warm node:22-alpine`. See [single-use reserves and
history controls](docs/usage.md#prewarming).
Reuse a prepared filesystem with [snapshots and clones](docs/snapshots.md),
check [gVisor isolation](docs/gvisor.md), or use the [MCP agent tools](docs/mcp.md).
Use `opensbx help exec` for options. Management never auto-starts the server.
`opensbx stop` stops the daemon; `opensbx sandbox stop TARGET` stops one sandbox.
The CLI uses Cobra for command discovery, contextual help, interspersed flags and
native Bash/Zsh/Fish completion; run `opensbx completion --help` for setup commands.
For configuration, image import/export, completion and MCP, see
[Usage](docs/usage.md). The API reference is available at
`http://localhost:18089/swagger/index.html` while the server is running.

## Security defaults

OpenSBX uses `compatible` by default so development servers, package installs
and builds work without extra flags. Guests can write to their filesystem and
reach the network, including local services. Use `--network none` for offline
work, or `opensbx create node:22 --profile restricted` on Firecracker or Docker
with PID limits for a read-only root and additional isolation.

For package installs with local networks blocked, use
`opensbx create node:24 --network allowlist --allow-domain registry.npmjs.org`.
See [selective HTTP and HTTPS access](docs/security.md#selective-http-and-https-access)
for image requirements, TLS inspection and rule precedence.

The CLI authenticates automatically. Direct REST and MCP clients need a
[management token](docs/security.md#management-authentication).
See [isolation profiles and runtime limits](docs/security.md#profiles-and-controls)
before running untrusted code.

Command signals use verified guest PID/start-time identity, never argv matching
or guessed host PIDs. Docker prepares identity when shell/proc support is available;
shell-free images still execute directly, with signals unavailable for those commands.
Logs have bounded retention, and foreground
JSON capture is limited to 8 MiB total; see [output and safety limits](docs/usage.md#commands-output-and-interruption).

## Performance

On an Apple M5, [prewarming](docs/usage.md#prewarming) cut the median wait
for `echo ok` to print its first output from **370 to 33 ms on Docker Desktop**
and **807 to 80 ms on Apple Container**. Each mode ran five times, always in
a fresh sandbox. See [results and refill times](docs/benchmarks.md#single-use-prewarming).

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
