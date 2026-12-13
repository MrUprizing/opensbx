package applecontainer

import (
	"context"

	"opensbx/internal/runtimeio"
	"opensbx/internal/sandbox"
)

func (c *Client) HandleWarm(ctx context.Context, id string, action runtimeio.WarmAction) error {
	unlock, err := c.lifecycle.Lock(ctx, id)
	if err != nil {
		return err
	}
	defer unlock()
	repo := c.repo.WithContext(ctx)
	row, err := action.Owner(repo, "container", id, c.now())
	if err != nil {
		return err
	}
	if action.Discard {
		return c.removeLocked(ctx, id)
	}
	info, err := c.lookup(ctx, id)
	if err != nil {
		return err
	}
	limits := action.Image.Resources
	cfg := info.Configuration
	if row.AttemptToken != id || row.NativeImage == "" || cfg.Image.Reference != row.NativeImage ||
		info.Status.State != "running" || cfg.Resources.CPUs != limits.CPUs ||
		cfg.Resources.MemoryInBytes != limits.MemoryMB<<20 || len(cfg.PublishedPorts) != 0 ||
		action.Claim && action.Resources != limits {
		return sandbox.ErrNotRunning
	}
	if action.Claim {
		now := c.now()
		deadline := now.Add(action.TTL)
		if err := repo.ClaimWarm(*row, action.Ephemeral, now, deadline); err != nil {
			return err
		}
		c.scheduleDeadline(id, deadline, deadline.Sub(c.now()))
	}
	return nil
}
