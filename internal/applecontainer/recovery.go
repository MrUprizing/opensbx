package applecontainer

import (
	"context"
	"errors"
	"fmt"

	"opensbx/internal/database"
	"opensbx/internal/runtimeio"
	"opensbx/internal/sandbox"
)

func (c *Client) AdoptCreation(ctx context.Context, row database.Sandbox) error {
	unlock, err := c.lifecycle.Lock(ctx, row.NativeID)
	if err != nil {
		return err
	}
	defer unlock()
	err = c.repo.WithContext(ctx).UpdateProvenance(row, true)
	if err == nil {
		c.createAttempts.Delete(row.NativeID)
	}
	return err
}

// Recover performs only durable, runtime-scoped recovery before serving traffic.
// Construction and Ping remain read-only with respect to sandbox lifecycle.
func (c *Client) Recover(ctx context.Context) error {
	startup := runtimeio.StartupRecovery{
		Runtime: "container", Now: c.now, Validate: validateIntent, Retry: c.retryOperation,
		Schedule: c.scheduleDeadline, Reconcile: c.reconcile, Stop: c.stopLocked,
	}
	return startup.Run(ctx, &c.lifecycle, c.repo)
}

// Startup and live reconciliation share these checks on the operation value.
// The repository separately verifies that the durable owner still matches.
func validateIntent(op database.Operation) error {
	if op.RuntimeKind != "container" || !validID(op.NativeID) {
		return errors.New("invalid recovery runtime or native identity")
	}
	if op.Token != op.NativeID {
		return errors.New("recovery intent lacks exact ownership token")
	}
	switch op.Kind {
	case "start", "restart":
		if op.Deadline == nil {
			return errors.New("start/restart intent lacks an absolute deadline")
		}
	case "create", "stop", "delete":
	default:
		return fmt.Errorf("unknown pending operation %q", op.Kind)
	}
	return nil
}

func (c *Client) retryOperation(op database.Operation) {
	if c.lifecycle.Closing() || !runtimeio.NeedsRetry(c.repo, op.ID) {
		return
	}
	if op.Kind != "create" && op.Deadline != nil && c.getTimerEntry(op.NativeID) == nil {
		c.scheduleDeadline(op.NativeID, *op.Deadline, max(op.Deadline.Sub(c.now()), runtimeio.RecoveryRetryDelay))
	}
	c.queueOperation(op)
}

func (c *Client) CreationFailed(id string) {
	if op, ok := c.createAttempts.Load(id); ok {
		c.queueOperation(op.(database.Operation))
	}
}

func (c *Client) queueOperation(op database.Operation) {
	c.recovery.ScheduleOperation(op, &c.lifecycle, c.repo, c.reconcile, &c.createAttempts)
}

func (c *Client) reconcileResource(ctx context.Context, id string) error {
	op, err := c.repo.Pending("container", id)
	if err != nil || op == nil {
		return err
	}
	if op.Kind == "create" {
		return runtimeio.DeferRecovery(errors.New("creation awaits adoption or explicit failed-create recovery"))
	}
	return c.reconcile(ctx, *op)
}

func (c *Client) reconcile(ctx context.Context, op database.Operation) error {
	repo := c.repo.WithContext(ctx)
	if err := validateIntent(op); err != nil {
		return err
	}
	if err := repo.ValidateOperation(op); err != nil {
		return err
	}
	info, err := c.inventoryEntry(ctx, op.NativeID)
	if err != nil && !errors.Is(err, sandbox.ErrNotFound) {
		return err
	}
	found := err == nil
	switch op.Kind {
	case "create", "delete":
		if found {
			mounts, lookupErr := repo.VolumeMounts(op.PublicID)
			if err := c.deleteNative(ctx, op.NativeID, lookupErr != nil || len(mounts) != 0); err != nil {
				return err
			}
		}
		c.clearCommands(op.NativeID)
		if err := repo.DeleteOperation(op); err != nil {
			return err
		}
		c.clearTimer(op.NativeID)
		c.clearFinished(op.NativeID)
		return nil
	case "stop":
		if found && info.Status.State != "stopped" {
			if err := c.stopNative(ctx, op.NativeID); err != nil {
				return err
			}
		}
		if err := repo.CompleteOperation(op, nil, nil); err != nil {
			return err
		}
		c.clearTimer(op.NativeID)
		return nil
	case "start", "restart":
		if found && info.Status.State != "running" && info.Status.State != "stopped" {
			return runtimeio.DeferRecovery(fmt.Errorf("native state for %s is not settled; intent retained", op.NativeID))
		}
		deadline := op.Deadline
		ports := database.JSONMap{}
		if !found {
			deadline = nil
		} else {
			if info.Status.State != "running" {
				deadline = nil
			} else {
				row, err := repo.FindByNativeID(op.NativeID)
				if err != nil {
					return err
				}
				if row == nil {
					return sandbox.ErrNotFound
				}
				if err := verifyLaunchImage(info, row.NativeImage); err != nil {
					return err
				}
				if err := c.verifyConfiguration(ctx, row.ID, info, *row.Security); err != nil {
					if err := c.stopNative(ctx, op.NativeID); err != nil {
						return runtimeio.DeferRecovery(err)
					}
					deadline = nil
				}
			}
			mapped, err := networkPorts(info)
			if err != nil {
				return err
			}
			ports = database.JSONMap(mapped)
		}
		if err := repo.CompleteOperation(op, ports, deadline); err != nil {
			return err
		}
		if deadline != nil {
			c.clearFinished(op.NativeID)
			c.scheduleDeadline(op.NativeID, *deadline, deadline.Sub(c.now()))
		} else {
			c.clearTimer(op.NativeID)
		}
		return nil
	default:
		return fmt.Errorf("unknown pending operation %q", op.Kind)
	}
}

func (c *Client) deleteNative(ctx context.Context, id string, confirm bool) error {
	if _, err := c.run(ctx, nil, "delete", "--force", id); err != nil {
		return err
	}
	if confirm {
		// Retain the reservation until the native writer is demonstrably gone.
		_, err := c.inventoryEntry(ctx, id)
		if err == nil {
			return runtimeio.DeferRecovery(errors.New("native Apple container deletion unconfirmed"))
		}
		if !errors.Is(err, sandbox.ErrNotFound) {
			return err
		}
	}
	return nil
}
