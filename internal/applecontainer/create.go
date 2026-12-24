package applecontainer

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"opensbx/internal/database"
	"opensbx/internal/runtimeio"
	"opensbx/internal/sandbox"
)

func validEnv(key, value string) bool {
	if key == "" || strings.ContainsRune(value, 0) {
		return false
	}
	for i, r := range key {
		if !(r == '_' || r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z' || i > 0 && r >= '0' && r <= '9') {
			return false
		}
	}
	return true
}
func envArgs(env []string) ([]string, error) {
	args := []string{}
	var budget inputBudget
	for _, s := range env {
		if err := budget.add(s); err != nil {
			return nil, err
		}
		key, value, ok := strings.Cut(s, "=")
		if !ok || !validEnv(key, value) {
			return nil, errors.New("environment entries must be explicit KEY=VALUE pairs")
		}
		args = append(args, "--env", key+"="+value)
	}
	return args, nil
}

func (c *Client) Create(ctx context.Context, req runtimeio.CreateSandboxRequest) (runtimeio.CreateSandboxResponse, error) {
	unlock, lockErr := c.lifecycle.BeginCreate(ctx)
	if lockErr != nil {
		return runtimeio.CreateSandboxResponse{}, lockErr
	}
	defer unlock()
	var result runtimeio.CreateSandboxResponse
	security, err := securityArgs(req.Security)
	if err != nil {
		return result, err
	}
	ports, err := normalizePorts(req.Ports)
	if err != nil {
		return result, err
	}
	env, err := envArgs(req.Env)
	if err != nil {
		return result, err
	}
	limits := req.Limits()
	mem, cpus := limits.Memory, limits.CPUs
	if mem < 1 || mem > 8192 {
		return result, errors.New("memory must be between 1 and 8192 MiB")
	}
	if math.IsNaN(cpus) || math.IsInf(cpus, 0) || cpus < 1 || cpus > 4 || math.Trunc(cpus) != cpus {
		return result, errors.New("runtime: Apple container requires whole CPUs between 1 and 4; fractional CPUs are unsupported")
	}
	if req.Timeout < 0 || int64(req.Timeout) > int64(math.MaxInt64/int64(time.Second)) {
		return result, errors.New("invalid sandbox timeout")
	}
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		// In 1.7.1, platform discovery precedes the download limit and can
		// contact a registry on a missing index. Require a readable local
		// workload index and variant on every attempt, including port retries.
		image, err := c.findImage(ctx, req.Image)
		if err != nil {
			return result, err
		}
		if _, err := nativeVariant(image); err != nil {
			return result, err
		}
		id, err := randomID("opensbx-")
		if err != nil {
			return result, err
		}
		unbind, err := c.lifecycle.Bind(ctx, id)
		if err != nil {
			return result, err
		}
		defer unbind()
		mapped, release, err := reservePorts(ports, &c.listenConfig)
		if err != nil {
			return result, err
		}
		// Both validated versions reject fallback pulls for the workload
		// and configured vminit when the download limit is zero.
		args := []string{"create", "--max-concurrent-downloads", "0", "--name", id, "--label", ownerLabel + "=" + id, "--cpus", strconv.Itoa(int(cpus)), "--memory", strconv.FormatInt(mem, 10) + "MiB", "--platform", "linux/arm64", "--entrypoint", "/bin/sh"}
		args = append(args, security...)
		args = append(args, env...)
		for _, p := range ports {
			args = append(args, "--publish", "127.0.0.1:"+mapped[p]+":"+p)
		}
		// Pin the already-local reference; do not pass unvalidated user flags.
		// Keep the shell as PID 1 so it can handle termination while waiting.
		// An exec'd sleep can ignore SIGTERM as init and exhaust the stop grace.
		// Give only the idle process a single output stream. Apple's stop and
		// exit monitor can otherwise time out waiting for both streams to close.
		// Each exec selects its own terminal mode independently.
		args = append(args, "--tty", image.Configuration.Name, "-c", `trap 'exit 0' TERM INT; sleep infinity & wait "$!"`)
		release()
		deadline := c.now().Add(req.TTL())
		op := database.Operation{ID: "container:" + id, RuntimeKind: "container", PublicID: sandbox.CreationID(ctx, id), NativeID: id, NativeName: id, Token: id, Kind: "create", Deadline: &deadline}
		op.PublicName = cmp.Or(req.Name, op.PublicID)
		if err := c.repo.BeginCreate(op); err != nil {
			return result, err
		}
		committed := false
		defer func() {
			if !committed {
				c.retryOperation(op)
			}
		}()
		_, createErr := c.run(ctx, nil, args...)
		if createErr == nil && req.Security.Constrained() {
			createErr = c.verifyCreation(ctx, id, req.Security)
		}
		if createErr == nil {
			_, createErr = c.run(ctx, nil, "start", id)
		}
		if createErr == nil && req.Security.Constrained() {
			createErr = c.verifyCreation(ctx, id, req.Security)
		}
		if createErr != nil {
			// Preserve a recovery record if rollback cannot complete. Only this
			// random, app-labelled resource can be touched by cleanup.
			row := database.Sandbox{ID: op.PublicID, NativeID: id, Name: op.PublicName, Image: sandbox.CreationImage(ctx, req.Image), Ports: database.JSONMap(mapped), RuntimeKind: "container", AttemptToken: id, ExpiresAt: &deadline}
			if len(ports) > 0 {
				row.Port = ports[0]
			}
			if err := c.rollback(id); err != nil {
				row.Warm, row.Ephemeral = req.Warm, req.Warm
				row.Security = &req.Security
				saveErr := c.repo.CreateOwnership(row)
				return result, errors.Join(createErr, err, saveErr)
			}
			if err := c.repo.DeleteOperation(op); err != nil {
				return result, errors.Join(createErr, err)
			}
			lastErr = createErr
			if ctx.Err() != nil {
				return result, ctx.Err()
			}
			if errors.Is(createErr, errOfflineImageUnavailable) || errors.Is(createErr, sandbox.ErrUnsupported) {
				return result, createErr
			}
			continue
		}
		row := database.Sandbox{ID: op.PublicID, NativeID: id, Name: op.PublicName, Tags: req.Tags, Image: sandbox.CreationImage(ctx, req.Image), Ports: database.JSONMap(mapped), RuntimeKind: "container", AttemptToken: id, ExpiresAt: &deadline}
		if len(ports) > 0 {
			row.Port = ports[0]
		}
		row.Security = &req.Security
		row.Warm, row.Ephemeral, row.ImageRef = req.Warm, req.Ephemeral, req.ImageRef
		if err := c.repo.CommitCreation(op, row, runtimeio.AwaitAdoption(ctx)); err != nil {
			rollbackErr := c.rollback(id)
			if rollbackErr == nil {
				return result, errors.Join(err, c.repo.DeleteOperation(op))
			}
			// No Provisioned handle reaches the service on this path. Retain this
			// exact creation's identity without overwriting a colliding owner row.
			cause := errors.Join(err, rollbackErr)
			row.ImageRoot = sandbox.CreationImage(ctx, "")
			row.NativeImage = image.Configuration.Name
			if ref, refErr := imageRef(image.Configuration.Name); refErr == nil {
				_, row.ImageManifest, _ = strings.Cut(ref, "@")
			}
			row.RecoveryError = cause.Error()
			return result, errors.Join(cause, c.repo.CreateOwnership(row))
		}
		if runtimeio.AwaitAdoption(ctx) {
			c.createAttempts.Store(id, op)
		}
		committed = true
		c.scheduleDeadline(id, deadline, deadline.Sub(c.now()))
		return runtimeio.CreateSandboxResponse{ID: id, Name: row.Name, Ports: ports}, nil
	}
	return result, fmt.Errorf("runtime: Apple container create/start failed after 3 attempts: %w", lastErr)
}

func (c *Client) rollback(id string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	// The random ID is generated by this Create attempt, never caller supplied.
	b, err := c.run(ctx, nil, "list", "--all", "--format", "json")
	if err != nil {
		return err
	}
	var all []containerInfo
	if err := json.Unmarshal(b, &all); err != nil {
		return err
	}
	for _, info := range all {
		if info.Configuration.ID == id {
			if info.Configuration.Labels[ownerLabel] != id {
				return errors.New("rollback ownership mismatch")
			}
			_, err = c.run(ctx, nil, "delete", "--force", id)
			return err
		}
	}
	return nil
}
