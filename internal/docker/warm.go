package docker

import (
	"context"
	"time"

	"opensbx/internal/database"
	"opensbx/internal/runtimeio"
	"opensbx/internal/sandbox"

	"github.com/moby/moby/api/types/container"
	moby "github.com/moby/moby/client"
)

func (c *Client) HandleWarm(ctx context.Context, id string, action runtimeio.WarmAction) error {
	unlock, err := c.lifecycle.Lock(ctx, id)
	if err != nil {
		return err
	}
	defer unlock()
	repo := c.repo.WithContext(ctx)
	row, err := action.Owner(repo, "docker", id, time.Now())
	if err != nil {
		return err
	}
	if action.Discard {
		return c.removeLocked(ctx, id)
	}
	idle := action.Image.Resources
	before, err := c.inspectWarm(ctx, row, idle)
	if err != nil {
		return err
	}
	if !action.Claim {
		return nil
	}
	if target := action.Resources; target != idle {
		if !c.startup.ElasticWarm || target.MemoryMB < idle.MemoryMB || target.CPUs < idle.CPUs {
			return sandbox.ErrUnsupported
		}
		// Docker's default combined RAM + swap limit is twice the RAM limit.
		// Raise both together; never expose a partially updated guest.
		limits := container.Resources{Memory: target.MemoryMB << 20, MemorySwap: target.MemoryMB << 21, NanoCPUs: int64(target.CPUs * 1e9)}
		update, err := c.cli.ContainerUpdate(ctx, id, moby.ContainerUpdateOptions{Resources: &limits})
		if err != nil {
			return err
		}
		if len(update.Warnings) != 0 {
			return sandbox.ErrUnsupported
		}
		after, err := c.inspectWarm(ctx, row, target)
		if err != nil {
			return err
		}
		if after.State.Pid != before.State.Pid || after.State.StartedAt != before.State.StartedAt || after.RestartCount != before.RestartCount {
			return sandbox.ErrNotRunning
		}
	}
	now := time.Now()
	deadline := now.Add(action.TTL)
	if err := repo.ClaimWarm(*row, action.Ephemeral, now, deadline); err != nil {
		return err
	}
	c.scheduleDeadline(id, deadline, time.Until(deadline))
	return nil
}

func (c *Client) inspectWarm(ctx context.Context, row *database.Sandbox, limits sandbox.ResourceLimits) (container.InspectResponse, error) {
	result, err := c.cli.ContainerInspect(ctx, row.NativeID, moby.ContainerInspectOptions{})
	if err != nil {
		return container.InspectResponse{}, wrapNotFound(err)
	}
	info := result.Container
	h := info.HostConfig
	if info.ID != row.NativeID || info.Config == nil || info.Config.Labels[ownerLabel] != row.AttemptToken ||
		info.Image != row.NativeImage || info.State == nil || !info.State.Running || info.State.Paused || info.State.Restarting ||
		h == nil || h.Memory != limits.MemoryMB<<20 || h.NanoCPUs != int64(limits.CPUs*1e9) ||
		len(h.PortBindings) != 0 || h.PublishAllPorts {
		return info, sandbox.ErrNotRunning
	}
	if c.startup.ElasticWarm && (info.State.Pid <= 0 || info.State.StartedAt == "" || h.MemorySwap != 2*h.Memory ||
		(h.Runtime != "runc" && h.Runtime != "io.containerd.runc.v2")) {
		return info, sandbox.ErrUnsupported
	}
	return info, c.verifyOwnerSecurity(row, info)
}
