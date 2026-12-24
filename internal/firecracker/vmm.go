//go:build linux

package firecracker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"opensbx/internal/firecracker/fcnet"
	"opensbx/internal/firecracker/host"
	"opensbx/internal/firecracker/probe"
)

// Keep the host helper and its jail layout together: the control and guest
// sockets must resolve inside the same jail as the ownership marker.
type vmm struct {
	probeHost func(context.Context) (string, error)
	run       func(context.Context, string, host.Request, *os.File) (fcnet.Config, error)
	grantDisk func(context.Context, host.Request, *os.File) error
	jailPath  func(string) string
}

func nativeVMM() vmm {
	return vmm{probeHost: probe.Check, run: host.Run, grantDisk: host.GrantDisk, jailPath: host.Jail}
}

func (v vmm) check(ctx context.Context) (string, error) { return v.probeHost(ctx) }
func (v vmm) jail(id string) string                     { return v.jailPath(id) }

func (v vmm) start(ctx context.Context, m *instance, disk *os.File, preparing bool) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	action := "launch"
	if preparing {
		action = "prepare"
	}
	network, err := v.run(ctx, action, m.Request, disk)
	if err != nil {
		return err
	}
	m.Ports = network.Ports
	m.Guest.Address, m.Guest.Gateway, m.Guest.DNS = network.Address, network.Gateway, network.DNS
	return nil
}

func (v vmm) configure(ctx context.Context, m *instance, newDisk *os.File) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if newDisk != nil {
		if err := v.grantDisk(ctx, m.Request, newDisk); err != nil {
			return err
		}
	}
	if err := configureGuest(ctx, v.jail(m.Request.ID), m.Guest, newDisk != nil); err != nil {
		return fmt.Errorf("guest initialization: %w", err)
	}
	return nil
}

// Never replay a lost mutation response, including drive replacement.
func api(ctx context.Context, socket, method, path, body string, dst any) error {
	transport := &http.Transport{DisableKeepAlives: true, DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", socket)
	}}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, "http://localhost"+path, strings.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := transport.RoundTrip(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusNoContent {
		return fmt.Errorf("firecracker %s %s: HTTP %d", method, path, resp.StatusCode)
	}
	if dst == nil {
		return nil
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 8192)).Decode(dst)
}

func (v vmm) state(ctx context.Context, id, token string) (string, error) {
	jail := v.jail(id)
	dir := filepath.Dir(jail)
	marker, err := os.ReadFile(dir + "/owner")
	if errors.Is(err, os.ErrNotExist) {
		if _, statErr := os.Lstat(dir); errors.Is(statErr, os.ErrNotExist) {
			return "stopped", nil
		}
	}
	if err != nil || string(marker) != host.Marker(os.Geteuid(), id, token) {
		return "", errors.New("cannot verify Firecracker jail ownership")
	}
	var info struct{ ID, State string }
	err = api(ctx, jail+"/api.sock", "GET", "/", "", &info)
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ECONNREFUSED) {
		return "stopped", nil
	}
	if err != nil {
		return "", err
	}
	if info.ID != id || (info.State != "Running" && info.State != "Paused") {
		return "", errors.New("unexpected Firecracker instance identity or state")
	}
	return strings.ToLower(info.State), nil
}

func (v vmm) patch(ctx context.Context, id, state string) error {
	return api(ctx, v.jail(id)+"/api.sock", "PATCH", "/vm", `{"state":"`+state+`"}`, nil)
}

func (v vmm) remove(ctx context.Context, id, token string) error {
	// Let Linux flush its disk before the host reclaims the jail. If a guest
	// is wedged, its private cgroup is still torn down by the privileged helper.
	grace, cancel := context.WithTimeout(ctx, 750*time.Millisecond)
	defer cancel()
	state, _ := v.state(grace, id, token)
	if state == "paused" && v.patch(grace, id, "Resumed") == nil {
		state = "running"
	}
	if state == "running" {
		_ = shutdownGuest(grace, v.jail(id)+"/guest.sock")
		v.waitForStop(grace, id, token)
	}
	_, err := v.run(ctx, "remove", host.Request{ID: id, Token: token}, nil)
	return err
}

func (v vmm) waitForStop(grace context.Context, id, token string) {
	// The API socket can accept a connection during reboot and never reply.
	// Give the VMM one poll interval to exit, then bound each read so a
	// stalled connection cannot consume the entire shutdown grace period.
	for {
		select {
		case <-grace.Done():
			return
		case <-time.After(10 * time.Millisecond):
		}
		probe, cancel := context.WithTimeout(grace, 50*time.Millisecond)
		state, err := v.state(probe, id, token)
		cancel()
		if state == "stopped" || (err != nil && !errors.Is(err, context.DeadlineExceeded)) {
			return
		}
	}
}
