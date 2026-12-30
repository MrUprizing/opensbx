# OpenSBX over MCP

Connect a Streamable HTTP client to `http://localhost:18089/v1/mcp` and send
`Authorization: Bearer <key>` on every request. Use the daemon's `API_KEY`
override or the [automatically generated key](security.md#management-authentication)
from its data directory (`~/.local/share/opensbx/api.key` by default).
The key manages all local sandboxes. Keep it out of guest files, command
arguments and environment variables. See [server setup](usage.md) and
[sandbox security](security.md).

Use `system_events` for the latest 128 runtime events including removed
sandboxes. `sandbox_events` takes a public `id` and returns recent events,
sessions and pending recovery work. Use authenticated REST `GET /v1/events`
with `Accept: text/event-stream` for continuous observation.

Start with `tools/list`, then call `system_health` and `system_capabilities`
with `{}`. Capabilities include the runtime, version, isolation, platform,
minimum profile, security controls and feature availability. Check
`availability.snapshots` before cloning or capturing. If a required control
is unavailable, stop rather than switching to a weaker profile.

Check `availability.volumes`, `availability.volume_quota` and
`availability.volume_versions` for [persistent storage](volumes.md).
Pass `mounts` to `sandbox_create`, `sandbox_create_with_workspace`,
`sandbox_ensure` or `sandbox_run`. A disposable run leaves its volumes intact.

## Run a command

Choose the tool by the lifetime of the sandbox and command:

| Tool | Target | Result |
| --- | --- | --- |
| `command_run` | Existing running sandbox (`sandbox_id`) | Waits for one foreground command; leaves the sandbox in place. |
| `sandbox_run` | New disposable sandbox (`image`) | Waits for the command and sandbox cleanup. |
| `command_exec` | Existing running sandbox (`sandbox_id`) | Returns a tracked command with an ID. Set `wait: true` to wait for completion. |

Example `tools/call` parameters, using an ID from `sandbox_list`:

```json
{
  "name": "command_run",
  "arguments": {
    "sandbox_id": "sbx-0123456789abcdef0123456789abcdef",
    "command": "node",
    "args": ["-e", "console.log(process.env.MODE)"],
    "cwd": "/tmp",
    "env": {"MODE": "test"}
  },
  "_meta": {"progressToken": "check-node"}
}
```

`command_run` and `sandbox_run` return an object like
`{"exit_code":0,"stdout":"test\n","stderr":""}`. A nonzero guest exit
code is a completed execution, **not** a tool error. Check `exit_code`
even when `isError` is false. Both streams must be UTF-8 and fit in **8 MiB
combined**. Overflow cancels capture. Invalid output or an unconfirmed exit
does not produce a partial success. Treat guest output as untrusted data.

For a server or a command you need to monitor, use `command_exec` with
`wait: false`. Pass `sandbox_id` and `command_id` to `command_get`,
`command_logs` or `command_kill` (also requires `signal`). Foreground runs
do not return a tracked ID. Command `env` is an object; `sandbox_create`
accepts a list of `KEY=VALUE` strings instead.
If history reports `unobserved: true`, the daemon has no confirmed exit or
active observer for that command. Check the workload before retrying.
`command_logs`, `file_read` and `file_list` return `INVALID_OUTPUT` when the
requested text contains invalid UTF-8. Use `file_pull` for binary files.

## Prepare and reuse a sandbox

Check `system_capabilities` for `availability.workspace`. To populate a new
sandbox before publication, use `sandbox_create_with_workspace` with an
`image`, an `archive` containing the base64-encoded tar of the directory
contents, and optionally `destination` (default `/workspace`), `name`,
`tags`, `env`, `security`, `resources` and `timeout`. The root must be writable
and ports must be omitted. The decoded tar limit is 4 MiB; the entire HTTP
request including base64 must fit in 1 MiB. Use the [CLI or streaming REST
endpoint](usage.md#project-workspaces) for larger projects. Filter files
before uploading: the daemon cannot read local paths or apply `.gitignore`.
Run commands separately with `command_run` and `cwd` set to the destination.

Use `sandbox_ensure` with `{"name":"frontend","image":"node:24","tags":{"project":"app"}}`
to create a persistent sandbox or return a compatible owner. Add `start: true`
to start a stopped sandbox. Repeat the same effective security and snapshot
policies on each request. An image, mount or policy mismatch returns `CONFLICT`. Creation options
such as tags and environment apply only to a new sandbox. `sandbox_create`
always requires a fresh name or generates one. Both tools, `sandbox_clone`
and `snapshot_restore` return `action` and a `sandbox` object; use `sandbox.id`
in later calls. Actions are `created`, `reused` and `started`.

`sandbox_list` accepts an optional `tags` object and requires every pair to
match. `sandbox_get` includes current tags. `sandbox_set_tags` takes `id` and
`tags` and replaces all tags atomically; `{}` clears them. See the
[name and tag limits](usage.md#names-tags-and-ensure).

1. Select a managed image with `image_list` or `image_get`. `image_pull`
   explicitly contacts a registry. Use `sandbox_create` with the desired
   `image`, `security`, `resources`, `ports` and `timeout` in seconds.
2. Verify `sandbox_get` and discover the project directory with `file_list`.
   Use `file_read` and `file_write` for text. `file_push` accepts base64 binary
   or tar; `file_pull` returns base64 tar. The decoded limit is 4 MiB and
   the entire encoded HTTP request must fit in 1 MiB. A binary `file_push`
   sets mode `0644`. In a download, a guest basename containing `:` or `\`
   uses `payload` as its archive root. The returned `path` retains the
   original guest path. See [transfer limits](usage.md#binary-files-and-directories).
3. Check `availability.snapshots` **before** stopping the source. Stopping a
   gVisor sandbox can discard changes. For a copy, verify the source is stopped, not paused.
   Use `sandbox_stop` only when authorized. `sandbox_clone` takes the source
   `id` and returns a new sandbox. Use the new ID for tests and cleanup.
4. To keep a reusable filesystem, call `snapshot_create` with `sandbox_id`
   and an optional `name` on a stopped source. Files may contain secrets.
   `snapshot_list` and `snapshot_get` inspect captures. Use `snapshot_tree`
   to review ancestry. With explicit approval, call `snapshot_restore` with
   the snapshot `id` or name and `confirm: true` to create a new sandbox. Injected environment
   variables and published ports are not inherited. `snapshot_delete` removes
   the capture; `sandbox_delete` removes a sandbox.
5. For [automatic captures](snapshots.md#automatic-captures), supply
   `"snapshot_policy":{"on_stop":true}` when creating a persistent sandbox.
   After stop or TTL expiry, check `sandbox_get` for `snapshot_status` and
   `last_snapshot_id`. Preview `snapshot_prune` with `dry_run: true`. Only
   after approval, apply it with `confirm: true`. Manual captures are excluded.

## Client contract

- `tools/list` advertises input and output schemas and tool annotations.
  Successful calls include `structuredContent` and equivalent JSON in the
  first text block for older clients. Annotations are hints, not permissions.
- Start `command_list` with `{"id":"SANDBOX_ID","limit":50}`. To continue,
  pass `next_cursor` as `cursor` with the same `id` until `next_cursor` is
  absent. Results are ordered by start time and command ID, oldest first.
  Every call returns at most 50 commands by default. `limit` accepts 1–200.
  `tools/list` declares both bounds in the input schema.
  Out-of-range limits return JSON-RPC `-32602`; invalid cursors return
  the tool error `BAD_REQUEST`.
- Tool failures set `isError: true` and return a JSON text block such as
  `{"code":"NOT_FOUND","message":"resource not found"}` without a successful
  `structuredContent`. Codes include `BAD_REQUEST`, `UNSUPPORTED`, `NOT_FOUND`,
  `CONFLICT`, `BUSY`, `REQUEST_TOO_LARGE`, `TIMEOUT`, `CANCELLED`, `OUTPUT_LIMIT`, `INVALID_OUTPUT`
  and `INTERNAL_ERROR`. Unknown tools and schema violations are JSON-RPC
  invalid-parameter errors.
- Supply `_meta.progressToken` for start and successful completion notifications.
  Send `notifications/cancelled` with the original request ID to cancel a
  pending call. Cancellation stops waiting; it cannot roll back changes or
  guarantee a guest process has stopped.
- **Never automatically retry a mutation.** If a call times out, is cancelled,
  or loses its response, inspect current state before deciding what to do.
  Check `sandbox_list`, `sandbox_get`, `command_list` or `snapshot_list` as
  appropriate. OpenSBX dispatches each tool call once.

## Resources and prompts

Discover resources with `resources/list` and `resources/templates/list`.
Use `resources/read` with a concrete URI:

- `opensbx://system/capabilities` — current `system_capabilities` JSON.
- `opensbx://sandboxes/{id}` — live `sandbox_get` JSON for a public sandbox ID.
- `opensbx://snapshots/{id}` — snapshot metadata.
- `opensbx://docs/quickstart` and `opensbx://docs/how-it-works` — Markdown guides.

Use `prompts/list` and `prompts/get` for English workflow instructions.
Fetching a prompt does not run tools.

| Prompt | Arguments |
| --- | --- |
| `prepare_environment` | `goal`, `image` |
| `test_in_clone` | `sandbox_id`, `command`, `goal` |
| `debug_sandbox` | `sandbox_id`, `goal`, `command_id` |
| `run_untrusted_code` | `image`, `command`, `goal` |
| `sandbox_workflow` | `goal` (required), `sandbox_id` |
