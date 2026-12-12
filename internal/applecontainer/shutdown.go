package applecontainer

import (
	"context"
	"errors"
	"log"

	"opensbx/internal/sandbox"
)

func (c *Client) Shutdown(ctx context.Context) {
	c.recovery.Stop()
	unlock, err := c.lifecycle.Shutdown(ctx)
	if err != nil {
		log.Printf("applecontainer shutdown: %v", err)
		return
	}
	defer unlock()

	for id := range c.timers {
		c.clearTimer(id)
	}
	rows, err := c.repo.FindAll()
	if err != nil {
		log.Printf("Apple shutdown repository: %v", err)
		return
	}
	for _, row := range rows {
		if row.RuntimeKind != "" && row.RuntimeKind != "container" {
			continue
		}
		if ctx.Err() != nil {
			break
		}
		if err := c.reconcileResource(ctx, row.ID); err != nil {
			log.Printf("Apple shutdown recovery %s: %v", row.ID, err)
			continue
		}
		finish := c.stopLocked
		if row.Ephemeral {
			finish = c.removeLocked
		}
		if err := finish(ctx, row.ID); err != nil && !errors.Is(err, sandbox.ErrAlreadyStopped) && !errors.Is(err, sandbox.ErrNotFound) {
			log.Printf("Apple shutdown %s: %v", row.ID, err)
		}
	}
	for _, cmd := range c.commands {
		select {
		case <-cmd.done:
		default:
			_ = cmd.process.Kill()
		}
	}
}
