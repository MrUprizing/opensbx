package applecontainer

import (
	"context"
	"fmt"
	"io"

	"opensbx/internal/runtimeio"
	"opensbx/internal/sandbox"
)

func (c *Client) ExportRootFS(ctx context.Context, id string, dst io.Writer) (sandbox.ResourceLimits, error) {
	var limits sandbox.ResourceLimits
	unlock, err := c.lifecycle.Lock(ctx, id)
	if err != nil {
		return limits, err
	}
	defer unlock()
	row, err := runtimeio.SnapshotOwner(c.repo.WithContext(ctx), "container", id)
	if err != nil {
		return limits, err
	}
	info, err := c.lookup(ctx, id)
	if err != nil {
		return limits, err
	}
	if row.AttemptToken != id {
		return limits, sandbox.ErrNotFound
	}
	if info.Status.State != "stopped" {
		return limits, fmt.Errorf("%w: stop the sandbox before capturing it", sandbox.ErrSnapshotConflict)
	}
	cfg := info.Configuration
	// lookup verified every mount against the durable attachments and policy.
	// Apple exports the stopped root disk only, excluding named disks and tmpfs.
	// Stream directly instead of using the bounded JSON command buffer.
	if err := c.runner.Run(ctx, []string{"export", id}, nil, dst, io.Discard); err != nil {
		return limits, fmt.Errorf("runtime: Apple container export: %w", safeError(err))
	}
	return sandbox.ResourceLimits{MemoryMB: cfg.Resources.MemoryInBytes >> 20, CPUs: cfg.Resources.CPUs}, nil
}
