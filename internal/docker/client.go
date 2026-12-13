package docker

import (
	"context"
	"fmt"
	"net"
	"net/url"
	"path/filepath"
	"strings"
	"sync"

	"opensbx/internal/database"
	"opensbx/internal/runtimeio"
	"opensbx/internal/sandbox"

	"github.com/containerd/errdefs"
	moby "github.com/moby/moby/client"
)

// Client wraps the Docker SDK and exposes sandbox operations.
type Client struct {
	startup        sandbox.Capabilities // Pinned before recovery by NewWithIsolation.
	createAttempts sync.Map             // Native ID -> operation held until the service Adopt boundary.
	recovery       runtimeio.RecoveryQueue
	exports        verifiedExports
	cli            *moby.Client
	repo           *database.Repository
	lifecycle      runtimeio.Lifecycle
	names          sync.Map          // reserved until ownership is durable or rolled back
	timersMu       sync.Mutex        // protects timer replacement and cancellation
	timers         sync.Map          // map[containerID]*timerEntry
	commands       sync.Map          // map[cmdID]*runningCommand
	onCacheInvalid func(name string) // called when a sandbox's ports change or it is removed
}

var (
	once       sync.Once
	mobyClient *moby.Client
)

// New creates a Docker Client with the given repository.
// The underlying Docker connection is a singleton (created once),
// but each Client gets its own repository.
func New(repo *database.Repository) *Client {
	once.Do(func() {
		cli, err := moby.New(moby.FromEnv)
		if err != nil {
			panic(err)
		}
		if err := ValidateEndpoint(cli.DaemonHost()); err != nil {
			panic(err)
		}
		mobyClient = cli
	})
	return &Client{cli: mobyClient, repo: repo.NativeView()}
}

// NewWithIsolation resolves Docker's default before any recovery or guest work.
func NewWithIsolation(ctx context.Context, repo *database.Repository, requested string) (*Client, error) {
	c := New(repo)
	if err := c.configureIsolation(ctx, requested); err != nil {
		return nil, err
	}
	return c, nil
}

func (c *Client) configureIsolation(ctx context.Context, requested string) error {
	caps, err := c.probeCapabilities(ctx, requested)
	if err != nil {
		return err
	}
	// Use one Docker info response for enforcement and the public snapshot.
	c.startup = caps
	return nil
}

func (c *Client) isolation() string {
	if c.startup.Isolation == "" {
		return "default"
	}
	return c.startup.Isolation
}

func ValidateEndpoint(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return err
	}
	switch u.Scheme {
	case "unix":
		if u.Host == "" && filepath.IsAbs(u.Path) {
			return nil
		}
	case "npipe":
		if u.Host == "" && strings.HasPrefix(u.Path, "//./pipe/") {
			return nil
		}
	case "tcp", "http", "https":
		host := u.Hostname()
		ip := net.ParseIP(host)
		if u.User == nil && (host == "localhost" || ip != nil && ip.IsLoopback()) && u.Port() != "" && u.Path == "" {
			return nil
		}
	}
	return fmt.Errorf("runtime: Docker endpoint %q is not a local socket or loopback endpoint", raw)
}

// Ping checks connectivity with the Docker daemon.
func (c *Client) Ping(ctx context.Context) error {
	_, err := c.cli.Ping(ctx, moby.PingOptions{})
	return err
}

func (c *Client) Capabilities(ctx context.Context) (sandbox.Capabilities, error) {
	if c.startup.Runtime != "" {
		return c.startup, nil
	}
	return c.probeCapabilities(ctx, c.isolation())
}

func (c *Client) probeCapabilities(ctx context.Context, requested string) (sandbox.Capabilities, error) {
	info, err := c.cli.Info(ctx, moby.InfoOptions{})
	if err != nil {
		return sandbox.Capabilities{}, err
	}
	if requested != "gvisor" && requested != "default" {
		return sandbox.Capabilities{}, fmt.Errorf("%w: unknown Docker isolation %q", sandbox.ErrUnsupported, requested)
	}
	isolation := requested
	security := securityCapabilities(info.Info)
	if requested == "gvisor" || info.Info.DefaultRuntime == "runsc" {
		if _, ok := info.Info.Runtimes["runsc"]; !ok {
			return sandbox.Capabilities{}, fmt.Errorf("%w: gVisor requires Docker to register the runsc runtime", sandbox.ErrUnsupported)
		}
		isolation = "gvisor"
		// Docker's backing filesystem does not establish a size bound
		// for the separate writable overlay managed by runsc.
		security.Storage = false
	}
	arch := info.Info.Architecture
	switch arch {
	case "aarch64":
		arch = "arm64"
	case "x86_64":
		arch = "amd64"
	}
	runc := isolation == "default" && (info.Info.DefaultRuntime == "runc" || info.Info.DefaultRuntime == "io.containerd.runc.v2")
	return sandbox.Capabilities{
		Runtime: "docker", Isolation: isolation, Version: info.Info.ServerVersion + "/docker-archive-v2",
		Platform: sandbox.Platform{OS: info.Info.OSType, Architecture: arch},
		Pause:    true, FractionalCPU: true, Security: security,
		Snapshots:   runc,
		ElasticWarm: runc && info.Info.MemoryLimit && info.Info.SwapLimit && info.Info.CPUCfsQuota && info.Info.CPUCfsPeriod,
	}, nil
}

// wrapNotFound converts Docker "not found" errors to ErrNotFound.
func wrapNotFound(err error) error {
	if err == nil {
		return nil
	}
	if errdefs.IsNotFound(err) {
		return sandbox.ErrNotFound
	}
	return err
}
