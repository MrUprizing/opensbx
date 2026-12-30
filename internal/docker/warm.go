package docker

import (
	"context"
	"sync"
	"time"

	"opensbx/internal/database"
	"opensbx/internal/runtimeio"
	"opensbx/internal/sandbox"
	"opensbx/internal/warmtrace"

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
	idle, err := action.Image.Resources.DockerLimits()
	if err != nil {
		return err
	}
	target := idle
	if action.Claim {
		target, err = action.Resources.DockerLimits()
		if err != nil {
			return err
		}
	}
	done := warmtrace.Start("docker_inspect")
	before, err := c.inspectWarm(ctx, row, idle)
	done()
	if err != nil {
		return err
	}
	if target != idle {
		if !c.startup.ElasticWarm || target.MemoryBytes < idle.MemoryBytes || target.NanoCPUs < idle.NanoCPUs {
			return sandbox.ErrUnsupported
		}
		// Docker's default combined RAM + swap limit is twice the RAM limit.
		// Raise both together; never expose a partially updated guest.
		limits := container.Resources{Memory: target.MemoryBytes, MemorySwap: 2 * target.MemoryBytes, NanoCPUs: target.NanoCPUs}
		done = warmtrace.Start("docker_resize")
		update, err := c.cli.ContainerUpdate(ctx, id, moby.ContainerUpdateOptions{Resources: &limits})
		done()
		if err != nil {
			return err
		}
		if len(update.Warnings) != 0 {
			return sandbox.ErrUnsupported
		}
		// The initial inspection verified ownership. Overlap the read-only
		// sample with verification of the new limits; publish neither result
		// unless the same boot is still running. Join before releasing the lock.
		var sample sync.WaitGroup
		if !action.Ephemeral && !action.ProvisioningStarted.IsZero() {
			sample.Go(func() { action.SampleBaseline(ctx, row, c.usage) })
		}
		done = warmtrace.Start("docker_verify")
		after, err := c.inspectWarm(ctx, row, target)
		done()
		sample.Wait()
		if err != nil {
			return err
		}
		if after.State.Pid != before.State.Pid || after.State.StartedAt != before.State.StartedAt || after.RestartCount != before.RestartCount {
			return sandbox.ErrNotRunning
		}
	} else {
		action.SampleBaseline(ctx, row, c.usage)
	}
	return action.Finish(repo, row, time.Now, c.scheduleDeadline)
}

func (c *Client) inspectWarm(ctx context.Context, row *database.Sandbox, limits sandbox.DockerLimits) (container.InspectResponse, error) {
	result, err := c.cli.ContainerInspect(ctx, row.NativeID, moby.ContainerInspectOptions{})
	if err != nil {
		return container.InspectResponse{}, wrapNotFound(err)
	}
	info := result.Container
	h := info.HostConfig
	if info.ID != row.NativeID || info.Config == nil || info.Config.Labels[ownerLabel] != row.AttemptToken ||
		info.Image != row.NativeImage || info.State == nil || !info.State.Running || info.State.Paused || info.State.Restarting ||
		!matchesLimits(h, limits) ||
		len(h.PortBindings) != 0 || h.PublishAllPorts {
		return info, sandbox.ErrNotRunning
	}
	if c.startup.ElasticWarm && (info.State.Pid <= 0 || info.State.StartedAt == "" || h.MemorySwap != 2*h.Memory ||
		(h.Runtime != "runc" && h.Runtime != "io.containerd.runc.v2")) {
		return info, sandbox.ErrUnsupported
	}
	if err := c.verifyOwnerIsolation(row, info); err != nil {
		return info, err
	}
	// Owner checked the absence of attachments under the lifecycle lock.
	// Reject unexpected native storage on both sides of a resize.
	if len(info.Mounts) != 0 || len(info.Config.Volumes) != 0 {
		return info, sandbox.ErrUnsupported
	}
	return info, verifySecurity(info, *row.Security)
}
