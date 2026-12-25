package applecontainer

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sort"
	"strconv"
	"strings"

	"opensbx/internal/runtimeio"
	"opensbx/internal/sandbox"
)

func keys(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func networkPorts(info containerInfo) (map[string]string, error) {
	if info.Configuration.PublishedPorts == nil {
		return nil, errors.New("missing Apple published port configuration")
	}
	ports := make(map[string]string, len(info.Configuration.PublishedPorts))
	for _, p := range info.Configuration.PublishedPorts {
		if p.HostPort < 2 || p.HostPort > 65535 || p.ContainerPort < 2 || p.ContainerPort > 65535 || (p.Proto != "tcp" && p.Proto != "udp") || p.Count < 0 || p.Count > 1 {
			return nil, errors.New("unexpected Apple published port configuration")
		}
		key := strconv.Itoa(p.ContainerPort) + "/" + p.Proto
		if _, exists := ports[key]; exists {
			return nil, errors.New("duplicate Apple published port configuration")
		}
		ports[key] = strconv.Itoa(p.HostPort)
	}
	return ports, nil
}

func normalizePorts(ports []string) ([]string, error) {
	result := make([]string, 0, len(ports))
	seen := map[string]bool{}
	if len(ports) > 128 {
		return nil, errors.New("too many published ports (maximum 128)")
	}
	for _, p := range ports {
		parts := strings.Split(p, "/")
		if len(parts) > 2 {
			return nil, errors.New("invalid container port")
		}
		n, err := strconv.Atoi(parts[0])
		if err != nil || n < 2 || n > 65535 {
			return nil, fmt.Errorf("%w: Apple container ports must be between 2 and 65535", sandbox.ErrUnsupported)
		}
		proto := "tcp"
		if len(parts) == 2 {
			proto = parts[1]
		}
		if proto != "tcp" && proto != "udp" {
			return nil, errors.New("port protocol must be tcp or udp")
		}
		key := strconv.Itoa(n) + "/" + proto
		if !seen[key] {
			result = append(result, key)
			seen[key] = true
		}
	}
	return result, nil
}

// reservePorts holds loopback sockets while allocating the whole set. They must
// be closed before the runtime binds: this is NOT an atomic reservation across
// processes. Create/start failures are rolled back and retried with fresh ports.
func reservePorts(ports []string, config *net.ListenConfig) (map[string]string, func(), error) {
	closers := []interface{ Close() error }{}
	release := func() {
		for _, s := range closers {
			_ = s.Close()
		}
	}
	m := map[string]string{}
	for _, p := range ports {
		if strings.HasSuffix(p, "/udp") {
			s, err := config.ListenPacket(context.Background(), "udp4", "127.0.0.1:0")
			if err != nil {
				release()
				return nil, nil, err
			}
			closers = append(closers, s)
			m[p] = strconv.Itoa(s.LocalAddr().(*net.UDPAddr).Port)
		} else {
			s, err := config.Listen(context.Background(), "tcp4", "127.0.0.1:0")
			if err != nil {
				release()
				return nil, nil, err
			}
			closers = append(closers, s)
			m[p] = strconv.Itoa(s.Addr().(*net.TCPAddr).Port)
		}
	}
	return m, release, nil
}

func (c *Client) GetNetwork(ctx context.Context, id string) (runtimeio.SandboxNetwork, error) {
	unlock, lockErr := c.lifecycle.Lock(ctx, id)
	if lockErr != nil {
		return runtimeio.SandboxNetwork{}, lockErr
	}
	defer unlock()
	info, err := c.lookup(ctx, id)
	if err != nil {
		return runtimeio.SandboxNetwork{}, err
	}
	sb, err := c.owned(id)
	if err != nil {
		return runtimeio.SandboxNetwork{}, err
	}
	ports, err := networkPorts(info)
	if err != nil {
		return runtimeio.SandboxNetwork{}, err
	}
	return runtimeio.SandboxNetwork{MainPort: sb.Port, PortsMap: ports}, nil
}
