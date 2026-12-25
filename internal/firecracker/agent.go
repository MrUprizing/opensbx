//go:build linux

package firecracker

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"time"

	gp "opensbx/internal/guestprotocol"
	"opensbx/internal/sandbox"
)

type guestConn struct {
	net.Conn
	stop func() bool
}

func (g *guestConn) Close() error {
	g.stop()
	return g.Conn.Close()
}

// Firecracker's Unix backend accepts CONNECT before the guest is listening.
// An OK line establishes the vsock stream; never replay an RPC after that.
func connectGuest(ctx context.Context, socket string) (*guestConn, error) {
	conn, err := (&net.Dialer{Timeout: time.Second}).DialContext(ctx, "unix", socket)
	if err != nil {
		return nil, err
	}
	g := &guestConn{Conn: conn, stop: context.AfterFunc(ctx, func() { _ = conn.Close() })}
	if err = g.SetDeadline(time.Now().Add(time.Second)); err == nil {
		_, err = fmt.Fprintf(g, "CONNECT %d\n", gp.Port)
	}
	if err == nil {
		// The guest sends nothing until it receives a request.
		var line []byte
		line, err = bufio.NewReaderSize(g, 64).ReadSlice('\n')
		if err == nil {
			port, ok := strings.CutPrefix(string(line[:len(line)-1]), "OK ")
			if _, parseErr := strconv.ParseUint(port, 10, 32); !ok || parseErr != nil {
				err = errors.New("invalid Firecracker vsock acknowledgement")
			}
		}
	}
	if err != nil {
		_ = g.Close()
		return nil, err
	}
	_ = g.SetDeadline(time.Now().Add(15 * time.Second))
	return g, nil
}

func configureGuest(ctx context.Context, jail string, config gp.Config, attach bool) error {
	// Keep the initramfs contract offline. Only the host needs the rules.
	if config.Security.Network == "allowlist" {
		config.Security.Network = "none"
		config.Security.Egress = sandbox.RuleSet{}
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	// The transport can reject CONNECT just before PID 1 starts listening.
	// Retry promptly during normal boot, then back off for slow guests.
	delay := 2 * time.Millisecond
	for {
		g, err := connectGuest(ctx, jail+"/guest.sock")
		if err == nil {
			defer g.Close()
			// PID 1 is listening but cannot mount or access the root drive
			// before configure. Only now switch from the empty placeholder.
			if attach {
				if err := api(ctx, jail+"/api.sock", "PATCH", "/drives/rootfs", `{"drive_id":"rootfs","path_on_host":"/disk"}`, nil); err != nil {
					return fmt.Errorf("attach verified rootfs: %w", err)
				}
			}
			_, err = g.call(gp.Frame{Kind: "configure", Config: &config}, "ok")
			return err
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("waiting for guest: %w (%v)", ctx.Err(), err)
		case <-time.After(delay):
			delay = min(2*delay, 40*time.Millisecond)
		}
	}
}

func shutdownGuest(ctx context.Context, socket string) error {
	g, err := connectGuest(ctx, socket)
	if err != nil {
		return err
	}
	defer g.Close()
	_, err = g.call(gp.Frame{Kind: "shutdown"}, "ok")
	return err
}

// The caller holds lifecycle admission and the sandbox lock until registration
// is complete. The connected socket pins this boot across subsequent I/O.
func (c *Client) dialGuestLocked(ctx context.Context, id string) (*guestConn, error) {
	socket, err := c.guestSocket(ctx, id)
	if err != nil {
		return nil, err
	}
	return connectGuest(ctx, socket)
}

func (c *Client) dialGuest(ctx context.Context, id string) (*guestConn, error) {
	unlock, err := c.lifecycle.Lock(ctx, id)
	if err != nil {
		return nil, err
	}
	defer unlock()
	return c.dialGuestLocked(ctx, id)
}

func (g *guestConn) call(req gp.Frame, kind string) (gp.Frame, error) {
	if err := gp.Write(g, req); err != nil {
		return gp.Frame{}, err
	}
	return receive(g, kind)
}

func receive(r io.Reader, kind string) (gp.Frame, error) {
	f, err := gp.Read(r)
	if err != nil {
		return gp.Frame{}, err
	}
	return f, f.Expect(kind)
}
