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
	unlock, err := c.lifecycle.Lock(ctx, row.RuntimeID())
	if err != nil {
		return err
	}
	defer unlock()
	err = c.repo.UpdateProvenance(row, true)
	if err == nil {
		c.createAttempts.Delete(row.RuntimeID())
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

func validateIntent(op database.Operation) error {
	if op.RuntimeKind != "container" || !validID(op.NativeID) {
		return errors.New("invalid recovery runtime or native identity")
	}
	switch op.Kind {
	case "create":
		if op.Token != op.NativeID {
			return errors.New("creation intent lacks exact ownership token")
		}
	case "start", "restart":
		if op.Deadline == nil {
			return errors.New("start/restart intent lacks an absolute deadline")
		}
	case "stop", "delete":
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
	if op.Kind == "create" && op.Token != op.NativeID {
		return errors.New("creation intent lacks exact ownership token")
	}
	if !validID(op.NativeID) {
		return errors.New("invalid native recovery identity")
	}
	inventory, err := c.inventory(ctx)
	if err != nil {
		return err
	}
	info, found := inventory[op.NativeID]
	if found && info.Configuration.Labels[ownerLabel] != op.NativeID {
		return fmt.Errorf("native ownership label mismatch for %s; refusing recovery mutation", op.NativeID)
	}
	switch op.Kind {
	case "create", "delete":
		if found {
			if _, err := c.run(ctx, nil, "delete", "--force", op.NativeID); err != nil {
				return err
			}
		}
		c.clearCommands(op.NativeID)
		c.changed(op.NativeID)
		if err := repo.DeleteOperation(op); err != nil {
			return err
		}
		c.clearTimer(op.NativeID)
		c.clearFinished(op.NativeID)
		return nil
	case "stop":
		if found && info.Status.State != "stopped" {
			if _, err := c.run(ctx, nil, "stop", op.NativeID); err != nil {
				return err
			}
		}
		if err := repo.CompleteOperation(op, nil, nil); err != nil {
			return err
		}
		c.clearTimer(op.NativeID)
		c.changed(op.NativeID)
		return nil
	case "start", "restart":
		if op.Deadline == nil {
			return errors.New("start/restart intent lacks an absolute deadline")
		}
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
				if row.Security != nil && verifySecurity(info, *row.Security) != nil {
					if _, err := c.run(ctx, nil, "stop", op.NativeID); err != nil {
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
		c.changed(op.NativeID)
		if deadline != nil {
			c.scheduleDeadline(op.NativeID, *deadline, deadline.Sub(c.now()))
		} else {
			c.clearTimer(op.NativeID)
		}
		return nil
	default:
		return fmt.Errorf("unknown pending operation %q", op.Kind)
	}
}
