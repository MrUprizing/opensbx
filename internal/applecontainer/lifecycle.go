package applecontainer

import (
	"context"
	"errors"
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

func (c *Client) stopLocked(ctx context.Context, id string) error {
	if _, err := c.owned(id); err != nil {
		return err
	}
	op, err := c.repo.BeginOperation("container", id, "stop", nil)
	if err != nil {
		return err
	}
	defer c.retryOperation(*op)
	// Cleanup must remain possible even if the native policy has drifted.
	info, err := c.lookupOwned(ctx, id, false)
	if err != nil {
		if errors.Is(err, sandbox.ErrNotFound) {
			if err := c.repo.CompleteOperation(*op, nil, nil); err != nil {
				return err
			}
			c.clearTimer(id)
			c.changed(id)
			return sandbox.ErrNotFound
		}
		return err
	}
	if info.Status.State == "stopped" {
		if err := c.repo.CompleteOperation(*op, nil, nil); err != nil {
			return err
		}
		c.clearTimer(id)
		c.changed(id)
		return sandbox.ErrAlreadyStopped
	}
	if err := c.stopNative(ctx, id); err != nil {
		return err
	}
	if err := c.repo.CompleteOperation(*op, nil, nil); err != nil {
		return err
	}
	c.clearTimer(id)
	c.mu.Lock()
	c.finished[id] = c.now().UTC().Format(time.RFC3339Nano)
	c.mu.Unlock()
	c.changed(id)
	return nil
}
func (c *Client) Stop(ctx context.Context, id string) error {
	unlock, lockErr := c.lifecycle.Lock(ctx, id)
	if lockErr != nil {
		return lockErr
	}
	defer unlock()
	return c.stopLocked(ctx, id)
}
func (c *Client) startLocked(ctx context.Context, id string) (runtimeio.RestartResponse, error) {
	info, err := c.lookup(ctx, id)
	if err != nil {
		return runtimeio.RestartResponse{}, err
	}
	if info.Status.State == "running" {
		return runtimeio.RestartResponse{}, sandbox.ErrAlreadyRunning
	}
	deadline := c.now().Add(runtimeio.DefaultTTL)
	op, err := c.repo.BeginOperation("container", id, "start", &deadline)
	if err != nil {
		return runtimeio.RestartResponse{}, err
	}
	defer c.retryOperation(*op)
	return c.finishStart(ctx, id, *op)
}

func (c *Client) finishStart(ctx context.Context, id string, op database.Operation) (runtimeio.RestartResponse, error) {
	if _, err := c.run(ctx, nil, "start", id); err != nil {
		return runtimeio.RestartResponse{}, err
	}
	c.clearFinished(id)
	c.scheduleDeadline(id, *op.Deadline, op.Deadline.Sub(c.now()))
	c.changed(id)
	info, err := c.lookup(ctx, id)
	if err != nil {
		return runtimeio.RestartResponse{}, err
	}
	ports, err := networkPorts(info)
	if err != nil {
		return runtimeio.RestartResponse{}, err
	}
	if err := c.repo.CompleteOperation(op, database.JSONMap(ports), op.Deadline); err != nil {
		return runtimeio.RestartResponse{}, err
	}
	return runtimeio.RestartResponse{Status: "started", Ports: keys(ports), ExpiresAt: op.Deadline}, nil
}
func (c *Client) Start(ctx context.Context, id string) (runtimeio.RestartResponse, error) {
	unlock, lockErr := c.lifecycle.Lock(ctx, id)
	if lockErr != nil {
		return runtimeio.RestartResponse{}, lockErr
	}
	defer unlock()
	return c.startLocked(ctx, id)
}
func (c *Client) Restart(ctx context.Context, id string) (runtimeio.RestartResponse, error) {
	unlock, lockErr := c.lifecycle.Lock(ctx, id)
	if lockErr != nil {
		return runtimeio.RestartResponse{}, lockErr
	}
	defer unlock()
	info, err := c.lookup(ctx, id)
	if err != nil {
		return runtimeio.RestartResponse{}, err
	}
	deadline := c.now().Add(runtimeio.DefaultTTL)
	op, err := c.repo.BeginOperation("container", id, "restart", &deadline)
	if err != nil {
		return runtimeio.RestartResponse{}, err
	}
	defer c.retryOperation(*op)
	if info.Status.State != "stopped" {
		if _, err := c.run(ctx, nil, "stop", id); err != nil {
			return runtimeio.RestartResponse{}, err
		}
	}
	c.changed(id)
	// Never recreate an existing sandbox to repair a port collision.
	result, err := c.finishStart(ctx, id, *op)
	if err == nil {
		result.Status = "restarted"
	}
	return result, err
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
