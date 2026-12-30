package docker

import (
	"context"
	"errors"
	"fmt"
	"time"

	"opensbx/internal/database"
	"opensbx/internal/runtimeio"
	"opensbx/internal/sandbox"

	"github.com/containerd/errdefs"
	"github.com/moby/moby/api/types/container"
	moby "github.com/moby/moby/client"
)

func matchesLimits(h *container.HostConfig, limits sandbox.DockerLimits) bool {
	return h != nil && h.Memory == limits.MemoryBytes && h.NanoCPUs == limits.NanoCPUs
}

// Create creates and starts a sandbox. Docker assigns host ports automatically.
// Applies optional resource limits and schedules auto-stop with a default TTL of 15 minutes.
// Returns ErrImageNotFound if the image does not exist locally.
func (c *Client) Create(ctx context.Context, req runtimeio.CreateSandboxRequest) (response runtimeio.CreateSandboxResponse, createErr error) {
	if err := req.ValidateIdentity(); err != nil {
		return response, err
	}
	leave, err := c.lifecycle.BeginCreate(ctx)
	if err != nil {
		return response, err
	}
	defer leave()
	requested := req.Limits()
	limits, err := (sandbox.ResourceLimits{MemoryMB: requested.Memory, CPUs: requested.CPUs}).DockerLimits()
	if err != nil {
		return response, err
	}
	// Verify image exists locally
	image, err := c.cli.ImageInspect(ctx, req.Image)
	if errdefs.IsNotFound(err) {
		return response, sandbox.ErrImageNotFound
	}
	if err != nil {
		return response, err
	}
	if len(req.Mounts) > 0 {
		if req.Warm || image.ID == "" || image.Config == nil || len(image.Config.Volumes) != 0 {
			return response, fmt.Errorf("%w: managed mounts require a non-reserve image without declared volumes", sandbox.ErrUnsupported)
		}
		req.Image = image.ID
	}

	ports := normalizePorts(req.Ports)
	mainPort := ""
	if len(ports) > 0 {
		mainPort = ports[0]
	}

	cfg := &container.Config{
		Image:        req.Image,
		Env:          req.Env,
		Cmd:          []string{"sleep", "infinity"},
		ExposedPorts: buildExposedPorts(ports),
	}

	hostCfg := &container.HostConfig{
		PortBindings: buildPortBindings(ports),
		Resources:    container.Resources{Memory: limits.MemoryBytes, NanoCPUs: limits.NanoCPUs},
	}
	isolation := c.isolation()
	if isolation == "gvisor" {
		hostCfg.Runtime = "runsc"
	} else if req.Security.PIDs == 0 {
		// Forward termination to the image entrypoint instead of leaving
		// sleep as PID 1. Don't consume a slot from a requested PID budget.
		hostCfg.Init = new(true)
	}

	applySecurity(hostCfg, req.Security)

	token := generateCmdID()
	// A prechosen exact name and unpredictable label survive a lost create response.
	nativeName := "opensbx-" + token
	cfg.Labels = map[string]string{ownerLabel: token}
	deadline := time.Now().Add(req.TTL())
	op := database.Operation{ID: "docker:" + token, RuntimeKind: "docker", PublicID: req.PublicID, NativeName: nativeName, Token: token, Kind: "create", Deadline: &deadline}
	// The intent reserves the public name until adoption or confirmed cleanup.
	// Only generated names may be retried on collision.
	repo := c.repo.WithContext(ctx)
	name := req.Name
	if name == "" {
		name = generateUniqueName(func(candidate string) bool {
			op.PublicName = candidate
			err = repo.BeginCreate(op, req.Mounts...)
			if len(req.Mounts) > 0 && errors.Is(err, sandbox.ErrConflict) {
				// Renaming cannot resolve an occupied writer or a pinned copy.
				owner, lookupErr := repo.NamedOwner(op.RuntimeKind, candidate)
				return owner != nil || errors.Is(lookupErr, sandbox.ErrConflict)
			}
			return errors.Is(err, sandbox.ErrConflict)
		})
	} else {
		op.PublicName = name
		err = repo.BeginCreate(op, req.Mounts...)
	}
	if err != nil {
		return response, err
	}
	hostCfg.Mounts, err = c.prepareMounts(ctx, req.Mounts, req.Security)
	if err != nil {
		// No native mutation was attempted. Release the reservation immediately.
		cleanupErr := c.repo.DeleteOperation(op)
		if cleanupErr != nil {
			c.retryOperation(op)
		}
		return response, errors.Join(err, cleanupErr)
	}
	committed := false
	defer func() {
		if !committed {
			c.retryOperation(op)
		}
	}()

	result, err := c.cli.ContainerCreate(ctx, moby.ContainerCreateOptions{
		Config:     cfg,
		HostConfig: hostCfg,
		Name:       nativeName,
	})
	if err != nil {
		return runtimeio.CreateSandboxResponse{}, fmt.Errorf("create intent %s retained for recovery: %w", op.ID, err)
	}
	if result.ID == "" {
		return response, fmt.Errorf("create intent %s retained for recovery: Docker returned no container ID", op.ID)
	}
	owner := database.Sandbox{
		ID: op.PublicID, NativeID: result.ID, Name: name, RuntimeKind: "docker", AttemptToken: token,
		Isolation: isolation, Security: &req.Security, ImageRef: req.ImageRef, ImageRoot: req.ImageRoot,
		Warm: req.Warm, Ephemeral: req.Ephemeral, Tags: req.Tags, Port: mainPort, ExpiresAt: &deadline,
	}
	unlock, err := c.lifecycle.Bind(ctx, result.ID)
	if err == nil {
		defer unlock()
	}
	defer func() {
		if committed {
			return
		}
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		createErr = errors.Join(createErr, c.rollbackCreation(cleanupCtx, op, owner))
	}()
	if err != nil {
		return response, err
	}
	if err := c.repo.BindCreation(&op, result.ID); err != nil {
		return response, err
	}
	if (req.Security.Constrained() || isolation == "gvisor" || len(req.Mounts) > 0) && len(result.Warnings) != 0 {
		return response, fmt.Errorf("%w: Docker returned a warning for a constrained sandbox", sandbox.ErrUnsupported)
	}
	created, err := c.cli.ContainerInspect(ctx, result.ID, moby.ContainerInspectOptions{})
	if err != nil {
		return response, err
	}
	if err := c.verifyOwnerSecurity(ctx, &owner, created.Container); err != nil {
		return response, err
	}

	if _, err := c.cli.ContainerStart(ctx, result.ID, moby.ContainerStartOptions{}); err != nil {
		return runtimeio.CreateSandboxResponse{}, err
	}

	// Verify the running configuration before publishing ownership.
	info, err := c.cli.ContainerInspect(ctx, result.ID, moby.ContainerInspectOptions{})
	if err != nil {
		return runtimeio.CreateSandboxResponse{}, err
	}

	if err := c.verifyOwnerSecurity(ctx, &owner, info.Container); err != nil {
		return response, err
	}
	if err := verifyRunning(info.Container); err != nil {
		return response, err
	}
	if !matchesLimits(info.Container.HostConfig, limits) {
		return response, fmt.Errorf("%w: Docker did not confirm the requested CPU and memory limits", sandbox.ErrUnsupported)
	}
	assignedPorts := extractPorts(info.Container.NetworkSettings.Ports)

	// A successful create must have durable ownership metadata.
	owner.Ports = database.JSONMap(assignedPorts)
	if err := c.repo.CommitCreation(op, owner); err != nil {
		return runtimeio.CreateSandboxResponse{}, err
	}
	c.createAttempts.Store(result.ID, op)
	committed = true
	c.scheduleDeadline(result.ID, deadline, time.Until(deadline))

	return runtimeio.CreateSandboxResponse{
		ID:    result.ID,
		Name:  name,
		Ports: portKeys(assignedPorts),
	}, nil
}

// A failed inspect may mean the returned ID now resolves to another guest.
// Keep the intent for recovery until absence or ownership is confirmed.
func (c *Client) rollbackCreation(ctx context.Context, op database.Operation, owner database.Sandbox) error {
	repo := c.repo.WithContext(ctx)
	if err := repo.ValidateOperation(op); err != nil {
		return err
	}
	info, err := c.cli.ContainerInspect(ctx, owner.NativeID, moby.ContainerInspectOptions{})
	if errdefs.IsNotFound(err) {
		return repo.DeleteOperation(op)
	}
	if err != nil {
		return err
	}
	if !matchesOwner(info.Container, owner.NativeID, op.Token) {
		return fmt.Errorf("native ownership mismatch for %s; refusing rollback", owner.NativeID)
	}
	if _, err := c.cli.ContainerRemove(ctx, owner.NativeID, moby.ContainerRemoveOptions{Force: true}); err != nil && !errdefs.IsNotFound(err) {
		// A failed bind may leave only the token linking this owner to the intent.
		return errors.Join(fmt.Errorf("rollback sandbox %s: %w", owner.NativeID, err), c.repo.CreateOwnership(owner))
	}
	return repo.DeleteOperation(op)
}

func (c *Client) DiscardCreated(ctx context.Context, id string) error {
	err := c.Remove(ctx, id)
	if err != nil {
		c.CreationFailed(id)
	} else {
		c.createAttempts.Delete(id)
	}
	return err
}
