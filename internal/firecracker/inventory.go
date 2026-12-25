//go:build linux

package firecracker

import (
	"context"
	"io"
	"time"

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
	if action.Claim {
		now := time.Now()
		deadline := now.Add(action.TTL)
		if err := repo.ClaimWarm(*row, action.Ephemeral, now, deadline); err != nil {
			return err
		}
		c.schedule(id, deadline, time.Until(deadline))
	}
	return nil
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
