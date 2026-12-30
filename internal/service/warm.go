package service

import (
	"context"
	"errors"
	"fmt"
	"log"
	"slices"
	"strings"
	"sync"
	"time"

	"opensbx/internal/database"
	"opensbx/internal/sandbox"
	"opensbx/internal/warmtrace"
)

const (
	maxWarm     = 8
	historySize = 3
	maxFills    = 2
)

// Each target owns its idle instances. Taking a sandbox removes it from
// the target before any native IO. It can never return to the idle set.
type warmTarget struct {
	cold, warm         latency
	key                sandbox.WarmImage
	manual             bool
	count              int
	desired            int // Automatic demand before applying the shared slot budget.
	waiters, confirmed int
	lastUsed           time.Time
	ready              []sandbox.Created
	fallback           []sandbox.WarmUsage // Older VM history until the first successful fill.
	cancel             context.CancelFunc
	cancelFill         context.CancelFunc
	wake               chan struct{}
	done               chan struct{}
	failure, cleanup   error
}

func (g *warmTarget) status() sandbox.WarmStatus {
	return sandbox.WarmStatus{Image: g.key.Ref, Network: g.key.Policy.Network, Manual: g.manual, Ready: len(g.ready), Target: g.count, LastUsed: g.lastUsed}
}

func (g *warmTarget) signal() {
	select {
	case g.wake <- struct{}{}:
	default:
	}
}

type warmManager struct {
	app     *Service
	runtime sandbox.WarmRuntime
	policy  sandbox.SecurityPolicy
	auto    bool
	ctx     context.Context
	cancel  context.CancelFunc
	fill    chan struct{}
	wg      sync.WaitGroup

	mu         sync.Mutex
	paused     bool // Host memory pressure suspends automatic targets only.
	foreground int
	quiet      chan struct{}
	demand     map[sandbox.WarmImage]*warmDemand
	targets    map[string]*warmTarget
	changed    chan struct{}
	// SQLite writes must not hold up other targets' allocation or cleanup.
	historyMu sync.Mutex
	history   database.WarmHistory
}

// StartWarming runs once after recovery, minimum policy and listener setup.
// Even with automatic learning disabled, explicit targets remain available.
func (s *Service) StartWarming(ctx context.Context, auto bool) (func(), error) {
	return s.startWarming(ctx, auto, hostMemoryPressure)
}

func (s *Service) startWarming(ctx context.Context, auto bool, pressure func() bool) (func(), error) {
	runtime, ok := s.Runtime.(sandbox.WarmRuntime)
	if !ok {
		return nil, sandbox.ErrUnsupported
	}
	policy, err := resolveSecurity(sandbox.SecurityOptions{}, s.minimum, 0, s.caps.Security)
	if err != nil {
		return nil, err
	}
	history, err := s.repo.WithContext(ctx).LoadWarmHistory(s.caps.Runtime)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(ctx)
	p := &warmManager{app: s, runtime: runtime, policy: policy, auto: auto, ctx: ctx, cancel: cancel,
		targets: make(map[string]*warmTarget), changed: make(chan struct{}), fill: make(chan struct{}, maxFills),
		demand: make(map[sandbox.WarmImage]*warmDemand), history: history}
	s.warm = p
	if auto {
		p.paused = pressure()
		p.wg.Go(func() { p.watchPressure(pressure) })
	}
	if auto && !history.Disabled {
		p.mu.Lock()
		p.replayLocked(history.Recent)
		p.mu.Unlock()
	}
	return p.stop, nil
}

func (p *warmManager) replayLocked(recent []sandbox.WarmUsage) {
	for i, entry := range recent {
		key := entry.Image
		if key.Policy != p.policy || key.Isolation != p.app.caps.Isolation || p.targets[key.Ref] != nil {
			continue
		}
		key.Resources = p.idleSize(key.Resources)
		g := p.startLocked(key, 1, false, entry.LastUsed)
		if g == nil {
			return
		}
		// VMs have one automatic slot. Keep validation in the background
		// worker so inspecting a large image never delays daemon readiness.
		if p.fixedSizeVM() {
			g.fallback = recent[i+1:]
			return
		}
	}
}

func (p *warmManager) stop() {
	p.mu.Lock()
	p.cancel()
	p.notifyLocked()
	p.mu.Unlock()
	p.wg.Wait()
}

func (p *warmManager) notifyLocked() {
	close(p.changed)
	p.changed = make(chan struct{})
}

func (p *warmManager) fixedSizeVM() bool {
	return p.app.caps.Runtime == "container" || p.app.caps.Runtime == "firecracker"
}

func (p *warmManager) autoLimit() int {
	if p.fixedSizeVM() {
		return 1
	}
	return 3
}

func (p *warmManager) idleSize(request sandbox.ResourceLimits) sandbox.ResourceLimits {
	switch {
	case p.app.caps.ElasticWarm:
		return sandbox.ResourceLimits{CPUs: 0.25, MemoryMB: 256}
	case p.fixedSizeVM():
		return request.WithDefaults()
	default:
		return sandbox.ResourceLimits{}.WithDefaults()
	}
}

func (p *warmManager) key(ref string, image sandbox.Image, request sandbox.ResourceLimits, policy sandbox.SecurityPolicy) sandbox.WarmImage {
	return sandbox.WarmImage{Ref: ref, Root: image.RootDigest, Manifest: image.ManifestDigest, Policy: policy,
		Isolation: p.app.caps.Isolation, Resources: p.idleSize(request)}
}

func (p *warmManager) eligible(opts sandbox.CreateOptions, policy sandbox.SecurityPolicy) bool {
	if len(opts.Ports) != 0 || len(opts.Env) != 0 {
		return false
	}
	if policy != p.policy {
		p.mu.Lock()
		g := p.targets[opts.Image]
		match := g != nil && g.manual && g.key.Policy == policy
		p.mu.Unlock()
		if !match {
			return false
		}
	}
	request := opts.Resources.WithDefaults()
	idle := p.idleSize(request)
	return request == idle || p.app.caps.ElasticWarm && request.MemoryMB >= idle.MemoryMB && request.CPUs >= idle.CPUs
}

// A miss requires automatic warming or a matching manual target.
func (p *warmManager) take(ctx context.Context, key sandbox.WarmImage, opts sandbox.CreateOptions, ephemeral bool) (item sandbox.Created, hit, attempted bool) {
	p.mu.Lock()
	g := p.targets[key.Ref]
	attempted = p.auto || g != nil && g.key == key
	if g == nil || g.key != key || len(g.ready) == 0 || p.paused && !g.manual || ctx.Err() != nil || p.ctx.Err() != nil {
		p.mu.Unlock()
		return sandbox.Created{}, false, attempted
	}
	item = g.ready[0]
	g.ready = g.ready[1:]
	g.lastUsed = time.Now().UTC()
	p.mu.Unlock()

	done := warmtrace.Start("claim")
	err := p.runtime.ClaimWarm(ctx, item.ID, key, opts, ephemeral)
	done()
	g.signal()
	if err != nil {
		p.discard(item.ID)
		return sandbox.Created{}, false, true
	}
	p.remember(key)
	if opts.Name != "" {
		item.Name = opts.Name
	}
	item.Tags = opts.Tags
	return item, true, true
}

// Learn only after successful provisioning. An explicit target takes
// precedence, but its requested count is never written to history.
func (p *warmManager) used(key sandbox.WarmImage) {
	p.mu.Lock()
	if p.ctx.Err() != nil {
		p.mu.Unlock()
		return
	}
	g := p.targets[key.Ref]
	if g != nil && g.manual && g.key.Policy != key.Policy {
		p.mu.Unlock()
		return
	}
	if g != nil && g.key != key {
		// A differently sized VM cannot be resized. Keep a confirmed
		// manual count when replacing the same image, never across a retag.
		previous := g.key
		previous.Resources = key.Resources
		if previous == key && g.manual {
			if g.waiters == 0 && g.confirmed > 0 {
				g = p.startLocked(key, g.confirmed, true, g.lastUsed)
				g.confirmed = g.count
			}
		} else {
			p.retireLocked(g)
			g = nil
		}
	}
	if g == nil && p.auto && key.Policy == p.policy {
		g = p.startLocked(key, 1, false, time.Time{})
	}
	if g != nil {
		g.lastUsed = time.Now().UTC()
	}
	p.mu.Unlock()
	p.remember(key)
}

func (p *warmManager) remember(key sandbox.WarmImage) {
	// Only replay the daemon's default policy on a later start.
	if !p.auto || key.Policy != p.policy {
		return
	}
	p.historyMu.Lock()
	defer p.historyMu.Unlock()
	if p.history.Disabled || p.ctx.Err() != nil {
		return
	}
	recent := []sandbox.WarmUsage{{Image: key, LastUsed: time.Now().UTC()}}
	for _, entry := range p.history.Recent {
		if entry.Image.Ref != key.Ref && len(recent) < historySize {
			recent = append(recent, entry)
		}
	}
	next := p.history
	next.Recent = recent
	done := warmtrace.Start("history")
	err := p.app.repo.SaveWarmHistory(next)
	done()
	if err != nil {
		log.Printf("could not persist prewarm history: %v", err)
		return
	}
	p.history = next
}

func (s *Service) ImageMetrics(ctx context.Context) ([]sandbox.ImageMetrics, error) {
	return s.repo.WithContext(ctx).ImageMetrics(s.caps.Runtime)
}

func (s *Service) WarmHistory(ctx context.Context, action string) (bool, []sandbox.WarmUsage, error) {
	p := s.warm
	if p == nil {
		return false, nil, sandbox.ErrUnsupported
	}
	p.historyMu.Lock()
	defer p.historyMu.Unlock()
	next := p.history
	save := s.repo.WithContext(ctx).SaveWarmHistory
	switch action {
	case "ls":
		return !next.Disabled, slices.Clone(next.Recent), nil
	case "on", "off":
		next.Disabled = action == "off"
	case "clear":
		next.Recent = nil
		save = s.repo.WithContext(ctx).ClearWarmHistory
	default:
		return false, nil, sandbox.ErrInvalidInput
	}
	if err := save(next); err != nil {
		return false, nil, err
	}
	p.history = next
	return !next.Disabled, slices.Clone(next.Recent), nil
}

func (s *Service) ListWarm() []sandbox.WarmStatus {
	p := s.warm
	if p == nil {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	result := make([]sandbox.WarmStatus, 0, len(p.targets))
	for _, g := range p.targets {
		status := g.status()
		if p.paused && !g.manual {
			status.Paused = true
			status.Ready = 0
		}
		result = append(result, status)
	}
	slices.SortFunc(result, func(a, b sandbox.WarmStatus) int { return strings.Compare(a.Image, b.Image) })
	return result
}

func (s *Service) WarmWithSecurity(ctx context.Context, ref string, count int, options sandbox.SecurityOptions) (sandbox.WarmStatus, error) {
	var empty sandbox.WarmStatus
	p := s.warm
	if p == nil {
		return empty, sandbox.ErrUnsupported
	}
	if ref == "" || count < 1 || count > maxWarm {
		return empty, fmt.Errorf("%w: supply a local image and a count between 1 and %d", sandbox.ErrInvalidInput, maxWarm)
	}
	policy, err := resolveSecurity(options, s.minimum, 0, s.caps.Security)
	if err != nil {
		return empty, err
	}
	ctx, cancel := context.WithTimeout(ctx, 4*time.Minute)
	defer cancel()
	image, err := s.images.ResolveImage(ctx, ref, s.caps.Platform)
	if err != nil {
		return empty, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if err := errors.Join(ctx.Err(), p.ctx.Err()); err != nil {
		return empty, err
	}
	key := p.key(ref, image, sandbox.ResourceLimits{}, policy)
	if current := p.targets[ref]; current != nil && current.key.Root == key.Root && current.key.Manifest == key.Manifest {
		key.Resources = current.key.Resources
	}
	g := p.startLocked(key, count, true, time.Time{})
	if g == nil {
		return empty, fmt.Errorf("%w: manual reserves cannot exceed %d sandboxes in total", sandbox.ErrInvalidInput, maxWarm)
	}
	// An interrupted first fill must not silently create a permanent target.
	// Concurrent callers can finish the same request; a failed increase falls
	// back to the last confirmed count.
	g.waiters++
	defer func() {
		g.waiters--
		if g.waiters != 0 || p.targets[ref] != g {
			return
		}
		if g.confirmed == 0 {
			p.retireLocked(g)
		} else if g.count > g.confirmed {
			g.count = g.confirmed
			p.rebalanceLocked()
			g.signal()
		}
	}()
	for {
		if g.failure != nil {
			return empty, g.failure
		}
		if p.targets[ref] != g || g.count != count {
			return empty, fmt.Errorf("%w: reserve changed during preparation", sandbox.ErrInvalidInput)
		}
		if len(g.ready) == count {
			g.confirmed = count
			return g.status(), nil
		}
		changed := p.changed
		p.mu.Unlock()
		select {
		case <-changed:
		case <-ctx.Done():
		case <-p.ctx.Done():
		}
		p.mu.Lock()
		if err := errors.Join(ctx.Err(), p.ctx.Err()); err != nil {
			return empty, err
		}
	}
}

func (s *Service) RemoveWarm(ctx context.Context, ref string) error {
	p := s.warm
	if p == nil {
		return sandbox.ErrUnsupported
	}
	p.mu.Lock()
	var removed []*warmTarget
	for name, g := range p.targets {
		if ref == "" || name == ref {
			p.retireLocked(g)
			removed = append(removed, g)
		}
	}
	p.mu.Unlock()
	var result error
	for _, g := range removed {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-g.done:
			result = errors.Join(result, g.cleanup)
		}
	}
	return result
}
