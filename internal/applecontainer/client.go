package applecontainer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"sync"
	"time"

	"opensbx/internal/database"
	"opensbx/internal/runtimeio"
)

const ownerLabel = "io.opensbx.managed"

type expiration struct {
	timer *time.Timer
	at    time.Time
}

type Client struct {
	createAttempts  sync.Map
	recovery        runtimeio.RecoveryQueue
	runner          Runner
	repo            *database.Repository
	now             func() time.Time
	openPipe        func() (*os.File, *os.File, error)
	listenConfig    net.ListenConfig
	lifecycle       runtimeio.Lifecycle
	mu              sync.Mutex // Guards maps and invalidator, never held during native IO.
	pendingCommands map[string]*commandRegistration
	timers          map[string]*expiration
	finished        map[string]string
	commands        map[string]*runningCommand
	invalidate      func(string)
}

// New accepts an injectable runner and clock. Call Ping before opening listeners.
func New(repo *database.Repository, runner Runner, now func() time.Time) *Client {
	if now == nil {
		now = time.Now
	}
	return &Client{
		repo: repo.NativeView(), runner: runner, now: now, openPipe: os.Pipe,
		timers: make(map[string]*expiration), finished: make(map[string]string), commands: make(map[string]*runningCommand),
	}
}
func (c *Client) SetCacheInvalidator(fn func(string)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.invalidate = fn
}
func (c *Client) changed(id string) {
	c.mu.Lock()
	invalidate := c.invalidate
	c.mu.Unlock()
	if invalidate != nil {
		invalidate(id)
	}
}

func (c *Client) Ping(ctx context.Context) error {
	_, err := c.runtimeVersion(ctx)
	return err
}

func (c *Client) runtimeVersion(ctx context.Context) (string, error) {
	b, err := c.run(ctx, nil, "system", "status", "--format", "json")
	if err != nil {
		return "", fmt.Errorf("runtime: Apple Container service is unavailable. Start it with `container system start`; install the CLI from https://github.com/apple/container/releases if needed: %w", err)
	}
	return ValidateStatus(b)
}

// ValidateStatus shares the exact CLI/service compatibility gate with doctor.
// Never include arbitrary CLI output in user-facing diagnostics.
func ValidateStatus(b []byte) (string, error) {
	var status struct {
		Status string
		Client struct{ Version string }
		Server struct{ Version string }
	}
	if err := json.Unmarshal(b, &status); err != nil {
		return "", errors.New("invalid Apple container health JSON")
	}
	if status.Status != "running" {
		return "", errors.New("runtime: Apple Container service is not running; start it with `container system start`")
	}
	// CLI JSON is not a stable API. Fail closed on unvalidated schema versions.
	version := status.Client.Version
	if version != status.Server.Version || (version != "1.7.1" && version != "1.4.1") {
		return "", errors.New("runtime: Apple Container CLI and service must match at version 1.7.1 or 1.4.1. Install the matching signed release from https://github.com/apple/container/releases, then run `container system start`")
	}
	return version, nil
}
