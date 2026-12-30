package service

import "time"

// Keep target identities while suspended so that removal, LRU eviction and
// history-off sessions still work. Only idle automatic guests are reclaimed.
func (p *warmManager) setPressure(high bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if high == p.paused {
		return
	}
	p.paused = high
	for _, g := range p.targets {
		if !g.manual {
			g.lastRequest, g.lastInterval = time.Time{}, 0
			if high && g.cancelFill != nil {
				g.cancelFill()
			}
			g.signal()
		}
	}
}

func (p *warmManager) watchPressure(pressure func() bool) {
	tick := time.NewTicker(5 * time.Second)
	defer tick.Stop()
	// Require sustained recovery before re-creating the guests we just shed.
	var normalSince time.Time
	for {
		select {
		case <-p.ctx.Done():
			return
		case now := <-tick.C:
			if pressure() {
				normalSince = time.Time{}
				p.setPressure(true)
			} else if normalSince.IsZero() {
				normalSince = now
			} else if now.Sub(normalSince) >= 30*time.Second {
				p.setPressure(false)
			}
		}
	}
}
