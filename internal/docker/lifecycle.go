package docker

import (
	"context"
	"errors"
	"fmt"
	"time"

	"opensbx/internal/database"
	"opensbx/internal/runtimeio"
	"opensbx/internal/sandbox"

	"github.com/containerd/errdefs"
	"github.com/moby/moby/api/types/container"
	moby "github.com/moby/moby/client"
)

// Start starts a stopped sandbox and re-schedules the auto-stop timer.
// Returns ErrAlreadyRunning (409) if the sandbox is already running.
func (c *Client) Start(ctx context.Context, id string) (runtimeio.RestartResponse, error) {
	unlock, lockErr := c.lifecycle.Lock(ctx, id)
	if lockErr != nil {
		return runtimeio.RestartResponse{}, lockErr
	}
	defer unlock()
	// Check current state to return a meaningful conflict error.
	pre, err := c.cli.ContainerInspect(ctx, id, moby.ContainerInspectOptions{})
	if err != nil {
		return runtimeio.RestartResponse{}, wrapNotFound(err)
	}
	if pre.Container.State == nil {
		return runtimeio.RestartResponse{}, sandbox.ErrNotRunning
	}
	if pre.Container.State.Running {
		return runtimeio.RestartResponse{}, sandbox.ErrAlreadyRunning
	}

	deadline := time.Now().Add(runtimeio.DefaultTTL)
	op, err := c.repo.BeginOperation("docker", id, "start", &deadline)
	if err != nil {
		return runtimeio.RestartResponse{}, err
	}
	defer c.retryOperation(*op)
	if err := c.checkOwnership(ctx, *op); err != nil {
		return runtimeio.RestartResponse{}, err
	}
	if _, err := c.cli.ContainerStart(ctx, id, moby.ContainerStartOptions{}); err != nil {
		return runtimeio.RestartResponse{}, wrapNotFound(err)
	}

	c.scheduleDeadline(id, deadline, time.Until(deadline))

	info, err := c.cli.ContainerInspect(ctx, id, moby.ContainerInspectOptions{})
	if err != nil {
		return runtimeio.RestartResponse{}, wrapNotFound(err)
	}
	if err := c.verifyStarted(ctx, *op, info.Container); err != nil {
		return runtimeio.RestartResponse{}, err
	}

	var expiresAt *time.Time
	if entry := c.getTimerEntry(id); entry != nil {
		ea := entry.expiresAt
		expiresAt = &ea
	}

	ports := extractPorts(info.Container.NetworkSettings.Ports)

	if dbErr := c.repo.CompleteOperation(*op, database.JSONMap(ports), &deadline); dbErr != nil {
		c.StopEgress(id)
		return runtimeio.RestartResponse{}, fmt.Errorf("persist ports for sandbox %s: %w", id, dbErr)
	}

	return runtimeio.RestartResponse{
		Status:    "started",
		Ports:     portKeys(ports),
		ExpiresAt: expiresAt,
	}, nil
}

// Stop stops a running sandbox and cancels its expiration timer.
// Returns ErrAlreadyStopped (409) if the sandbox is not running.
func (c *Client) Stop(ctx context.Context, id string) error {
	unlock, lockErr := c.lifecycle.Lock(ctx, id)
	if lockErr != nil {
		return lockErr
	}
	defer unlock()
	return c.stopLocked(ctx, id)
}

func (c *Client) stopLocked(ctx context.Context, id string) error {
	op, err := c.repo.BeginOperation("docker", id, "stop", nil)
	if err != nil {
		return err
	}
	defer c.retryOperation(*op)
	c.StopEgress(id)
	info, err := c.cli.ContainerInspect(ctx, id, moby.ContainerInspectOptions{})
	if err != nil {
		if errdefs.IsNotFound(err) {
			if err := c.repo.CompleteOperation(*op, nil, nil); err != nil {
				return err
			}
			c.cancelTimer(id)
			return sandbox.ErrNotFound
		}
		return runtimeio.DeferRecovery(wrapNotFound(err))
	}
	if !matchesOwner(info.Container, id, op.Token) {
		return fmt.Errorf("native ownership mismatch for %s", id)
	}
	if info.Container.State == nil {
		return runtimeio.DeferRecovery(errors.New("missing Docker state before stop"))
	}
	if !info.Container.State.Running {
		if err := c.repo.CompleteOperation(*op, nil, nil); err != nil {
			return err
		}
		c.cancelTimer(id)
		return sandbox.ErrAlreadyStopped
	}

	_, err = c.cli.ContainerStop(ctx, id, moby.ContainerStopOptions{})
	if err == nil || errdefs.IsNotFound(err) {
		if err := c.repo.CompleteOperation(*op, nil, nil); err != nil {
			return err
		}
		c.cancelTimer(id)
	}
	return runtimeio.DeferRecovery(wrapNotFound(err))
}

// Restart restarts a sandbox and returns the new port mappings.
// It cancels any existing timer and schedules a fresh one with the default timeout.
func (c *Client) Restart(ctx context.Context, id string) (runtimeio.RestartResponse, error) {
	unlock, lockErr := c.lifecycle.Lock(ctx, id)
	if lockErr != nil {
		return runtimeio.RestartResponse{}, lockErr
	}
	defer unlock()
	deadline := time.Now().Add(runtimeio.DefaultTTL)
	op, err := c.repo.BeginOperation("docker", id, "restart", &deadline)
	if err != nil {
		return runtimeio.RestartResponse{}, err
	}
	defer c.retryOperation(*op)
	if err := c.checkOwnership(ctx, *op); err != nil {
		return runtimeio.RestartResponse{}, err
	}
	c.StopEgress(id)
	if _, err := c.cli.ContainerRestart(ctx, id, moby.ContainerRestartOptions{}); err != nil {
		return runtimeio.RestartResponse{}, wrapNotFound(err)
	}

	// Re-schedule auto-stop with the default timeout.
	c.scheduleDeadline(id, deadline, time.Until(deadline))

	// Inspect to get the new ports.
	info, err := c.cli.ContainerInspect(ctx, id, moby.ContainerInspectOptions{})
	if err != nil {
		return runtimeio.RestartResponse{}, wrapNotFound(err)
	}
	if err := c.verifyStarted(ctx, *op, info.Container); err != nil {
		return runtimeio.RestartResponse{}, err
	}

	var expiresAt *time.Time
	if entry := c.getTimerEntry(id); entry != nil {
		ea := entry.expiresAt
		expiresAt = &ea
	}

	ports := extractPorts(info.Container.NetworkSettings.Ports)

	// Update persisted ports after restart (they may change).
	if dbErr := c.repo.CompleteOperation(*op, database.JSONMap(ports), &deadline); dbErr != nil {
		c.StopEgress(id)
		return runtimeio.RestartResponse{}, fmt.Errorf("persist ports for sandbox %s: %w", id, dbErr)
	}

	return runtimeio.RestartResponse{
		Status:    "restarted",
		Ports:     portKeys(ports),
		ExpiresAt: expiresAt,
	}, nil
}

func isRunning(state *container.State) bool {
	return state != nil && state.Running && !state.Paused && !state.Restarting && !state.Dead &&
		(state.Status == "" || state.Status == "running")
}

func verifyRunning(info container.InspectResponse) error {
	if !isRunning(info.State) {
		return sandbox.ErrNotRunning
	}
	if info.NetworkSettings == nil {
		return errors.New("missing Docker network settings after start")
	}
	return nil
}

func (c *Client) verifyStarted(ctx context.Context, op database.Operation, info container.InspectResponse) error {
	if !matchesOwner(info, op.NativeID, op.Token) {
		return sandbox.ErrNotFound
	}
	row, err := c.verifiedOwner(ctx, op.NativeID, info)
	if err == nil {
		if err := verifyRunning(info); err != nil {
			return err
		}
		return c.OpenEgress(ctx, op.NativeID, *row.Security, op.Deadline, c.relay)
	}
	if !errors.Is(err, sandbox.ErrUnsupported) {
		return err
	}
	// Immediately reconcile an unconfirmed guest instead of waiting for the
	// background retry. Reconciliation rechecks ownership before stopping it.
	cleanup, cancel := context.WithTimeout(context.Background(), runtimeio.RecoveryAttemptBudget)
	defer cancel()
	return errors.Join(err, c.reconcile(cleanup, op))
}

// Remove removes a sandbox forcefully and cancels its expiration timer.
// If the container no longer exists in Docker, it still cleans up the DB record.
func (c *Client) Remove(ctx context.Context, id string) error {
	unlock, lockErr := c.lifecycle.Lock(ctx, id)
	if lockErr != nil {
		return lockErr
	}
	defer unlock()
	return c.removeLocked(ctx, id)
}

func (c *Client) removeLocked(ctx context.Context, id string) error {
	op, err := c.repo.BeginOperation("docker", id, "delete", nil)
	if err != nil {
		return err
	}
	defer c.retryOperation(*op)
	c.StopEgress(id)
	if err := c.checkOwnership(ctx, *op); err == nil {
		_, err = c.cli.ContainerRemove(ctx, id, moby.ContainerRemoveOptions{Force: true})
		if err != nil && !errdefs.IsNotFound(err) {
			return err
		}
	} else if !errors.Is(err, sandbox.ErrNotFound) {
		return err
	}
	c.cancelTimer(id)

	// Kill all running commands for this sandbox.
	c.clearCommands(id)

	if dbErr := c.repo.DeleteOperation(*op); dbErr != nil {
		return fmt.Errorf("delete sandbox %s: %w", id, dbErr)
	}
	return nil
}

// Pause pauses a running sandbox (freezes all processes).
// Returns ErrNotRunning (409) if the sandbox is not running,
// or ErrAlreadyPaused (409) if it is already paused.
func (c *Client) Pause(ctx context.Context, id string) error {
	unlock, lockErr := c.lifecycle.Lock(ctx, id)
	if lockErr != nil {
		return lockErr
	}
	defer unlock()
	if err := c.repo.RequireIdle("docker", id); err != nil {
		return err
	}
	info, err := c.inspectOwned(ctx, id)
	if err != nil {
		return err
	}
	if info.State != nil && info.State.Paused {
		return sandbox.ErrAlreadyPaused
	}
	if !isRunning(info.State) {
		return sandbox.ErrNotRunning
	}

	_, err = c.cli.ContainerPause(ctx, id, moby.ContainerPauseOptions{})
	return wrapNotFound(err)
}

// Resume unpauses a paused sandbox.
// Returns ErrNotPaused (409) if the sandbox is not currently paused.
func (c *Client) Resume(ctx context.Context, id string) error {
	unlock, lockErr := c.lifecycle.Lock(ctx, id)
	if lockErr != nil {
		return lockErr
	}
	defer unlock()
	if err := c.repo.RequireIdle("docker", id); err != nil {
		return err
	}
	inspected, err := c.cli.ContainerInspect(ctx, id, moby.ContainerInspectOptions{})
	if err != nil {
		return wrapNotFound(err)
	}
	info := inspected.Container
	row, err := c.verifiedOwner(ctx, id, info)
	if err != nil {
		return err
	}
	if info.State == nil || !info.State.Paused {
		return sandbox.ErrNotPaused
	}

	_, err = c.cli.ContainerUnpause(ctx, id, moby.ContainerUnpauseOptions{})
	if err == nil && row.Security.Network == "allowlist" && !c.EgressActive(id) {
		return c.OpenEgress(ctx, id, *row.Security, row.ExpiresAt, c.relay)
	}
	return wrapNotFound(err)
}
