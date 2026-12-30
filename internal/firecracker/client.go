//go:build linux

// Package firecracker manages one jailed VMM per owned Linux sandbox.
package firecracker

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"time"

	"opensbx/internal/database"
	"opensbx/internal/firecracker/host"
	"opensbx/internal/firecracker/probe"
	"opensbx/internal/firecracker/rootfs"
	"opensbx/internal/guestprotocol"
	"opensbx/internal/runtimeio"
	"opensbx/internal/sandbox"
)

const kind = "firecracker"

var _ runtimeio.Engine = (*Client)(nil)
var _ runtimeio.NativeCache = (*Client)(nil)

type Client struct {
	repo               *database.Repository
	dir                string
	lifecycle          runtimeio.Lifecycle
	recovery           runtimeio.RecoveryQueue
	attempts, commands sync.Map
	telemetry          sync.Map // native ID -> *reserveChannel, under its lifecycle lock
	mu                 sync.Mutex
	timers             map[string]*time.Timer
	backend            machine
	clone              cloneFunc
	prepareReadOnly    func(context.Context, string, []sandbox.Mount) error
}

type cloneFunc func(context.Context, string, string, string, func(*os.File) error) (rootfs.Disk, error)

type machine interface {
	jail(string) string
	check(context.Context) (string, error)
	start(context.Context, *instance, *os.File, bool) error
	configure(context.Context, *instance, *os.File) error
	state(context.Context, string, string) (string, error)
	patch(context.Context, string, string) error
	remove(context.Context, string, string) error
}

func New(ctx context.Context, repo *database.Repository, dataDir string) (*Client, error) {
	return openClient(ctx, repo, dataDir, nativeVMM())
}

func openClient(ctx context.Context, repo *database.Repository, dataDir string, v vmm) (*Client, error) {
	if _, err := v.check(ctx); err != nil {
		return nil, err
	}
	if _, err := v.run(ctx, "check", host.Request{}, nil); err != nil {
		return nil, err
	}
	dir, err := filepath.Abs(filepath.Join(dataDir, "runtimes", kind))
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Join(dir, "instances"), 0700); err != nil {
		return nil, err
	}
	return newClient(repo, dir, v, rootfs.Clone), nil
}

func newClient(repo *database.Repository, dir string, backend machine, clone cloneFunc) *Client {
	return &Client{repo: repo.NativeView(), dir: dir, timers: make(map[string]*time.Timer), backend: backend, clone: clone, prepareReadOnly: rootfs.PrepareReadOnly}
}

func (c *Client) Ping(ctx context.Context) error {
	_, err := c.backend.check(ctx)
	return err
}

func (c *Client) Capabilities(ctx context.Context) (sandbox.Capabilities, error) {
	return sandbox.Capabilities{Runtime: kind, Version: probe.Version, Platform: sandbox.Platform{OS: "linux", Architecture: runtime.GOARCH},
		Volumes: sandbox.VolumeCapabilities{Enabled: true, Quota: true, Versions: true},
		Pause:   true, Snapshots: true, Workspace: true, Security: sandbox.SecurityCapabilities{NetworkNone: true, ReadOnly: true, BoundedTmp: true, DropAllCapabilities: true, NoNewPrivileges: true, PIDs: true}}, ctx.Err()
}

func (c *Client) Materialize(ctx context.Context, image sandbox.Image) (string, error) {
	return rootfs.Materialize(ctx, filepath.Join(c.dir, "rootfs"), image)
}

func randomID() string {
	var b [16]byte
	rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// Only the daemon reads metadata. It is outside the jail and never exported
// with the user's filesystem. The token also binds cleanup to the host helper.
type instance struct {
	Request              host.Request
	Guest                guestprotocol.Config
	Image, BootOperation string
	Ports                map[string]string
	Started, Finished    string
}

func (c *Client) path(id string) string { return filepath.Join(c.dir, "instances", id) }
func (c *Client) disk(id string) string { return filepath.Join(c.path(id), "rootfs.ext4") }

func (c *Client) save(m *instance) error {
	dir := c.path(m.Request.ID)
	tmp := filepath.Join(dir, ".metadata")
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0600)
	if err != nil {
		return err
	}
	if err = json.NewEncoder(f).Encode(m); err == nil {
		err = f.Sync()
	}
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	if err = os.Rename(tmp, filepath.Join(dir, "metadata.json")); err != nil {
		return err
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

func (c *Client) owned(id string) (*database.Sandbox, error) {
	if !host.ValidID(id) {
		return nil, sandbox.ErrNotFound
	}
	row, err := c.repo.FindByNativeID(id)
	if err != nil {
		return nil, err
	}
	if row == nil || row.RuntimeKind != kind || row.NativeID != id || !host.ValidID(row.AttemptToken) {
		return nil, sandbox.ErrNotFound
	}
	return row, nil
}

func (c *Client) load(row *database.Sandbox) (*instance, error) {
	if !host.ValidID(row.NativeID) || row.RuntimeKind != kind {
		return nil, sandbox.ErrNotFound
	}
	data, err := os.ReadFile(filepath.Join(c.path(row.NativeID), "metadata.json"))
	if err != nil {
		return nil, err
	}
	var m instance
	if err = json.Unmarshal(data, &m); err != nil {
		return nil, err
	}
	if m.Request.ID != row.NativeID || m.Request.Token != row.AttemptToken || row.Security == nil || m.Guest.Security != *row.Security ||
		m.Request.ReadOnly != row.Security.ReadOnly || m.Request.Network != (row.Security.Network == "default") || m.Image != row.NativeImage {
		return nil, fmt.Errorf("microVM ownership or configuration mismatch for %s", row.ID)
	}
	return &m, m.Request.Validate()
}

func (c *Client) guestSocket(ctx context.Context, id string) (string, error) {
	row, err := c.owned(id)
	if err != nil {
		return "", err
	}
	if err = runtimeio.RequireSession(ctx, c.repo, kind, id, &c.attempts); err != nil {
		return "", err
	}
	if _, err = c.load(row); err != nil {
		return "", err
	}
	state, err := c.backend.state(ctx, id, row.AttemptToken)
	if err != nil {
		return "", err
	}
	if state != "running" || row.ExpiresAt != nil && !time.Now().Before(*row.ExpiresAt) {
		return "", sandbox.ErrNotRunning
	}
	return c.backend.jail(id) + "/guest.sock", nil
}
