package applecontainer

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"opensbx/internal/database"
	"opensbx/internal/runtimeio"
	domain "opensbx/internal/sandbox"
)

const commandLogLimit = 256 << 10
const maxTrackedCommands = 128

// Apple can append duplicate --env keys. Export overrides after shell startup
// so direct executables see exactly one value per key. The empty
// separator keeps executable names containing '=' out of the export loop.
const execPayload = `
while [ -n "$1" ]; do export "$1" || exit 125; shift; done
shift
exec "$@"
`

func wrappedPayload(args []string, info containerInfo, req runtimeio.ExecCommandRequest) []string {
	// The shell may reset these even if the caller supplied no override.
	for _, key := range []string{"PWD", "SHLVL", "IFS"} {
		if _, ok := req.Env[key]; ok {
			continue
		}
		for _, entry := range info.Configuration.InitProcess.Environment {
			if strings.HasPrefix(entry, key+"=") {
				args = append(args, entry)
				break
			}
		}
	}
	for _, key := range slices.Sorted(maps.Keys(req.Env)) {
		args = append(args, key+"="+req.Env[key])
	}
	return append(append(args, "", req.Command), req.Args...)
}

// The subshell isolates scratch variables and umask. $$ identifies the
// parent that will exec the payload, preserving its PID and start time.
// Remove the private directory before exec: a stopped guest cannot run a
// cleanup command, and snapshots include its writable filesystem.
const commandWrapper = `
(
umask 077
set -f
dir=$1; token=$2
command -p mkdir "$dir" || exit 125
trap 'command -p rm -f "$dir/identity.tmp" "$dir/identity"; command -p rmdir "$dir"' EXIT
IFS= read -r stat < "/proc/$$/stat" || exit 125
rest=${stat##*) }
start=$(set -- $rest; shift 19; printf '%s' "$1")
case "$start" in ''|*[!0-9]*) exit 125;; esac
printf '%s %s %s\n' "$token" "$$" "$start" > "$dir/identity.tmp" || exit 125
command -p mv "$dir/identity.tmp" "$dir/identity" || exit 125
IFS= read -r gate || exit 125
[ "$gate" = "$token" ] || exit 125
command -p rm "$dir/identity" && command -p rmdir "$dir" || exit 125
trap - EXIT
) || exit 125
shift 2
` + execPayload

// Numeric signals here are Linux guest signal numbers, not Darwin numbers.
// The /proc check narrows but cannot remove the check-to-kill kernel race.
const signalWrapper = `
pid=$1; expected=$2; signal=$3
case "$pid:$expected:$signal" in *[!0-9:]*) exit 125;; esac
[ "$pid" -gt 1 ] || exit 125
IFS= read -r stat < "/proc/$pid/stat" || exit 124
rest=${stat##*) }
actual=$(set -- $rest; shift 19; printf '%s' "$1")
[ "$actual" = "$expected" ] || exit 124
kill -"$signal" "$pid"
`

type commandRegistration struct {
	ready   chan struct{}
	started *runningCommand // Read by waiters only after ready closes.
}

type runningCommand struct {
	sandboxID      string
	process        Process
	stdout, stderr *boundedBuffer
	done           chan struct{}
	mu             sync.Mutex
	detail         runtimeio.CommandDetail
	pid, start     string
	persistErr     error
}

func (r *runningCommand) snapshot() (runtimeio.CommandDetail, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	d := r.detail
	d.Args = slices.Clone(d.Args)
	return d, r.persistErr
}
func commandDetail(row database.Command) runtimeio.CommandDetail {
	args := []string{}
	_ = json.Unmarshal([]byte(row.Args), &args)
	return runtimeio.CommandDetail{ID: row.ID, Name: row.Name, Args: args, Cwd: row.Cwd, SandboxID: row.SandboxID, StartedAt: row.StartedAt, FinishedAt: row.FinishedAt, ExitCode: row.ExitCode}
}
func (c *Client) commandRow(ctx context.Context, sandbox, id string) (*database.Command, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if _, err := c.owned(sandbox); err != nil {
		return nil, err
	}
	row, err := c.repo.WithContext(ctx).FindCommandByID(id)
	if err != nil {
		return nil, err
	}
	if row == nil || row.SandboxID != sandbox {
		return nil, domain.ErrCommandNotFound
	}
	return row, nil
}

func (c *Client) ExecCommand(ctx context.Context, sandbox string, req runtimeio.ExecCommandRequest) (runtimeio.CommandDetail, error) {
	if err := validateCommandInput(req); err != nil {
		return runtimeio.CommandDetail{}, errors.Join(domain.ErrInvalidInput, err)
	}
	unlock, lockErr := c.lifecycle.Lock(ctx, sandbox)
	if lockErr != nil {
		return runtimeio.CommandDetail{}, lockErr
	}
	defer unlock()
	var zero runtimeio.CommandDetail
	if err := c.repo.RequireIdle("container", sandbox); err != nil {
		return zero, err
	}
	info, err := c.runningInfo(ctx, sandbox)
	if err != nil {
		return zero, err
	}
	return c.startCommand(sandbox, info, req)
}

func (c *Client) reserveCommand(id string, pending *commandRegistration) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.commands)+len(c.pendingCommands) >= maxTrackedCommands {
		// Evict only completed log buffers. Persistent metadata remains available.
		var oldest string
		var at int64
		for id, r := range c.commands {
			select {
			case <-r.done:
				if oldest == "" || r.detail.StartedAt < at {
					oldest, at = id, r.detail.StartedAt
				}
			default:
			}
		}
		if oldest == "" {
			return errors.New("too many active commands (maximum 128)")
		}
		delete(c.commands, oldest)
	}
	if c.pendingCommands == nil {
		c.pendingCommands = make(map[string]*commandRegistration)
	}
	c.pendingCommands[id] = pending
	return nil
}

func (c *Client) startCommand(sandbox string, info containerInfo, req runtimeio.ExecCommandRequest) (runtimeio.CommandDetail, error) {
	var zero runtimeio.CommandDetail
	args := []string{"exec", "--interactive"}
	if req.Cwd != "" {
		args = append(args, "--workdir="+req.Cwd)
	}
	id, err := randomID("cmd_")
	if err != nil {
		return zero, err
	}
	pending := &commandRegistration{ready: make(chan struct{})}
	if err := c.reserveCommand(id, pending); err != nil {
		return zero, err
	}
	// Reserve the ID before the row becomes visible. Publish even a failed
	// handshake if a process started: its waiter still owns completion.
	defer func() {
		c.mu.Lock()
		delete(c.pendingCommands, id)
		if len(c.pendingCommands) == 0 {
			c.pendingCommands = nil
		}
		if pending.started != nil {
			c.commands[id] = pending.started
		}
		c.mu.Unlock()
		close(pending.ready)
	}()
	dir := "/tmp/opensbx-" + id
	args = append(args, sandbox, "/bin/sh", "-c", commandWrapper, "opensbx-command", dir, id)
	args = wrappedPayload(args, info, req)
	encoded, err := json.Marshal(req.Args)
	if err != nil {
		return zero, err
	}
	row := database.Command{ID: id, SandboxID: sandbox, Name: req.Command, Args: string(encoded), Cwd: req.Cwd, StartedAt: c.now().UnixMilli()}
	if err := c.repo.SaveCommand(row); err != nil {
		return zero, err
	}
	r := &runningCommand{sandboxID: sandbox, detail: commandDetail(row), done: make(chan struct{}), stdout: &boundedBuffer{limit: commandLogLimit, tail: true}, stderr: &boundedBuffer{limit: commandLogLimit, tail: true}}
	input, gate, err := c.openPipe()
	if err != nil {
		_ = c.repo.UpdateCommandFinished(id, 125, c.now().UnixMilli())
		return zero, errors.New("cannot create command input pipe")
	}
	p, err := c.runner.Start(args, input, r.stdout, r.stderr)
	if err != nil {
		_ = input.Close()
		_ = gate.Close()
		_ = c.repo.UpdateCommandFinished(id, 125, c.now().UnixMilli())
		return zero, safeError(err)
	}
	r.process = p
	pending.started = r
	// Disconnecting the HTTP caller does not cancel an accepted guest command.
	ready, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	defer gate.Close()
	go func() {
		err := p.Wait()
		_ = input.Close()
		cancel() // Interrupt an identity probe if the CLI exited during launch.
		// Synchronize with the gate write even if the guest exits immediately.
		r.mu.Lock()
		released := r.pid != ""
		r.mu.Unlock()
		exit := 125
		if released && err == nil {
			exit = 0
		} else if released {
			var e interface{ ExitCode() int }
			if errors.As(err, &e) {
				exit = e.ExitCode()
			}
		}
		at := c.now().UnixMilli()
		persistErr := c.repo.UpdateCommandFinished(id, exit, at)
		r.mu.Lock()
		r.detail.ExitCode = &exit
		r.detail.FinishedAt = &at
		r.persistErr = persistErr
		r.mu.Unlock()
		close(r.done)
	}()
	// Give the interactive exec a head start. An immediate second CLI often
	// reaches the guest before the wrapper publishes its identity.
	for delay := 5 * time.Millisecond; ; delay = 25 * time.Millisecond {
		select {
		case <-ready.Done():
			if errors.Is(ready.Err(), context.Canceled) {
				<-r.done
				pending.started = nil // No guest ran; do not publish CLI diagnostics as logs.
				return zero, errors.Join(errors.New("runtime: Apple container CLI exited before guest command launch; payload was not released"), r.persistErr)
			}
			_ = gate.Close()
			_ = p.Kill()
			return zero, errors.New("guest command handshake timed out; payload was not released")
		case <-time.After(delay):
		}
		b, readErr := c.run(ready, nil, "exec", sandbox, "/bin/sh", "-c", `command -p cat "$1/identity"`, "opensbx-identity", dir)
		if readErr != nil || ready.Err() != nil {
			continue
		}
		fields := strings.Fields(string(b))
		if len(fields) != 3 || fields[0] != id {
			return zero, errors.New("invalid guest command identity")
		}
		pid, e1 := strconv.ParseUint(fields[1], 10, 32)
		start, e2 := strconv.ParseUint(fields[2], 10, 64)
		if e1 != nil || e2 != nil || pid <= 1 || start == 0 {
			return zero, errors.New("invalid guest PID identity")
		}
		r.mu.Lock()
		_, err = io.WriteString(gate, id+"\n")
		if err == nil {
			r.pid, r.start = fields[1], fields[2]
		}
		r.mu.Unlock()
		if err != nil {
			return zero, errors.New("guest command handshake failed")
		}
		return r.snapshot()
	}
}
