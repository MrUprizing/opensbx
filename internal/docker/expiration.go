package docker

import (
	"context"
	"errors"
	"fmt"
	"log"
	"time"

	"opensbx/internal/sandbox"

	moby "github.com/moby/moby/client"
)

// timerEntry holds a timer and a cancel channel to avoid goroutine leaks.
type timerEntry struct {
	timer     *time.Timer
	cancel    chan struct{}
	expiresAt time.Time
}

// RenewExpiration resets the auto-stop timer for a sandbox.
func (c *Client) RenewExpiration(ctx context.Context, id string, timeout int) error {
	unlock, lockErr := c.lifecycle.Lock(ctx, id)
	if lockErr != nil {
		return lockErr
	}
	defer unlock()
	info, err := c.cli.ContainerInspect(ctx, id, moby.ContainerInspectOptions{})
	if err != nil {
		return wrapNotFound(err)
	}
	if info.Container.State == nil || !info.Container.State.Running {
		if err := c.repo.RequireIdle("docker", id); err != nil {
			return err
		}
		return sandbox.ErrNotRunning
	}

	deadline := time.Now().Add(time.Duration(timeout) * time.Second)
	if err := c.repo.SetDeadline(id, "docker", &deadline); err != nil {
		return err
	}
	c.scheduleDeadline(id, deadline, time.Until(deadline))
	return nil
}

// scheduleStop creates a timer that auto-stops the sandbox after the given seconds.
// Uses a cancel channel so cancelTimer can cleanly terminate the goroutine.
func (c *Client) scheduleStop(id string, seconds int) {
	deadline := time.Now().Add(time.Duration(seconds) * time.Second)
	c.scheduleDeadline(id, deadline, time.Until(deadline))
}

func (c *Client) scheduleDeadline(id string, deadline time.Time, delay time.Duration) {
	c.timersMu.Lock()
	defer c.timersMu.Unlock()
	c.cancelTimerLocked(id)
	timer := time.NewTimer(delay)
	cancel := make(chan struct{})

	entry := &timerEntry{
		timer:     timer,
		cancel:    cancel,
		expiresAt: deadline,
	}
	c.timers.Store(id, entry)

	go func() {
		select {
		case <-timer.C:
			c.expire(id, entry)
		case <-cancel:
			// Timer was cancelled; stop it and drain the channel if needed.
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
		}
	}()
}

// cancelTimer stops and removes the expiration timer for a sandbox.
func (c *Client) cancelTimer(id string) {
	c.timersMu.Lock()
	defer c.timersMu.Unlock()
	c.cancelTimerLocked(id)
}

func (c *Client) cancelTimerLocked(id string) {
	if v, ok := c.timers.LoadAndDelete(id); ok {
		entry := v.(*timerEntry)
		entry.timer.Stop()
		close(entry.cancel)
	}
}

func (c *Client) expire(id string, entry *timerEntry) {
	key := fmt.Sprintf("ttl:%s:%p", id, entry)
	c.recovery.Schedule(key, func(ctx context.Context) error {
		unlock, lockErr := c.lifecycle.Lock(ctx, id)
		if lockErr != nil {
			return lockErr
		}
		defer unlock()
		c.expireLocked(ctx, id, entry)
		return nil
	})
	_ = c.recovery.Run(context.Background(), key)
}

func (c *Client) expireLocked(ctx context.Context, id string, entry *timerEntry) {
	if c.lifecycle.Closing() || c.getTimerEntry(id) != entry {
		return
	}
	if err := c.reconcileResource(ctx, id); err != nil {
		log.Printf("docker sandbox TTL recovery failed for %s: %v", id, err)
		c.scheduleDeadline(id, entry.expiresAt, 30*time.Second)
		return
	}
	if c.getTimerEntry(id) == nil {
		return
	} // Reconciliation already stopped or removed it.
	row, err := c.repo.FindByNativeID(id)
	if err != nil {
		log.Printf("Docker TTL ownership lookup %s: %v", id, err)
		c.scheduleDeadline(id, entry.expiresAt, 30*time.Second)
		return
	}
	if row == nil {
		c.cancelTimer(id)
		return
	}
	if row.ExpiresAt != nil && row.ExpiresAt.After(entry.expiresAt) && row.ExpiresAt.After(time.Now()) {
		c.scheduleDeadline(id, *row.ExpiresAt, time.Until(*row.ExpiresAt))
		return
	}
	expire := c.stopLocked
	if row.Ephemeral {
		expire = c.removeLocked
	}
	if err := expire(ctx, id); err != nil && !errors.Is(err, sandbox.ErrAlreadyStopped) && !errors.Is(err, sandbox.ErrNotFound) {
		log.Printf("docker sandbox TTL stop failed for %s: %v", id, err)
		c.scheduleDeadline(id, entry.expiresAt, 30*time.Second)
		return
	}
	c.cancelTimer(id)
	c.invalidateCache(id)
}

// getTimerEntry returns the timer entry for a sandbox, or nil if not tracked.
func (c *Client) getTimerEntry(id string) *timerEntry {
	if v, ok := c.timers.Load(id); ok {
		return v.(*timerEntry)
	}
	return nil
}
