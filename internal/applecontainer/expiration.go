package applecontainer

import (
	"context"
	"errors"
	"fmt"
	"log"
	"math"
	"time"

	"opensbx/internal/database"
	"opensbx/internal/runtimeio"
	"opensbx/internal/sandbox"
)

const sampleLead = 3 * time.Second

func (c *Client) scheduleLocked(id string, timeout int) {
	deadline := c.now().Add(runtimeio.CreateSandboxRequest{Timeout: timeout}.TTL())
	c.scheduleDeadline(id, deadline, deadline.Sub(c.now()))
}

func (c *Client) scheduleDeadline(id string, deadline time.Time, delay time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if e := c.timers[id]; e != nil {
		e.stop()
	}
	e := &expiration{at: deadline}
	// The native CLI needs two seconds to sample. Start once before expiry
	// without holding the lifecycle lock or delaying the actual stop.
	if delay >= sampleLead && deadline.After(c.now()) {
		ctx, cancel := context.WithCancel(context.Background())
		t := time.AfterFunc(delay-sampleLead, func() { c.sampleBeforeExpiry(ctx, id, e) })
		e.cancelSample = func() { t.Stop(); cancel() }
	}
	e.timer = time.AfterFunc(delay, func() {
		key := fmt.Sprintf("ttl:%s:%p", id, e)
		c.recovery.Schedule(key, func(ctx context.Context) error {
			unlock, err := c.lifecycle.Lock(ctx, id)
			if err != nil {
				return err
			}
			defer unlock()
			c.expireLocked(ctx, id, e)
			return nil
		})
		_ = c.recovery.Run(context.Background(), key)
	})
	c.timers[id] = e
}

// The scheduled read owns the last few seconds. Never block expiration
// behind a second two-second CLI call under the native lock.
func (c *Client) sampleFinal(ctx context.Context, op *database.Operation) {
	if c.lifecycle.Closing() {
		return
	}
	if e := c.getTimerEntry(op.NativeID); e != nil && e.at.Sub(c.now()) <= sampleLead {
		return
	}
	runtimeio.SampleFinal(ctx, c.repo, op, c.usage)
}

func (e *expiration) stop() {
	e.timer.Stop()
	if e.cancelSample != nil {
		e.cancelSample()
	}
}

func (c *Client) sampleBeforeExpiry(parent context.Context, id string, e *expiration) {
	ctx, cancel := context.WithTimeout(parent, e.at.Sub(c.now()))
	defer cancel()
	unlock, err := c.lifecycle.Lock(ctx, id)
	if err != nil {
		return
	}
	row, err := c.owned(id)
	if err != nil || row.Ephemeral || c.getTimerEntry(id) != e {
		unlock()
		return
	}
	repo := c.repo.WithContext(ctx)
	session, err := repo.ActiveSession(row.ID)
	unlock()
	if err != nil || session == 0 {
		return
	}
	stats, err := c.usage(ctx, id)
	if err != nil {
		return
	}
	s := database.UsageSample{SessionID: session, At: c.now(), Stats: stats}
	unlock, err = c.lifecycle.Lock(ctx, id)
	if err != nil {
		return
	}
	defer unlock()
	if c.getTimerEntry(id) == e {
		if err := repo.ObserveUsage(row.ID, s); err != nil && ctx.Err() == nil {
			log.Printf("record Apple usage before expiration: %v", err)
		}
	}
}

func (c *Client) expireLocked(ctx context.Context, id string, e *expiration) {
	deadline := e.at
	if c.getTimerEntry(id) != e || c.lifecycle.Closing() {
		return
	}
	if err := c.reconcileResource(ctx, id); err != nil {
		log.Printf("Apple sandbox TTL recovery failed for %s: %v", id, err)
		c.scheduleDeadline(id, deadline, 30*time.Second)
		return
	}
	if c.getTimerEntry(id) == nil {
		return
	} // Reconciliation already stopped or removed it.
	row, err := c.repo.FindByID(id)
	if err != nil {
		log.Printf("Apple TTL ownership lookup %s: %v", id, err)
		c.scheduleDeadline(id, deadline, 30*time.Second)
		return
	}
	if row == nil {
		c.clearTimer(id)
		return
	}
	if row.ExpiresAt != nil && row.ExpiresAt.After(deadline) && row.ExpiresAt.After(c.now()) {
		c.scheduleDeadline(id, *row.ExpiresAt, row.ExpiresAt.Sub(c.now()))
		return
	}
	expire := c.stopExpired
	if row.Ephemeral {
		expire = c.removeLocked
	}
	if err := expire(ctx, id); err != nil && !errors.Is(err, sandbox.ErrAlreadyStopped) && !errors.Is(err, sandbox.ErrNotFound) {
		log.Printf("Apple sandbox TTL stop failed for %s: %v", id, err)
		c.scheduleDeadline(id, deadline, 30*time.Second)
	}
}
func (c *Client) clearTimer(id string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if e := c.timers[id]; e != nil {
		e.stop()
		delete(c.timers, id)
	}
}

func (c *Client) RenewExpiration(ctx context.Context, id string, timeout int) error {
	unlock, lockErr := c.lifecycle.Lock(ctx, id)
	if lockErr != nil {
		return lockErr
	}
	defer unlock()
	if timeout <= 0 || int64(timeout) > int64(math.MaxInt64/int64(time.Second)) {
		return errors.New("invalid sandbox timeout")
	}
	info, err := c.lookup(ctx, id)
	if err != nil {
		return err
	}
	if info.Status.State != "running" {
		if err := c.repo.RequireIdle("container", id); err != nil {
			return err
		}
		return sandbox.ErrNotRunning
	}
	deadline := c.now().Add(time.Duration(timeout) * time.Second)
	if err := c.repo.SetDeadline(id, "container", &deadline); err != nil {
		return err
	}
	c.scheduleDeadline(id, deadline, deadline.Sub(c.now()))
	return nil
}

func (c *Client) getTimerEntry(id string) *expiration {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.timers[id]
}
