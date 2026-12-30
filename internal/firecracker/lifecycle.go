//go:build linux

package firecracker

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/unix"
	"opensbx/internal/database"
	"opensbx/internal/firecracker/host"
	"opensbx/internal/runtimeio"
	"opensbx/internal/sandbox"
)

func (c *Client) Create(ctx context.Context, req runtimeio.CreateSandboxRequest) (result runtimeio.CreateSandboxResponse, err error) {
	if err := req.ValidateIdentity(); err != nil {
		return result, err
	}
	if req.Warm && len(req.Mounts) != 0 || len(req.Mounts) > sandbox.MaxMounts {
		return result, sandbox.ErrInvalidInput
	}
	leave, err := c.lifecycle.BeginCreate(ctx)
	if err != nil {
		return result, err
	}
	defer leave()
	limits := req.Limits()
	if math.Trunc(limits.CPUs) != limits.CPUs || req.Timeout < 0 || int64(req.Timeout) > math.MaxInt64/int64(time.Second) {
		return result, sandbox.ErrInvalidInput
	}
	if req.Security.StorageMiB != 0 || (req.Security.Network != "default" && req.Security.Network != "none") {
		return result, sandbox.ErrUnsupported
	}
	for _, entry := range req.Env {
		key, _, ok := strings.Cut(entry, "=")
		if !ok || key == "" || strings.ContainsRune(entry, 0) {
			return result, fmt.Errorf("%w: expected KEY=VALUE", sandbox.ErrInvalidInput)
		}
	}
	id := randomID()
	r := host.Request{ID: id, Token: randomID(), CPUs: int(limits.CPUs), Memory: limits.Memory, ReadOnly: req.Security.ReadOnly, Network: req.Security.Network == "default", Ports: req.Ports}
	if err := r.Validate(); err != nil {
		return result, fmt.Errorf("%w: %v", sandbox.ErrInvalidInput, err)
	}
	unlock, err := c.lifecycle.Bind(ctx, id)
	if err != nil {
		return result, err
	}
	defer unlock()
	deadline := time.Now().Add(req.TTL())
	op := database.Operation{RuntimeKind: kind, ID: kind + ":" + id, PublicID: req.PublicID, NativeID: id, Token: r.Token, Kind: "create", Deadline: &deadline}
	op.PublicName = cmp.Or(req.Name, op.PublicID)
	if err = c.repo.BeginCreate(op, req.Mounts...); err != nil {
		return result, err
	}
	if err = os.Mkdir(c.path(id), 0700); err != nil {
		return result, errors.Join(err, c.repo.ClearOperation(op))
	}
	defer func() {
		if err == nil {
			return
		}
		cleanup, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if rollback := c.reconcile(cleanup, op); rollback != nil {
			c.retry(op)
			err = errors.Join(err, rollback)
		}
	}()
	m := &instance{Request: r, Image: req.Image, BootOperation: op.ID}
	m.Guest.Security = req.Security
	disk, err := c.clone(ctx, filepath.Join(c.dir, "rootfs"), req.Image, c.disk(id), func(staged *os.File) error {
		return c.launch(ctx, op.PublicID, m, staged, true)
	})
	if err != nil {
		return result, err
	}
	defer disk.File.Close()
	m.Guest.Env = append(disk.Config.Env, req.Env...)
	m.Guest.WorkingDir, m.Guest.User = disk.Config.WorkingDir, disk.Config.User
	if r.ReadOnly && len(m.Guest.Mounts) != 0 {
		if err = c.prepareReadOnly(ctx, c.disk(id), m.Guest.Mounts); err != nil {
			return result, err
		}
	}
	if err = c.finishBoot(ctx, m, disk.File); err != nil {
		return result, err
	}
	row := database.Sandbox{ID: op.PublicID, Name: op.PublicName, Tags: req.Tags, NativeID: id, AttemptToken: r.Token, RuntimeKind: kind,
		NativeImage: req.Image, ImageRoot: req.ImageRoot, ImageRef: req.ImageRef, Ports: m.Ports,
		ExpiresAt: &deadline, Security: &req.Security, Ephemeral: req.Ephemeral, Warm: req.Warm}
	if len(req.Ports) > 0 {
		row.Port = req.Ports[0]
	}
	if err = c.repo.CommitCreation(op, row); err != nil {
		return result, err
	}
	c.attempts.Store(id, op)
	c.schedule(id, deadline, time.Until(deadline))
	return runtimeio.CreateSandboxResponse{ID: id, Name: row.Name, Ports: req.Ports}, nil
}

func (c *Client) finishBoot(ctx context.Context, m *instance, newDisk *os.File) error {
	id := m.Request.ID
	if err := c.backend.configure(ctx, m, newDisk); err != nil {
		return err
	}
	state, err := c.backend.state(ctx, id, m.Request.Token)
	if err != nil {
		return err
	}
	if state != "running" {
		return sandbox.ErrNotRunning
	}
	m.Started, m.Finished = time.Now().UTC().Format(time.RFC3339Nano), ""
	return c.save(m)
}

func (c *Client) AdoptCreation(ctx context.Context, row database.Sandbox) error {
	id := row.NativeID
	unlock, err := c.lifecycle.Lock(ctx, id)
	if err != nil {
		return err
	}
	defer unlock()
	if err = c.repo.WithContext(ctx).UpdateProvenance(row, true); err == nil {
		c.attempts.Delete(id)
	}
	return err
}

func (c *Client) CreationFailed(id string) {
	if op, ok := c.attempts.Load(id); ok {
		c.retry(op.(database.Operation))
	}
}

func (c *Client) DiscardCreated(ctx context.Context, id string) error {
	err := c.Remove(ctx, id)
	if err != nil {
		c.CreationFailed(id)
	}
	return err
}

func (c *Client) Start(ctx context.Context, id string) (runtimeio.RestartResponse, error) {
	return c.start(ctx, id, "start")
}
func (c *Client) Restart(ctx context.Context, id string) (runtimeio.RestartResponse, error) {
	return c.start(ctx, id, "restart")
}

func (c *Client) start(ctx context.Context, id, action string) (result runtimeio.RestartResponse, err error) {
	unlock, err := c.lifecycle.Lock(ctx, id)
	if err != nil {
		return result, err
	}
	defer unlock()
	row, err := c.owned(id)
	if err != nil {
		return result, err
	}
	m, err := c.load(row)
	if err != nil {
		return result, err
	}
	state, err := c.backend.state(ctx, id, row.AttemptToken)
	if err != nil {
		return result, err
	}
	if action == "start" && state != "stopped" {
		return result, sandbox.ErrAlreadyRunning
	}
	deadline := time.Now().Add(runtimeio.DefaultTTL)
	op, err := c.repo.BeginOperation(kind, id, action, &deadline)
	if err != nil {
		return result, err
	}
	defer func() {
		if err != nil {
			c.retry(*op)
		}
	}()
	if action == "restart" && state == "running" {
		runtimeio.SampleFinal(ctx, c.repo, op, c.usage)
	}
	// Tear down a stale jail even if the VMM crashed without an API socket.
	if err = c.removeNative(ctx, *op); err != nil {
		return result, err
	}
	m.BootOperation = op.ID
	disk, err := os.OpenFile(c.disk(id), os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return result, err
	}
	defer disk.Close()
	if err = c.launch(ctx, row.ID, m, disk, false); err != nil {
		return result, err
	}
	if err = c.finishBoot(ctx, m, nil); err != nil {
		return result, err
	}
	if err = c.repo.CompleteOperation(*op, m.Ports, &deadline); err != nil {
		return result, err
	}
	c.schedule(id, deadline, time.Until(deadline))
	return runtimeio.RestartResponse{Status: action + "ed", Ports: m.Request.Ports, ExpiresAt: &deadline}, nil
}

func (c *Client) Stop(ctx context.Context, id string) error {
	unlock, err := c.lifecycle.Lock(ctx, id)
	if err != nil {
		return err
	}
	defer unlock()
	return c.stopLocked(ctx, id, "stop")
}

func (c *Client) stopLocked(ctx context.Context, id, trigger string) error {
	row, err := c.owned(id)
	if err != nil {
		return err
	}
	var state string
	if trigger == "stop" {
		state, err = c.backend.state(ctx, id, row.AttemptToken)
		if err != nil {
			return err
		}
	}
	op, err := c.repo.BeginStop(kind, id, trigger)
	if err != nil {
		return err
	}
	if err = c.reconcileOrRetry(ctx, *op); err != nil {
		return err
	}
	if state == "stopped" {
		return sandbox.ErrAlreadyStopped
	}
	return nil
}

func (c *Client) Remove(ctx context.Context, id string) error {
	unlock, err := c.lifecycle.Lock(ctx, id)
	if err != nil {
		return err
	}
	defer unlock()
	return c.finish(ctx, id, "delete")
}

func (c *Client) finish(ctx context.Context, id, action string) error {
	if _, err := c.owned(id); err != nil {
		return err
	}
	op, err := c.repo.BeginOperation(kind, id, action, nil)
	if err != nil {
		return err
	}
	return c.reconcileOrRetry(ctx, *op)
}

func (c *Client) reconcileOrRetry(ctx context.Context, op database.Operation) error {
	err := c.reconcile(ctx, op)
	if err != nil {
		c.retry(op)
	}
	return err
}

func (c *Client) Pause(ctx context.Context, id string) error  { return c.pause(ctx, id, true) }
func (c *Client) Resume(ctx context.Context, id string) error { return c.pause(ctx, id, false) }
func (c *Client) pause(ctx context.Context, id string, pause bool) error {
	unlock, err := c.lifecycle.Lock(ctx, id)
	if err != nil {
		return err
	}
	defer unlock()
	row, err := c.owned(id)
	if err != nil {
		return err
	}
	if _, err = c.load(row); err != nil {
		return err
	}
	if err = c.repo.RequireIdle(kind, id); err != nil {
		return err
	}
	state, err := c.backend.state(ctx, id, row.AttemptToken)
	if err != nil {
		return err
	}
	if state == "stopped" {
		return sandbox.ErrNotRunning
	}
	if pause && state == "paused" {
		return sandbox.ErrAlreadyPaused
	}
	if !pause && state != "paused" {
		return sandbox.ErrNotPaused
	}
	target := "Resumed"
	if pause {
		target = "Paused"
	}
	return c.backend.patch(ctx, id, target)
}

func (c *Client) RenewExpiration(ctx context.Context, id string, timeout int) error {
	unlock, err := c.lifecycle.Lock(ctx, id)
	if err != nil {
		return err
	}
	defer unlock()
	if timeout <= 0 || int64(timeout) > math.MaxInt64/int64(time.Second) {
		return sandbox.ErrInvalidInput
	}
	row, err := c.owned(id)
	if err != nil {
		return err
	}
	if err := c.repo.RequireIdle(kind, id); err != nil {
		return err
	}
	state, err := c.backend.state(ctx, id, row.AttemptToken)
	if err != nil {
		return err
	}
	if state != "running" && state != "paused" {
		return sandbox.ErrNotRunning
	}
	deadline := time.Now().Add(time.Duration(timeout) * time.Second)
	if err = c.repo.SetDeadline(id, kind, &deadline); err != nil {
		return err
	}
	c.schedule(id, deadline, time.Until(deadline))
	return nil
}
