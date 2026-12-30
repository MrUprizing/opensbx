//go:build linux

package firecracker

import (
	"context"
	"errors"
	"time"

	gp "opensbx/internal/guestprotocol"
	"opensbx/internal/runtimeio"
	"opensbx/internal/warmtrace"
)

// A reserve owns one stream pinned to a single boot. The guest accepts only
// a fresh single-sample request after acknowledging the channel. Older kits
// reject the handshake and continue to use ordinary stats connections.
type reserveChannel struct {
	g           *guestConn
	token, boot string
}

func (c *Client) closeReserveChannel(id string) {
	if v, ok := c.telemetry.LoadAndDelete(id); ok {
		_ = v.(*reserveChannel).g.Close()
	}
}

func (c *Client) prepareReserveChannel(ctx context.Context, m *instance) {
	id := m.Request.ID
	if _, ok := c.telemetry.Load(id); ok {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	g, err := connectGuest(ctx, c.backend.jail(id)+"/guest.sock")
	if err != nil {
		return
	}
	_, err = g.call(gp.Frame{Kind: "prepareStats"}, "ready")
	// Detach from the fill context only after admission. No sample has
	// been taken. The lock transfers sole ownership to the ready reserve.
	if err != nil || !g.stop() || ctx.Err() != nil {
		_ = g.Close()
		return
	}
	c.telemetry.Store(id, &reserveChannel{g: g, token: m.Request.Token, boot: m.BootOperation})
}

func (c *Client) reserveUsage(m *instance) runtimeio.Sampler {
	return func(ctx context.Context, id string) (runtimeio.SandboxStats, error) {
		if v, ok := c.telemetry.LoadAndDelete(id); ok {
			ch := v.(*reserveChannel)
			g := ch.g
			if ch.token == m.Request.Token && ch.boot == m.BootOperation && ctx.Err() == nil {
				g.stop = context.AfterFunc(ctx, func() { _ = g.Conn.Close() })
				if err := g.SetDeadline(time.Now().Add(100 * time.Millisecond)); err == nil {
					done := warmtrace.Start("prepared_sample")
					stats, err := readStats(g, true)
					done()
					if err == nil {
						return stats, nil
					}
					return c.usage(ctx, id)
				}
			}
			_ = g.Close()
		}
		// A lost idle stream can only lose a read. Never replay a mutation.
		return c.usage(ctx, id)
	}
}

func (c *Client) Stats(ctx context.Context, id string) (runtimeio.SandboxStats, error) {
	var result runtimeio.SandboxStats
	g, err := c.dialGuest(ctx, id)
	if err != nil {
		return result, err
	}
	return readStats(g, false)
}

// Called only with the lifecycle lock and a verified running VMM. A stop
// intent is already pending, so opening a new user session is disallowed.
func (c *Client) usage(ctx context.Context, id string) (runtimeio.SandboxStats, error) {
	done := warmtrace.Start("vsock_connect")
	g, err := connectGuest(ctx, c.backend.jail(id)+"/guest.sock")
	done()
	if err != nil {
		return runtimeio.SandboxStats{}, err
	}
	done = warmtrace.Start("guest_sample")
	stats, err := readStats(g, true)
	done()
	return stats, err
}

func readStats(g *guestConn, single bool) (runtimeio.SandboxStats, error) {
	var result runtimeio.SandboxStats
	defer g.Close()
	reply, err := g.call(gp.Frame{Kind: "stats", SingleSample: single}, "stats")
	if err != nil {
		return result, err
	}
	s := reply.Stats
	if s == nil || s.Limit == 0 || s.Usage > s.Limit || s.CPU < 0 || s.CPU > 25600 {
		return result, errors.New("invalid guest stats")
	}
	result.CPU, result.PIDs = s.CPU, s.PIDs
	result.Counters = s.Counters
	result.Memory = runtimeio.MemoryUsage{Limit: s.Limit, Usage: s.Usage, Percent: 100 * float64(s.Usage) / float64(s.Limit)}
	return result, nil
}
