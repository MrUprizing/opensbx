//go:build linux

package firecracker

import (
	"context"
	"errors"

	gp "opensbx/internal/guestprotocol"
	"opensbx/internal/runtimeio"
)

func (c *Client) Stats(ctx context.Context, id string) (runtimeio.SandboxStats, error) {
	var result runtimeio.SandboxStats
	g, err := c.dialGuest(ctx, id)
	if err != nil {
		return result, err
	}
	defer g.Close()
	reply, err := g.call(gp.Frame{Kind: "stats"}, "stats")
	if err != nil {
		return result, err
	}
	s := reply.Stats
	if s == nil || s.Limit == 0 || s.Usage > s.Limit || s.CPU < 0 || s.CPU > 25600 {
		return result, errors.New("invalid guest stats")
	}
	result.CPU, result.PIDs = s.CPU, s.PIDs
	result.Memory = runtimeio.MemoryUsage{Limit: s.Limit, Usage: s.Usage, Percent: 100 * float64(s.Usage) / float64(s.Limit)}
	return result, nil
}
