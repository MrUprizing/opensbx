package service

import (
	"cmp"
	"context"
	"slices"
	"time"

	"opensbx/internal/sandbox"
)

// Foreground requests never wait for a refill. Already running fills can
// finish (or share their image verification); queued fills yield to demand.
func (p *warmManager) beginRequest() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.foreground == 0 {
		p.quiet = make(chan struct{})
	}
	p.foreground++
}

func (p *warmManager) endRequest() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.foreground--
	if p.foreground == 0 {
		close(p.quiet)
		p.quiet = nil
	}
}

func (p *warmManager) waitForRequests(ctx context.Context) error {
	for {
		p.mu.Lock()
		quiet := p.quiet
		p.mu.Unlock()
		if quiet == nil {
			return ctx.Err()
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-quiet:
		}
	}
}

// Count overlapping creations, not long-lived user sandboxes. An isolated
// request after a burst reduces the learned size by one, down to one spare.
type warmDemand struct {
	active, peak, succeeded int
}

func (p *warmManager) beginDemand(key sandbox.WarmImage) {
	p.mu.Lock()
	defer p.mu.Unlock()
	d := p.demand[key]
	if d == nil {
		d = &warmDemand{}
		p.demand[key] = d
	}
	d.active++
	d.peak = max(d.peak, d.active)
}

// Session-local moving means avoid a SQLite lookup under the manager lock.
// Require repeated evidence before changing the order of surplus allocation.
type latency struct {
	mean    time.Duration
	samples int
}

func (l *latency) observe(elapsed time.Duration) {
	l.samples = min(8, l.samples+1)
	l.mean += (elapsed - l.mean) / time.Duration(l.samples)
}

func (g *warmTarget) savings() time.Duration {
	if g.cold.samples < 3 || g.warm.samples < 3 {
		return 0
	}
	return max(0, g.cold.mean-g.warm.mean).Truncate(time.Millisecond)
}

func (p *warmManager) endDemand(key sandbox.WarmImage, success, hit bool, elapsed time.Duration) {
	p.mu.Lock()
	defer p.mu.Unlock()
	d := p.demand[key]
	g := p.targets[key.Ref]
	if success {
		d.succeeded++
		if g != nil && !g.manual && g.key == key && !p.paused {
			if hit {
				g.warm.observe(elapsed)
			} else {
				g.cold.observe(elapsed)
			}
		}
	}
	d.active--
	if d.active > 0 {
		return
	}
	delete(p.demand, key)
	if d.succeeded == 0 || g == nil || g.manual || g.key != key || p.paused {
		return
	}
	limit := 4
	if p.fixedSizeVM() {
		limit = 2
	}
	g.desired = max(g.desired-1, min(d.peak, d.succeeded, limit))
	p.rebalanceLocked()
}

// Manual counts are fixed. First protect one slot per automatic image,
// then prioritize measured time saved and break ties by recency.
func (p *warmManager) rebalanceLocked() {
	free := maxWarm
	var automatic []*warmTarget
	for _, g := range p.targets {
		if g.manual {
			free -= g.count
		} else {
			automatic = append(automatic, g)
			free--
		}
	}
	slices.SortFunc(automatic, func(a, b *warmTarget) int {
		if saved := cmp.Compare(b.savings(), a.savings()); saved != 0 {
			return saved
		}
		return b.lastUsed.Compare(a.lastUsed)
	})
	for _, g := range automatic {
		extra := min(g.desired-1, free)
		free -= extra
		if g.count != 1+extra {
			g.count = 1 + extra
			g.signal()
		}
	}
}
