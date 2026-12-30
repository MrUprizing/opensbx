package docker

import (
	"context"
	"fmt"

	"opensbx/internal/runtimeio"
	"opensbx/internal/sandbox"

	moby "github.com/moby/moby/client"
)

func (c *Client) Routing(ctx context.Context, id string) (runtimeio.RoutingState, error) {
	row, err := c.repo.WithContext(ctx).FindByNativeID(id)
	if err != nil {
		return runtimeio.RoutingState{}, err
	}
	if row == nil {
		return runtimeio.RoutingState{}, sandbox.ErrNotFound
	}
	info, err := c.cli.ContainerInspect(ctx, id, moby.ContainerInspectOptions{})
	if err != nil {
		return runtimeio.RoutingState{}, wrapNotFound(err)
	}
	if err := c.verifyOwnerSecurity(ctx, row, info.Container); err != nil {
		return runtimeio.RoutingState{}, err
	}
	if info.Container.State == nil || info.Container.NetworkSettings == nil {
		return runtimeio.RoutingState{}, fmt.Errorf("incomplete Docker routing information for %s", id)
	}
	ports := extractPorts(info.Container.NetworkSettings.Ports)
	main := row.Port
	if main == "" && len(ports) == 1 {
		for p := range ports {
			main = p
		}
	}
	return runtimeio.RoutingState{Running: isRunning(info.Container.State), Network: runtimeio.SandboxNetwork{MainPort: main, PortsMap: ports}}, nil
}

// GetNetwork returns current exposed port mappings and selected main routing port.
func (c *Client) GetNetwork(ctx context.Context, id string) (runtimeio.SandboxNetwork, error) {
	state, err := c.Routing(ctx, id)
	return state.Network, err
}
