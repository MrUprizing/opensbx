//go:build linux

// Package fcnet provisions one private Linux network namespace per microVM.
// The caller must persist the ID before Create and stop the VM before Remove.
package fcnet

import (
	"context"
	"errors"
	"fmt"
	"net"
	"regexp"
	"strconv"
	"time"

	"opensbx/internal/sandbox"
)

type Config struct {
	TAP, Address, Gateway, DNS, Namespace, MAC string
	Ports                                      map[string]string
}

const (
	guest = "10.0.2.100"
	tap   = "fc0"
)

var validID = regexp.MustCompile(`^[0-9a-f]{32}$`)

// Create sets up default networking. Each namespace uses its own instance of
// slirp4netns, so guests can use identical addresses without host routes.
func Create(ctx context.Context, id string, uid int, ports []string) (Config, error) {
	return localNetwork().create(ctx, id, uid, ports)
}

func (n network) create(ctx context.Context, id string, uid int, ports []string) (Config, error) {
	if !validID.MatchString(id) || uid <= 0 || uint64(uid) >= 1<<32-1 {
		return Config{}, errors.New("invalid Firecracker network ID or jailer UID")
	}
	if len(ports) > 128 {
		return Config{}, errors.New("too many published ports (maximum 128)")
	}
	parsed, err := sandbox.ParsePorts(ports)
	if err != nil {
		return Config{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return Config{}, err
	}
	return n.provision(ctx, id, uid, parsed)
}

// Remove also handles interrupted creation. It never looks up a host PID.
func Remove(ctx context.Context, id string) error {
	return localNetwork().removeByID(ctx, id)
}

func (n network) removeByID(ctx context.Context, id string) error {
	if !validID.MatchString(id) {
		return errors.New("invalid Firecracker network ID")
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return err
	}
	return n.remove(ctx, id)
}

func config(id, ns string) Config {
	return Config{
		TAP: tap, Namespace: ns, Address: guest + "/24", Gateway: "10.0.2.2", DNS: "10.0.2.3",
		MAC:   fmt.Sprintf("02:%s:%s:%s:%s:%s", id[:2], id[2:4], id[4:6], id[6:8], id[8:10]),
		Ports: make(map[string]string),
	}
}

// slirp rejects host_port=0. Ask the kernel for an available loopback port,
// then let slirp perform the definitive bind. Retry only a rejected bind:
// communication errors leave the outcome unknown and require full rollback.
func publish(ctx context.Context, cfg Config, ports []sandbox.Port, bind func(context.Context, sandbox.Port) (int, error)) error {
	for _, p := range ports {
		if _, ok := cfg.Ports[p.String()]; ok {
			continue
		}
		for attempt := 0; ; attempt++ {
			n, err := bind(ctx, p)
			if errors.Is(err, errBind) && attempt < 7 {
				continue
			}
			if err != nil {
				return fmt.Errorf("publish %s: %w", p, err)
			}
			cfg.Ports[p.String()] = strconv.Itoa(n)
			break
		}
	}
	return nil
}

func (s *apiSocket) candidate(ctx context.Context, proto string) (int, error) {
	if proto == "udp" {
		c, err := s.listen.ListenPacket(ctx, "udp4", "127.0.0.1:0")
		if err != nil {
			return 0, err
		}
		return c.LocalAddr().(*net.UDPAddr).Port, c.Close()
	}
	l, err := s.listen.Listen(ctx, "tcp4", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	return l.Addr().(*net.TCPAddr).Port, l.Close()
}
