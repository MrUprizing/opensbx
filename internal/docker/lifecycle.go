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
	defer c.invalidateCache(id)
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
	if err := c.checkOwnership(ctx, *op); err != nil {
		return err
	}
	defer c.invalidateCache(id)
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
	defer c.invalidateCache(id)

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
		return runtimeio.RestartResponse{}, fmt.Errorf("persist ports for sandbox %s: %w", id, dbErr)
	}

	return runtimeio.RestartResponse{
		Status:    "restarted",
		Ports:     portKeys(ports),
		ExpiresAt: expiresAt,
	}, nil
}

func (c *Client) verifyStarted(ctx context.Context, op database.Operation, info container.InspectResponse) error {
	err := c.verifyStoredSecurity(ctx, op.NativeID, info)
	if c.isolation() != "gvisor" || !errors.Is(err, sandbox.ErrUnsupported) {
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
	if err := c.checkOwnership(ctx, *op); err != nil {
		return err
	}
	_, err = c.cli.ContainerRemove(ctx, id, moby.ContainerRemoveOptions{Force: true})
	if err != nil && !errdefs.IsNotFound(err) {
		return err
	}
	c.cancelTimer(id)
	c.invalidateCache(id)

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
	info, err := c.cli.ContainerInspect(ctx, id, moby.ContainerInspectOptions{})
	if err != nil {
		return wrapNotFound(err)
	}
	if info.Container.State.Paused {
		return sandbox.ErrAlreadyPaused
	}
	if !info.Container.State.Running {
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
	info, err := c.cli.ContainerInspect(ctx, id, moby.ContainerInspectOptions{})
	if err != nil {
		return wrapNotFound(err)
	}
	if !info.Container.State.Paused {
		return sandbox.ErrNotPaused
	}
	if err := c.verifyStoredSecurity(ctx, id, info.Container); err != nil {
		return err
	}

	_, err = c.cli.ContainerUnpause(ctx, id, moby.ContainerUnpauseOptions{})
	return wrapNotFound(err)
}
