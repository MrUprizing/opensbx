package applecontainer

import (
	"context"
	"errors"
	"maps"
	"time"

	"opensbx/internal/database"
	"opensbx/internal/runtimeio"
	"opensbx/internal/sandbox"
)

// Apple waits five seconds for PID 1 by default. Leave time for VM teardown
// and durable completion inside the shorter TTL and startup recovery budgets.
func (c *Client) stopNative(ctx context.Context, id string) error {
	args := []string{"stop"}
	if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) <= runtimeio.RecoveryAttemptBudget {
		grace := "1"
		if time.Until(deadline) <= runtimeio.RecoveryWarmupBudget {
			grace = "0"
		}
		args = append(args, "--time", grace)
	}
	_, err := c.run(ctx, nil, append(args, id)...)
	return err
}

func (c *Client) stopExpired(ctx context.Context, id string) error {
	return c.stopLocked(ctx, id, "ttl")
}

func (c *Client) stopLocked(ctx context.Context, id, trigger string) error {
	if _, err := c.owned(id); err != nil {
		return err
	}
	op, err := c.repo.BeginStop("container", id, trigger)
	if err != nil {
		return err
	}
	defer c.retryOperation(*op)
	// Cleanup must remain possible even if the native policy has drifted.
	info, err := c.lookupOwned(ctx, id, false)
	if err != nil && !errors.Is(err, sandbox.ErrNotFound) {
		return err
	}
	missing, err := c.finishStop(ctx, c.repo, *op, info.Status.State, err != nil)
	if err != nil {
		return err
	}
	if missing {
		return sandbox.ErrNotFound
	}
	if info.Status.State == "stopped" {
		return sandbox.ErrAlreadyStopped
	}
	c.mu.Lock()
	c.finished[id] = c.now().UTC().Format(time.RFC3339Nano)
	c.mu.Unlock()
	return nil
}

func (c *Client) finishStop(ctx context.Context, repo *database.Repository, op database.Operation, state string, missing bool) (bool, error) {
	if !missing && state != "stopped" {
		// Cleanup can stop an unsettled guest, but only running proves a transition.
		if state == "running" {
			if err := repo.ObserveRunning(&op); err != nil {
				return false, err
			}
			if op.StopReason == "manual" {
				c.sampleFinal(ctx, &op)
			}
		}
		err := c.stopNative(ctx, op.NativeID)
		missing = errors.Is(err, sandbox.ErrNotFound)
		if err != nil && !missing {
			return false, err
		}
	}
	var err error
	if missing {
		err = repo.CompleteMissingStop(op)
	} else {
		err = repo.CompleteOperation(op, nil, nil)
	}
	if err == nil {
		c.clearTimer(op.NativeID)
	}
	return missing, err
}

func (c *Client) Stop(ctx context.Context, id string) error {
	unlock, lockErr := c.lifecycle.Lock(ctx, id)
	if lockErr != nil {
		return lockErr
	}
	defer unlock()
	return c.stopLocked(ctx, id, "stop")
}

type launchConfig struct {
	publicID    string
	image       string
	cpus        float64
	memoryBytes int64
	ports       map[string]string
	security    sandbox.SecurityPolicy
}

func verifyLaunchImage(info containerInfo, expected string) error {
	ref := info.Configuration.Image.Reference
	if ref == "" || expected != "" && ref != expected {
		return errors.New("runtime: Apple container image identity mismatch")
	}
	return nil
}

// A successful CLI invocation alone cannot confirm the guest or its configuration.
func (c *Client) verifyLaunch(ctx context.Context, id string, want launchConfig, running bool) error {
	info, err := c.inventoryEntry(ctx, id)
	if err != nil {
		return err
	}
	if running && info.Status.State != "running" {
		return sandbox.ErrNotRunning
	}
	if err := verifyLaunchImage(info, want.image); err != nil {
		return err
	}
	if err := c.verifyConfiguration(ctx, want.publicID, info, want.security); err != nil {
		return err
	}
	ports, err := networkPorts(info)
	if err != nil {
		return err
	}
	cfg := info.Configuration
	if cfg.Resources.CPUs != want.cpus || cfg.Resources.MemoryInBytes != want.memoryBytes || !maps.Equal(ports, want.ports) {
		return errors.New("runtime: Apple container did not confirm the requested resources or published ports")
	}
	return nil
}

func (c *Client) Start(ctx context.Context, id string) (runtimeio.RestartResponse, error) {
	return c.start(ctx, id, false)
}

func (c *Client) Restart(ctx context.Context, id string) (runtimeio.RestartResponse, error) {
	return c.start(ctx, id, true)
}

func (c *Client) start(ctx context.Context, id string, restart bool) (runtimeio.RestartResponse, error) {
	unlock, lockErr := c.lifecycle.Lock(ctx, id)
	if lockErr != nil {
		return runtimeio.RestartResponse{}, lockErr
	}
	defer unlock()
	row, err := c.owned(id)
	if err != nil {
		return runtimeio.RestartResponse{}, err
	}
	info, err := c.inventoryEntry(ctx, id)
	if err != nil {
		return runtimeio.RestartResponse{}, err
	}
	if err := c.verifyConfiguration(ctx, row.ID, info, *row.Security); err != nil {
		return runtimeio.RestartResponse{}, err
	}
	kind := "start"
	if restart {
		kind = "restart"
	} else if info.Status.State == "running" {
		return runtimeio.RestartResponse{}, sandbox.ErrAlreadyRunning
	}
	if err := verifyLaunchImage(info, row.NativeImage); err != nil {
		return runtimeio.RestartResponse{}, err
	}
	cfg := info.Configuration
	want := launchConfig{
		image: cfg.Image.Reference, cpus: cfg.Resources.CPUs, memoryBytes: cfg.Resources.MemoryInBytes,
		ports: row.Ports, security: *row.Security, publicID: row.ID,
	}
	deadline := c.now().Add(runtimeio.DefaultTTL)
	op, err := c.repo.BeginOperation("container", id, kind, &deadline)
	if err != nil {
		return runtimeio.RestartResponse{}, err
	}
	defer c.retryOperation(*op)
	if restart {
		if err := c.repo.RememberBoot(op, dateString(info.Status.StartedDate)); err != nil {
			return runtimeio.RestartResponse{}, err
		}
	}
	if restart && info.Status.State != "stopped" {
		c.sampleFinal(ctx, op)
		if _, err := c.run(ctx, nil, "stop", id); err != nil {
			return runtimeio.RestartResponse{}, err
		}
	}
	// Never recreate an existing sandbox to repair a port collision.
	if _, err := c.run(ctx, nil, "start", id); err != nil {
		return runtimeio.RestartResponse{}, err
	}
	if err := c.verifyLaunch(ctx, id, want, true); err != nil {
		return runtimeio.RestartResponse{}, err
	}
	if err := c.repo.CompleteOperation(*op, database.JSONMap(want.ports), op.Deadline); err != nil {
		return runtimeio.RestartResponse{}, err
	}
	c.clearFinished(id)
	c.scheduleDeadline(id, deadline, deadline.Sub(c.now()))
	return runtimeio.RestartResponse{Status: kind + "ed", Ports: keys(want.ports), ExpiresAt: op.Deadline}, nil
}

func (c *Client) Remove(ctx context.Context, id string) error {
	unlock, lockErr := c.lifecycle.Lock(ctx, id)
	if lockErr != nil {
		return lockErr
	}
	defer unlock()
	return c.removeLocked(ctx, id)
}

func (c *Client) removeLocked(ctx context.Context, id string) error {
	if _, err := c.owned(id); err != nil {
		return err
	}
	op, err := c.repo.BeginOperation("container", id, "delete", nil)
	if err != nil {
		return err
	}
	defer c.retryOperation(*op)
	return c.reconcile(ctx, *op)
}

func (c *Client) clearCommands(id string) {
	var removed []*runningCommand
	c.mu.Lock()
	for cmdID, cmd := range c.commands {
		if cmd.sandboxID == id {
			removed = append(removed, cmd)
			delete(c.commands, cmdID)
		}
	}
	c.mu.Unlock()
	for _, cmd := range removed {
		// Guest deletion is confirmed. Only release the CLI transport.
		select {
		case <-cmd.done:
		default:
			_ = cmd.process.Kill()
		}
	}
}
func (c *Client) Pause(ctx context.Context, id string) error {
	if _, err := c.owned(id); err != nil {
		return err
	}
	return errors.New("pause is unsupported by Apple container")
}
func (c *Client) Resume(ctx context.Context, id string) error {
	if _, err := c.owned(id); err != nil {
		return err
	}
	return errors.New("resume is unsupported by Apple container")
}

func (c *Client) clearFinished(id string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.finished, id)
}
