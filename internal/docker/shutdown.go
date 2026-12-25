package docker

import (
	"context"
	"errors"
	"log"
)

// Shutdown cancels all pending timers, running commands, and stops tracked containers.
// Called during graceful shutdown to prevent orphaned containers.
func (c *Client) Shutdown(ctx context.Context) {
	defer c.CloseEgress()
	c.recovery.Stop()
	unlock, err := c.lifecycle.Shutdown(ctx)
	if err != nil {
		log.Printf("docker shutdown: %v", err)
		return
	}
	defer unlock()

	commandCount := 0
	c.commands.Range(func(_, _ any) bool {
		commandCount++
		return true
	})

	timerCount := 0
	c.timers.Range(func(_, _ any) bool {
		timerCount++
		return true
	})

	log.Printf("docker shutdown: canceling %d commands, stopping %d sandboxes", commandCount, timerCount)

	// Cancel all running commands.
	c.commands.Range(func(key, value any) bool {
		rc := value.(*runningCommand)
		rc.cancel()
		return true
	})

	c.timers.Range(func(key, value any) bool {
		id := key.(string)
		c.cancelTimer(id)
		if err := c.stopForShutdown(ctx, id); err != nil {
			if errors.Is(err, context.DeadlineExceeded) {
				log.Printf("docker shutdown: stop sandbox %s timeout", id)
			} else {
				log.Printf("docker shutdown: stop sandbox %s: %v", id, err)
			}
		}
		return true
	})
}
