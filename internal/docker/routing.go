package docker

import (
	"context"
	moby "github.com/moby/moby/client"
	"opensbx/internal/runtimeio"
	"opensbx/internal/sandbox"
)

func (c *Client) Routing(ctx context.Context, id string) (runtimeio.RoutingState, error) {
	row, err := c.repo.FindByID(id)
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
	if err := c.verifyOwnerSecurity(row, info.Container); err != nil {
		return runtimeio.RoutingState{}, err
	}
	ports := extractPorts(info.Container.NetworkSettings.Ports)
	main := row.Port
	if main == "" && len(ports) == 1 {
		for p := range ports {
			main = p
		}
	}
	return runtimeio.RoutingState{Running: info.Container.State.Running, Network: runtimeio.SandboxNetwork{MainPort: main, PortsMap: ports}}, nil
}

// GetNetwork returns current exposed port mappings and selected main routing port.
func (c *Client) GetNetwork(ctx context.Context, id string) (runtimeio.SandboxNetwork, error) {
	sb, err := c.repo.FindByID(id)
	if err != nil {
		return runtimeio.SandboxNetwork{}, err
	}
	if sb == nil {
		return runtimeio.SandboxNetwork{}, sandbox.ErrNotFound
	}

	info, err := c.cli.ContainerInspect(ctx, id, moby.ContainerInspectOptions{})
	if err != nil {
		return runtimeio.SandboxNetwork{}, wrapNotFound(err)
	}
	if err := c.verifyOwnerSecurity(sb, info.Container); err != nil {
		return runtimeio.SandboxNetwork{}, err
	}

	ports := extractPorts(info.Container.NetworkSettings.Ports)
	mainPort := sb.Port
	if mainPort == "" && len(ports) == 1 {
		for p := range ports {
			mainPort = p
		}
	}

	return runtimeio.SandboxNetwork{MainPort: mainPort, PortsMap: ports}, nil
}
