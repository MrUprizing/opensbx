package service

import (
	"context"
	"errors"
	"fmt"
	"log"
	"slices"
	"sync"
	"time"

	"opensbx/internal/sandbox"
	"opensbx/internal/warmtrace"
)

// One coordinator per target, with bounded native fills across the daemon.
// Automatic targets may be evicted, never an explicit reservation.
func (p *warmManager) startLocked(key sandbox.WarmImage, count int, manual bool, lastUsed time.Time) *warmTarget {
	var automatic []*warmTarget
	total := count
	for ref, g := range p.targets {
		if ref == key.Ref {
			continue
		}
		if g.manual {
			total += g.count
		} else {
			automatic = append(automatic, g)
		}
	}
	if total > maxWarm {
		return nil
	}
	slices.SortFunc(automatic, func(a, b *warmTarget) int { return a.lastUsed.Compare(b.lastUsed) })
	limit := p.autoLimit()
	if !manual {
		limit--
	}
	for len(automatic) > min(limit, maxWarm-total) {
		p.retireLocked(automatic[0])
		automatic = automatic[1:]
	}
	if old := p.targets[key.Ref]; old != nil {
		if old.key == key {
			old.manual, old.count, old.failure = manual, count, nil
			old.confirmed = min(old.confirmed, count)
			p.rebalanceLocked()
			old.signal()
			p.notifyLocked()
			return old
		}
		p.retireLocked(old)
	}
	ctx, cancel := context.WithCancel(p.ctx)
	g := &warmTarget{key: key, count: count, desired: 1, manual: manual, lastUsed: lastUsed,
		cancel: cancel, wake: make(chan struct{}, 1), done: make(chan struct{})}
	p.targets[key.Ref] = g
	p.rebalanceLocked()
	p.wg.Go(func() { p.maintain(ctx, g) })
	return g
}

func (p *warmManager) retireLocked(g *warmTarget) {
	if p.targets[g.key.Ref] == g {
		delete(p.targets, g.key.Ref)
		g.cancel()
		p.rebalanceLocked()
		p.notifyLocked()
	}
}

func (p *warmManager) retireStaleLocked(g *warmTarget) {
	if p.targets[g.key.Ref] != g {
		return
	}
	p.retireLocked(g)
	if !g.manual && p.ctx.Err() == nil {
		p.replayLocked(g.fallback)
	}
}

func (p *warmManager) discard(id sandbox.SandboxID) error {
	ctx, cancel := context.WithTimeout(p.ctx, 15*time.Second)
	defer cancel()
	err := p.runtime.DiscardWarm(ctx, id)
	if errors.Is(err, sandbox.ErrNotFound) {
		return nil
	}
	if err != nil {
		log.Printf("prewarm cleanup pending for %s: %v", id, err)
	}
	return err
}

func (p *warmManager) maintain(ctx context.Context, g *warmTarget) {
	defer close(g.done)
	defer func() {
		p.mu.Lock()
		p.retireLocked(g)
		remaining := g.ready
		g.ready = nil
		p.mu.Unlock()
		// The runtime's exclusive shutdown drains all remaining ephemeral owners.
		for _, item := range remaining {
			if p.ctx.Err() != nil {
				break
			}
			g.cleanup = errors.Join(g.cleanup, p.discard(item.ID))
		}
	}()
	tick := time.NewTicker(30 * time.Second)
	defer tick.Stop()
	for ctx.Err() == nil {
		p.mu.Lock()
		count := g.count
		if p.paused && !g.manual {
			count = 0
		}
		if len(g.ready) > count {
			extra := g.ready[count:]
			g.ready = g.ready[:count]
			p.notifyLocked()
			p.mu.Unlock()
			for _, item := range extra {
				p.discard(item.ID)
			}
			continue
		}
		need := min(count-len(g.ready), maxFills)
		if need > 0 && p.quiet != nil {
			// Size the batch only once the entire burst has reported demand.
			quiet := p.quiet
			p.mu.Unlock()
			select {
			case <-ctx.Done():
				return
			case <-quiet:
			case <-g.wake:
			}
			continue
		}
		var fillCtx context.Context
		if need > 0 {
			fillCtx, g.cancelFill = context.WithCancel(ctx)
		}
		p.mu.Unlock()
		if need > 0 {
			items, err := p.prepareBatch(fillCtx, g, need)
			p.mu.Lock()
			interrupted := fillCtx.Err() != nil
			g.cancelFill()
			g.cancelFill = nil
			// Keep ownership of successful siblings even when a fill failed
			// or the target was retired. The worker drains surplus on exit.
			g.ready = append(g.ready, items...)
			if err != nil && interrupted {
				p.notifyLocked()
				p.mu.Unlock()
				continue
			}
			g.failure = err
			if err == nil {
				g.fallback = nil
			} else if errors.Is(err, sandbox.ErrImageNotFound) {
				p.retireStaleLocked(g)
			} else if !g.manual {
				p.retireLocked(g)
			}
			p.notifyLocked()
			p.mu.Unlock()
			if err == nil {
				continue
			}
			if ctx.Err() != nil {
				return
			}
			log.Printf("prewarm failed for %q: %v", g.key.Ref, err)
		}
		select {
		case <-ctx.Done():
			return
		case <-g.wake:
		case <-tick.C:
			p.checkIdle(ctx, g)
		}
	}
}

func (p *warmManager) prepareBatch(ctx context.Context, g *warmTarget, n int) ([]sandbox.Created, error) {
	items := make([]sandbox.Created, n)
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			item, started, err := p.prepare(ctx, g.key)
			if err != nil {
				errs[i] = err
				return
			}
			p.mu.Lock()
			// Automatic siblings can become usable independently. A manual
			// request still waits for its entire batch before confirmation.
			if g.manual {
				items[i] = item
			} else if !p.paused && ctx.Err() == nil && p.targets[g.key.Ref] == g && len(g.ready) < g.count {
				g.refill.observe(time.Since(started))
				g.ready = append(g.ready, item)
				g.fallback = nil
				p.notifyLocked()
			} else {
				p.mu.Unlock()
				err := p.discard(item.ID)
				p.mu.Lock()
				g.cleanup = errors.Join(g.cleanup, err)
			}
			p.mu.Unlock()
		})
	}
	wg.Wait()
	ready := items[:0]
	for _, item := range items {
		if item.ID != "" {
			ready = append(ready, item)
		}
	}
	return ready, errors.Join(errs...)
}

func (p *warmManager) prepare(ctx context.Context, key sandbox.WarmImage) (sandbox.Created, time.Time, error) {
	select {
	case <-ctx.Done():
		return sandbox.Created{}, time.Time{}, ctx.Err()
	case p.fill <- struct{}{}:
		defer func() { <-p.fill }()
	}
	if err := p.waitForRequests(ctx); err != nil {
		return sandbox.Created{}, time.Time{}, err
	}
	started := time.Now()
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	image, err := p.app.images.ResolveImage(ctx, key.Ref, p.app.caps.Platform)
	if err != nil {
		return sandbox.Created{}, time.Time{}, err
	}
	if p.key(key.Ref, image, key.Resources, key.Policy) != key {
		return sandbox.Created{}, time.Time{}, fmt.Errorf("%w: local image changed", sandbox.ErrImageNotFound)
	}
	// The watchdog expires individual guests, not their targets.
	opts := sandbox.CreateOptions{Image: key.Ref, Resources: key.Resources, Timeout: 24 * time.Hour, Security: policyOptions(key.Policy)}
	done := warmtrace.Start("refill_provision")
	item, err := p.app.provision(ctx, opts, provisionRequest{ephemeral: true, pinned: &image, reserve: true})
	done()
	if err != nil {
		return sandbox.Created{}, time.Time{}, err
	}
	done = warmtrace.Start("refill_check")
	err = p.runtime.CheckWarm(ctx, item.ID, key)
	done()
	if err != nil {
		p.discard(item.ID)
		return sandbox.Created{}, time.Time{}, err
	}
	return item, started, nil
}

func (p *warmManager) checkIdle(ctx context.Context, g *warmTarget) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	p.mu.Lock()
	items := slices.Clone(g.ready)
	p.mu.Unlock()
	image, err := p.app.images.ResolveImage(ctx, g.key.Ref, p.app.caps.Platform)
	if errors.Is(err, sandbox.ErrImageNotFound) || (err == nil && p.key(g.key.Ref, image, g.key.Resources, g.key.Policy) != g.key) {
		p.mu.Lock()
		p.retireStaleLocked(g)
		p.mu.Unlock()
		return
	}
	for _, item := range items {
		if ctx.Err() != nil {
			return
		}
		if err := p.runtime.CheckWarm(ctx, item.ID, g.key); err == nil || ctx.Err() != nil {
			continue
		}
		// A caller may have consumed this slot while the native check ran.
		p.mu.Lock()
		i := slices.IndexFunc(g.ready, func(x sandbox.Created) bool { return x.ID == item.ID })
		if i >= 0 {
			g.ready = slices.Delete(g.ready, i, i+1)
		}
		p.mu.Unlock()
		if i >= 0 {
			p.discard(item.ID)
		}
	}
}
