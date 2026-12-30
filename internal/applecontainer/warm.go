package applecontainer

import (
	"context"

	"opensbx/internal/runtimeio"
	"opensbx/internal/sandbox"
	"opensbx/internal/warmtrace"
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
	if !validID(id) || row.AttemptToken != id {
		return sandbox.ErrNotFound
	}
	done := warmtrace.Start("apple_lookup")
	info, err := c.inventoryEntry(ctx, id)
	done()
	if err != nil {
		return err
	}
	// Owner excluded persistent attachments. Still verify every native mount
	// (including the policy's bounded temporary filesystem).
	if err := verifySecurity(info, *row.Security); err != nil {
		return err
	}
	limits := action.Image.Resources
	cfg := info.Configuration
	if row.NativeImage == "" || cfg.Image.Reference != row.NativeImage ||
		info.Status.State != "running" || cfg.Resources.CPUs != limits.CPUs ||
		cfg.Resources.MemoryInBytes != limits.MemoryMB<<20 || len(cfg.PublishedPorts) != 0 ||
		action.Claim && action.Resources != limits {
		return sandbox.ErrNotRunning
	}
	action.SampleBaseline(ctx, row, c.usage)
	return action.Finish(repo, row, c.now, c.scheduleDeadline)
}
