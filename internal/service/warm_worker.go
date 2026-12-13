package service

import (
	"context"
	"errors"
	"fmt"
	"log"
	"slices"
	"time"

	"opensbx/internal/sandbox"
)

// One worker per target, with one native fill at a time across the daemon.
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
			old.signal()
			p.notifyLocked()
			return old
		}
		p.retireLocked(old)
	}
	ctx, cancel := context.WithCancel(p.ctx)
	g := &warmTarget{key: key, count: count, manual: manual, lastUsed: lastUsed,
		cancel: cancel, wake: make(chan struct{}, 1), done: make(chan struct{})}
	p.targets[key.Ref] = g
	p.wg.Go(func() { p.maintain(ctx, g) })
	return g
}

func (p *warmManager) retireLocked(g *warmTarget) {
	if p.targets[g.key.Ref] == g {
		delete(p.targets, g.key.Ref)
		g.cancel()
		p.notifyLocked()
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
		need := len(g.ready) < count
		var fillCtx context.Context
		if need {
			fillCtx, g.cancelFill = context.WithCancel(ctx)
		}
		p.mu.Unlock()
		if need {
			item, err := p.prepare(fillCtx, g.key)
			p.mu.Lock()
			interrupted := fillCtx.Err() != nil
			g.cancelFill()
			g.cancelFill = nil
			if err != nil && interrupted {
				p.mu.Unlock()
				continue
			}
			g.failure = err
			if err == nil {
				g.ready = append(g.ready, item)
			} else if !g.manual || errors.Is(err, sandbox.ErrImageNotFound) {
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

func (p *warmManager) prepare(ctx context.Context, key sandbox.WarmImage) (sandbox.Created, error) {
	select {
	case <-ctx.Done():
		return sandbox.Created{}, ctx.Err()
	case p.fill <- struct{}{}:
		defer func() { <-p.fill }()
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	image, err := p.app.images.ResolveImage(ctx, key.Ref, p.app.caps.Platform)
	if err != nil {
		return sandbox.Created{}, err
	}
	if p.key(key.Ref, image, key.Resources) != key {
		return sandbox.Created{}, fmt.Errorf("%w: local image changed", sandbox.ErrImageNotFound)
	}
	// The watchdog expires individual guests, not their targets.
	opts := sandbox.CreateOptions{Image: key.Ref, Resources: key.Resources, Timeout: 24 * time.Hour}
	item, err := p.app.provision(ctx, opts, true, &image, "", true)
	if err != nil {
		return sandbox.Created{}, err
	}
	if err := p.runtime.CheckWarm(ctx, item.ID, key); err != nil {
		p.discard(item.ID)
		return sandbox.Created{}, err
	}
	return item, nil
}

func (p *warmManager) checkIdle(ctx context.Context, g *warmTarget) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	p.mu.Lock()
	items := slices.Clone(g.ready)
	p.mu.Unlock()
	image, err := p.app.images.ResolveImage(ctx, g.key.Ref, p.app.caps.Platform)
	if errors.Is(err, sandbox.ErrImageNotFound) || (err == nil && p.key(g.key.Ref, image, g.key.Resources) != g.key) {
		p.mu.Lock()
		p.retireLocked(g)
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
