package docker

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"sort"
	"sync"
	"time"

	"opensbx/internal/database"
	"opensbx/internal/runtimeio"
	"opensbx/internal/sandbox"

	moby "github.com/moby/moby/client"
)

// runningCommand tracks a command that is currently executing.
type runningCommand struct {
	execID        string             // Docker exec instance ID
	sandboxID     string             // parent sandbox container ID
	cmd           []string           // original argv; never a signaling identity
	cancel        context.CancelFunc // cancels the exec context
	stdout        *ringBuffer        // captures stdout
	stderr        *ringBuffer        // captures stderr
	done          chan struct{}      // closed when command finishes
	attached      chan struct{}      // closed when the original attach attempt returns
	mu            sync.Mutex
	startErr      error
	exitCode      int
	finished      bool
	identityReady chan struct{}
	identityOnce  sync.Once
	guestPID      int
	guestStart    uint64
	identityErr   error
	streamErr     error
	persistErr    error
}

func (c *Client) clearCommands(id string) {
	c.commands.Range(func(key, value any) bool {
		rc := value.(*runningCommand)
		if rc.sandboxID == id {
			rc.cancel()
			c.commands.Delete(key)
		}
		return true
	})
}

// Close both log streams before waking waiters. Keep the completed command
// available for late log readers for five minutes.
func (c *Client) finishCommand(id string, rc *runningCommand) {
	rc.mu.Lock()
	streamErr := rc.streamErr
	rc.mu.Unlock()
	rc.stdout.closeWithError(streamErr)
	rc.stderr.closeWithError(streamErr)
	close(rc.done)
	time.AfterFunc(5*time.Minute, func() {
		c.commands.Delete(id)
	})
}

// generateCmdID creates a command ID: cmd_ + 40 hex chars.
func generateCmdID() string {
	b := make([]byte, 20)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return "cmd_" + hex.EncodeToString(b)
}

// ExecCommand creates and starts a command asynchronously inside a sandbox.
// Returns after a bounded identity probe and registration, without waiting for
// guest completion (no exit_code yet).
func (c *Client) ExecCommand(ctx context.Context, sandboxID string, req runtimeio.ExecCommandRequest) (runtimeio.CommandDetail, error) {
	unlock, lockErr := c.lifecycle.Lock(ctx, sandboxID)
	if lockErr != nil {
		return runtimeio.CommandDetail{}, lockErr
	}
	defer unlock()
	if err := c.repo.RequireIdle("docker", sandboxID); err != nil {
		return runtimeio.CommandDetail{}, err
	}
	// Verify sandbox is running.
	info, err := c.cli.ContainerInspect(ctx, sandboxID, moby.ContainerInspectOptions{})
	if err != nil {
		return runtimeio.CommandDetail{}, wrapNotFound(err)
	}
	if !info.Container.State.Running {
		return runtimeio.CommandDetail{}, sandbox.ErrNotRunning
	}
	if err := c.verifyStoredSecurity(ctx, sandboxID, info.Container); err != nil {
		return runtimeio.CommandDetail{}, err
	}
	if err := c.checkWorkingDir(ctx, sandboxID, req.Cwd); err != nil {
		return runtimeio.CommandDetail{}, err
	}

	cmdID := generateCmdID()
	now := time.Now().UnixMilli()

	// Build full command.
	fullCmd := append([]string{req.Command}, req.Args...)

	// Build env slice.
	var envSlice []string
	envKeys := make([]string, 0, len(req.Env))
	for key := range req.Env {
		envKeys = append(envKeys, key)
	}
	sort.Strings(envKeys)
	for _, key := range envKeys {
		envSlice = append(envSlice, key+"="+req.Env[key])
	}
	if info.Container.Config == nil {
		return runtimeio.CommandDetail{}, errors.New("runtime: Docker inspect did not return the original command environment")
	}
	restoreEnv, compatibleEnv := identityEnvironment(info.Container.Config.Env, req.Env)
	wrapped := false
	identityUnavailable := "shell-sensitive environment requires direct execution; command signals are unavailable"
	if compatibleEnv {
		wrapped, err = c.probeIdentity(ctx, sandboxID, cmdID, req.Cwd, envSlice)
		if err != nil {
			return runtimeio.CommandDetail{}, fmt.Errorf("runtime: Docker command identity probe: %w", err)
		}
		identityUnavailable = "guest /bin/sh, builtin kill/printf or readable /proc identity is unavailable; command signals are unsupported"
	}

	// Create Docker exec instance.
	execOpts := moby.ExecCreateOptions{
		AttachStdout: true,
		AttachStderr: true,
		Cmd:          fullCmd,
		Env:          envSlice,
	}
	if req.Cwd != "" {
		execOpts.WorkingDir = req.Cwd
	}
	if wrapped {
		execOpts.Cmd = []string{"/bin/sh", "-c", identityWrapperScript, "opensbx-command", cmdID}
		execOpts.Cmd = append(execOpts.Cmd, restoreEnv...)
		execOpts.Cmd = append(execOpts.Cmd, "--")
		execOpts.Cmd = append(execOpts.Cmd, fullCmd...)
		execOpts.Env = internalShellEnv(envSlice)
	}

	execCfg, err := c.cli.ExecCreate(ctx, sandboxID, execOpts)
	if err != nil {
		return runtimeio.CommandDetail{}, wrapNotFound(err)
	}

	// Set up ring buffers and tracking.
	stdoutBuf := newRingBuffer(defaultRingSize)
	stderrBuf := newRingBuffer(defaultRingSize)
	execCtx, cancel := context.WithCancel(context.Background())

	rc := &runningCommand{
		execID:        execCfg.ID,
		sandboxID:     sandboxID,
		cmd:           fullCmd,
		cancel:        cancel,
		stdout:        stdoutBuf,
		stderr:        stderrBuf,
		done:          make(chan struct{}),
		attached:      make(chan struct{}),
		identityReady: make(chan struct{}),
	}
	if !wrapped {
		rc.publishIdentity(0, 0, fmt.Errorf("%w: %s", sandbox.ErrUnsupported, identityUnavailable))
	}
	// Readers can see the row as soon as SQLite commits. Install the observer
	// first, but never attach (start the guest) until persistence succeeds.
	c.commands.Store(cmdID, rc)
	argsJSON, _ := json.Marshal(req.Args)
	if err := c.repo.SaveCommand(database.Command{
		ID: cmdID, SandboxID: sandboxID, Name: req.Command, Args: string(argsJSON),
		Cwd: req.Cwd, StartedAt: now,
	}); err != nil {
		c.commands.Delete(cmdID)
		cancel()
		rc.publishIdentity(0, 0, err)
		close(rc.attached)
		stdoutBuf.closeWithError(err)
		stderrBuf.closeWithError(err)
		close(rc.done)
		return runtimeio.CommandDetail{}, fmt.Errorf("save command: %w", err)
	}

	// Launch goroutine to attach and stream output.
	go func() {
		defer cancel()
		defer c.finishCommand(cmdID, rc)

		attached, err := c.cli.ExecAttach(execCtx, execCfg.ID, moby.ExecAttachOptions{})
		if err != nil {
			log.Printf("exec attach %s: %v", cmdID, err)
			rc.mu.Lock()
			rc.startErr = err
			rc.streamErr = fmt.Errorf("runtime: Docker exec attach failed: %w", err)
			rc.mu.Unlock()
			rc.publishIdentity(0, 0, err)
			close(rc.attached)
			return
		}
		defer attached.Close()
		stopClose := context.AfterFunc(execCtx, attached.Close)
		defer stopClose()
		close(rc.attached)

		// Demux stdout/stderr into ring buffers.
		var stderrWriter io.Writer = stderrBuf
		var identityFilter *identityStderr
		if wrapped {
			identityFilter = &identityStderr{rc: rc, nonce: cmdID}
			stderrWriter = identityFilter
		}
		streamErr := copyExecOutput(stdoutBuf, stderrWriter, attached.Reader)
		if identityFilter != nil {
			streamErr = identityFilter.finish(streamErr)
		}
		if streamErr != nil {
			rc.publishIdentity(0, 0, streamErr)
		}
		attached.Close()
		if streamErr != nil {
			rc.mu.Lock()
			rc.streamErr = streamErr
			rc.mu.Unlock()
			stdoutBuf.closeWithError(streamErr)
			stderrBuf.closeWithError(streamErr)
		}

		// A failed stream and a confirmed process exit can coexist. Record the
		// latter without suppressing the observation error for readers.
		exitCode, inspectErr := c.waitExecExit(execCtx, sandboxID, execCfg.ID)
		var persistErr error
		if inspectErr == nil {
			persistErr = c.persistCommandExit(cmdID, exitCode)
		} else if streamErr == nil {
			streamErr = fmt.Errorf("runtime: Docker command observation ended without confirmed termination: %w", inspectErr)
		}

		rc.mu.Lock()
		rc.exitCode = exitCode
		rc.finished = inspectErr == nil
		rc.streamErr = streamErr
		rc.persistErr = persistErr
		rc.mu.Unlock()
	}()

	return runtimeio.CommandDetail{
		ID:        cmdID,
		Name:      req.Command,
		Args:      req.Args,
		Cwd:       req.Cwd,
		SandboxID: sandboxID,
		StartedAt: now,
	}, nil
}

func (c *Client) persistCommandExit(id string, code int) error {
	at := time.Now().UnixMilli()
	if err := c.repo.UpdateCommandFinished(id, code, at); err == nil {
		return nil
	}
	// Retry only the idempotent metadata write with the same timestamp.
	time.Sleep(20 * time.Millisecond)
	if err := c.repo.UpdateCommandFinished(id, code, at); err != nil {
		log.Printf("persist Docker command %s result: %v", id, err)
		return fmt.Errorf("runtime: failed to persist Docker command result: %w", err)
	}
	return nil
}
