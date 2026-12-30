//go:build linux

package firecracker

import (
	"context"
	"errors"
	"io"
	"os"
	"time"

	"opensbx/internal/database"
	"opensbx/internal/firecracker/rootfs"
	"opensbx/internal/runtimeio"
	"opensbx/internal/sandbox"
)

func (c *Client) Inspect(ctx context.Context, id string) (runtimeio.SandboxDetail, error) {
	var d runtimeio.SandboxDetail
	unlock, err := c.lifecycle.Lock(ctx, id)
	if err != nil {
		return d, err
	}
	defer unlock()
	row, err := c.owned(id)
	if err != nil {
		return d, err
	}
	m, err := c.load(row)
	if err != nil {
		return d, err
	}
	state, err := c.backend.state(ctx, id, row.AttemptToken)
	if err != nil {
		return d, err
	}
	return runtimeio.SandboxDetail{ID: id, Name: row.Name, Image: row.ImageRoot, Status: state, Running: state == "running",
		Ports: m.Request.Ports, Resources: runtimeio.ResourceLimits{CPUs: float64(m.Request.CPUs), Memory: m.Request.Memory},
		ExpiresAt: row.ExpiresAt, StartedAt: m.Started, FinishedAt: m.Finished}, nil
}

func (c *Client) List(ctx context.Context) ([]runtimeio.SandboxSummary, error) {
	_, rows, err := c.repo.ListInventory(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]runtimeio.SandboxSummary, 0, len(rows))
	for _, row := range rows {
		if row.RuntimeKind != kind {
			continue
		}
		m, err := c.load(&row)
		if errors.Is(err, os.ErrNotExist) {
			deleted, checkErr := c.removedFromInventory(ctx, &row)
			if checkErr != nil {
				return nil, checkErr
			}
			if deleted {
				continue
			}
		}
		if err != nil {
			return nil, err
		}
		state, err := c.backend.state(ctx, row.NativeID, row.AttemptToken)
		if err != nil {
			return nil, err
		}
		out = append(out, runtimeio.SandboxSummary{ID: row.NativeID, Name: row.Name, Image: row.ImageRoot, Status: state, State: state, Ports: m.Request.Ports, ExpiresAt: row.ExpiresAt})
	}
	return out, nil
}

// Reconciliation removes metadata before committing a delete or rolling back
// an interrupted create. Read the intent first: once retired, the owner is gone.
func (c *Client) removedFromInventory(ctx context.Context, row *database.Sandbox) (bool, error) {
	repo := c.repo.WithContext(ctx)
	op, err := repo.Pending(kind, row.NativeID)
	if err != nil {
		return false, err
	}
	owner, err := repo.FindByNativeID(row.NativeID)
	if err != nil {
		return false, err
	}
	if owner == nil {
		return true, nil
	}
	if owner.RuntimeKind != kind || owner.ID != row.ID || owner.AttemptToken != row.AttemptToken {
		return false, nil
	}
	if op == nil || op.NativeID != row.NativeID || op.PublicID != row.ID || op.Token != row.AttemptToken {
		return false, nil
	}
	if op.Kind == "create" {
		// A create awaiting adoption must still have its metadata. Only skip
		// the row once rollback has removed the entire instance directory.
		_, err := os.Stat(c.path(row.NativeID))
		if !errors.Is(err, os.ErrNotExist) {
			return false, err
		}
	} else if op.Kind != "delete" {
		return false, nil
	}
	return true, validateIntent(*op)
}

func (c *Client) Routing(ctx context.Context, id string) (runtimeio.RoutingState, error) {
	var route runtimeio.RoutingState
	row, err := c.owned(id)
	if err != nil {
		return route, err
	}
	m, err := c.load(row)
	if err != nil {
		return route, err
	}
	state, err := c.backend.state(ctx, id, row.AttemptToken)
	if err != nil {
		return route, err
	}
	route.Running = state == "running"
	route.Network = runtimeio.SandboxNetwork{MainPort: row.Port, PortsMap: m.Ports}
	return route, nil
}

func (c *Client) GetNetwork(ctx context.Context, id string) (runtimeio.SandboxNetwork, error) {
	route, err := c.Routing(ctx, id)
	return route.Network, err
}

func (c *Client) HandleWarm(ctx context.Context, id string, action runtimeio.WarmAction) error {
	unlock, err := c.lifecycle.Lock(ctx, id)
	if err != nil {
		return err
	}
	defer unlock()
	if action.Claim || action.Discard {
		defer c.closeReserveChannel(id)
	}
	repo := c.repo.WithContext(ctx)
	row, err := action.Owner(repo, kind, id, time.Now())
	if err != nil {
		return err
	}
	if action.Discard {
		return c.finish(ctx, id, "delete")
	}
	m, err := c.load(row)
	if err != nil {
		return err
	}
	state, err := c.backend.state(ctx, id, row.AttemptToken)
	if err != nil {
		return err
	}
	limits := action.Image.Resources
	if state != "running" || m.Image == "" || len(m.Request.Ports) != 0 || limits.CPUs != float64(m.Request.CPUs) ||
		limits.MemoryMB != m.Request.Memory || action.Claim && action.Resources != limits {
		return sandbox.ErrNotRunning
	}
	if !action.Claim {
		c.prepareReserveChannel(ctx, m)
		return ctx.Err()
	}
	action.SampleBaseline(ctx, row, c.reserveUsage(m))
	return action.Finish(repo, row, time.Now, c.schedule)
}

func (c *Client) ExportRootFS(ctx context.Context, id string, dst io.Writer) (limits sandbox.ResourceLimits, err error) {
	unlock, err := c.lifecycle.Lock(ctx, id)
	if err != nil {
		return limits, err
	}
	defer unlock()
	row, err := runtimeio.SnapshotOwner(c.repo.WithContext(ctx), kind, id)
	if err != nil {
		return limits, err
	}
	m, err := c.load(row)
	if err != nil {
		return limits, err
	}
	state, err := c.backend.state(ctx, id, row.AttemptToken)
	if err != nil {
		return limits, err
	}
	if state != "stopped" || m.Finished == "" {
		return limits, sandbox.ErrSnapshotConflict
	}
	limits = sandbox.ResourceLimits{MemoryMB: m.Request.Memory, CPUs: float64(m.Request.CPUs)}
	return limits, rootfs.Export(ctx, c.disk(id), dst)
}
