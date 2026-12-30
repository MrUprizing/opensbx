//go:build linux

package firecracker

import (
	"context"
	"errors"

	gp "opensbx/internal/guestprotocol"
	"opensbx/internal/runtimeio"
	"opensbx/internal/warmtrace"
)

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
