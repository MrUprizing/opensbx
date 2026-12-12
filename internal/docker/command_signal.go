package docker

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"opensbx/internal/runtimeio"
	"opensbx/internal/sandbox"

	moby "github.com/moby/moby/client"
)

// KillCommand sends a signal to a running command.
func (c *Client) KillCommand(ctx context.Context, sandboxID, cmdID string, signal int) (runtimeio.CommandDetail, error) {
	if err := ctx.Err(); err != nil {
		return runtimeio.CommandDetail{}, err
	}
	if signal < 1 || signal > 64 {
		return runtimeio.CommandDetail{}, fmt.Errorf("%w: Linux signal must be between 1 and 64", sandbox.ErrInvalidInput)
	}
	// Look up running command.
	v, ok := c.commands.Load(cmdID)
	if !ok {
		// Check if it exists in DB.
		dbCmd, err := c.repo.FindCommandByID(cmdID)
		if err != nil {
			return runtimeio.CommandDetail{}, err
		}
		if dbCmd == nil {
			return runtimeio.CommandDetail{}, sandbox.ErrCommandNotFound
		}
		if dbCmd.SandboxID != sandboxID {
			return runtimeio.CommandDetail{}, sandbox.ErrCommandNotFound
		}
		return runtimeio.CommandDetail{}, sandbox.ErrCommandFinished
	}

	rc := v.(*runningCommand)
	rc.mu.Lock()
	if rc.sandboxID != sandboxID {
		rc.mu.Unlock()
		return runtimeio.CommandDetail{}, sandbox.ErrCommandNotFound
	}
	rc.mu.Unlock()
	if err := c.waitCommandRunning(ctx, rc); err != nil {
		return runtimeio.CommandDetail{}, err
	}

	if err := ctx.Err(); err != nil {
		return runtimeio.CommandDetail{}, err
	}
	pid, start, err := c.waitGuestIdentity(ctx, rc)
	if err != nil {
		return runtimeio.CommandDetail{}, err
	}
	result, err := c.runIdentityHelper(ctx, sandboxID, moby.ExecCreateOptions{
		Cmd: []string{"/bin/sh", "-c", identitySignalScript, "opensbx-signal", strconv.Itoa(pid), strconv.FormatUint(start, 10), strconv.Itoa(signal)},
		Env: internalShellEnv(nil),
	})
	if err != nil {
		return runtimeio.CommandDetail{}, fmt.Errorf("guest command signal was not confirmed: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return runtimeio.CommandDetail{}, err
	}
	if result.exitCode != 0 {
		return runtimeio.CommandDetail{}, fmt.Errorf("guest command signal was not confirmed: identity helper exited with status %d", result.exitCode)
	}
	expected := fmt.Sprintf("OPENSBX_SIGNAL %d %d %d\n", pid, start, signal)
	if result.stdout != expected || result.stderr != "" {
		return runtimeio.CommandDetail{}, errors.New("guest command signal was not confirmed: invalid helper acknowledgment")
	}
	select {
	case <-rc.done:
	case <-time.After(500 * time.Millisecond):
	case <-ctx.Done():
		return runtimeio.CommandDetail{}, ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		return runtimeio.CommandDetail{}, err
	}
	return c.GetCommand(ctx, sandboxID, cmdID)
}

// Both the HTTP upgrade and Running=true can precede native process creation.
// Docker publishes a positive PID only after its exec process Start succeeds.
// Use it solely as a start acknowledgment, never as a guest-namespace kill PID.
// A canceled kill never cancels the payload.
func (c *Client) waitCommandRunning(ctx context.Context, rc *runningCommand) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	terminal := func() error {
		rc.mu.Lock()
		defer rc.mu.Unlock()
		if rc.startErr != nil {
			return rc.startErr
		}
		if rc.streamErr != nil {
			return rc.streamErr
		}
		if rc.finished {
			return sandbox.ErrCommandFinished
		}
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := terminal(); err != nil {
		return err
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-rc.done:
		if err := terminal(); err != nil {
			return err
		}
		return sandbox.ErrCommandFinished
	case <-rc.attached:
	}
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := terminal(); err != nil {
			return err
		}
		inspect, err := c.cli.ExecInspect(ctx, rc.execID, moby.ExecInspectOptions{})
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := terminal(); err != nil {
			return err
		}
		if inspect.Running && inspect.PID > 0 {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-rc.done:
			if err := terminal(); err != nil {
				return err
			}
			return sandbox.ErrCommandFinished
		case <-ticker.C:
		}
	}
}
