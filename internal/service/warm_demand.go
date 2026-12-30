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

// A burst spans overlapping creations. Keep its arrival time independent
// of how long provisioning or a cold miss takes.
type warmDemand struct {
	active, peak, succeeded int
	started                 time.Time
}

func (p *warmManager) beginDemand(key sandbox.WarmImage) {
	p.mu.Lock()
	defer p.mu.Unlock()
	d := p.demand[key]
	if d == nil {
		d = &warmDemand{started: time.Now()}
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
	burst := min(d.peak, d.succeeded, limit)
	g.desired = max(g.desired-1, burst, g.rateTarget(d.started, limit))
	p.rebalanceLocked()
}

// Two successive short gaps between successful bursts are evidence that
// a single spare cannot cover arrivals during a refill. Use the slower
// interval and require two measured refills before spending extra slots.
func (g *warmTarget) rateTarget(start time.Time, limit int) int {
	previous, gap := g.lastInterval, start.Sub(g.lastRequest)
	if g.lastRequest.IsZero() {
		gap = 0
	}
	g.lastRequest, g.lastInterval = start, gap
	if previous <= 0 || gap <= 0 || g.refill.samples < 2 {
		return 1
	}
	needed := 1 + (g.refill.mean-1)/max(previous, gap)
	return int(min(needed, time.Duration(limit)))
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
