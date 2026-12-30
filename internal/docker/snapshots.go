package docker

import (
	"context"
	"fmt"
	"io"

	"opensbx/internal/runtimeio"
	"opensbx/internal/sandbox"

	moby "github.com/moby/moby/client"
)

func (c *Client) ExportRootFS(ctx context.Context, id string, dst io.Writer) (sandbox.ResourceLimits, error) {
	var limits sandbox.ResourceLimits
	unlock, err := c.lifecycle.Lock(ctx, id)
	if err != nil {
		return limits, err
	}
	defer unlock()
	row, err := runtimeio.SnapshotOwner(c.repo.WithContext(ctx), "docker", id)
	if err != nil {
		return limits, err
	}
	result, err := c.cli.ContainerInspect(ctx, id, moby.ContainerInspectOptions{})
	if err != nil {
		return limits, wrapNotFound(err)
	}
	info := result.Container
	if info.ID != id || info.Config == nil || info.Config.Labels[ownerLabel] != row.AttemptToken {
		return limits, sandbox.ErrNotFound
	}
	if info.State == nil || info.State.Status != "exited" || info.State.Running || info.State.Paused {
		return limits, fmt.Errorf("%w: stop the sandbox before capturing it", sandbox.ErrSnapshotConflict)
	}
	h := info.HostConfig
	if h == nil || (h.Runtime != "runc" && h.Runtime != "io.containerd.runc.v2") {
		return limits, fmt.Errorf("%w: snapshots require runc", sandbox.ErrUnsupported)
	}
	if len(info.Config.Volumes) != 0 {
		return limits, fmt.Errorf("%w: cannot snapshot mounted storage", sandbox.ErrUnsupported)
	}
	// ContainerExport excludes mounted data. Only allow mounts that still
	// match the persisted attachment and its native ownership token.
	if err := c.verifyOwnerSecurity(ctx, row, info); err != nil {
		return limits, err
	}
	stream, err := c.cli.ContainerExport(ctx, id, moby.ContainerExportOptions{})
	if err != nil {
		return limits, wrapNotFound(err)
	}
	defer stream.Close()
	limits = sandbox.ResourceLimits{MemoryMB: h.Memory >> 20, CPUs: float64(h.NanoCPUs) / 1e9}
	_, err = io.Copy(dst, stream)
	return limits, err
}
