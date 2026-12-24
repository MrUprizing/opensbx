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

// reserveName checks both in-flight creations and durable owners. The caller
// releases a successful reservation after commit or rollback.
func (c *Client) reserveName(name string) (bool, error) {
	if _, reserved := c.names.LoadOrStore(name, struct{}{}); reserved {
		return false, nil
	}
	sb, err := c.repo.FindByName(name)
	if sb != nil || err != nil {
		c.names.Delete(name)
		return false, err
	}
	return true, nil
}

// Create creates and starts a sandbox. Docker assigns host ports automatically.
// Applies optional resource limits and schedules auto-stop with a default TTL of 15 minutes.
// Returns ErrImageNotFound if the image does not exist locally.
func (c *Client) Create(ctx context.Context, req runtimeio.CreateSandboxRequest) (response runtimeio.CreateSandboxResponse, createErr error) {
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
	exists, err := c.ImageExists(ctx, req.Image)
	if err != nil {
		return runtimeio.CreateSandboxResponse{}, err
	}
	if !exists {
		return runtimeio.CreateSandboxResponse{}, sandbox.ErrImageNotFound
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

	// Auto-generate a unique sandbox name.
	name := generateUniqueName(func(n string) bool {
		reserved, lookupErr := c.reserveName(n)
		err = lookupErr
		return err == nil && !reserved
	})
	if err != nil {
		return response, err
	}
	defer c.names.Delete(name)
	token := generateCmdID()
	// A prechosen exact name and unpredictable label survive a lost create response.
	nativeName := name + "-" + token
	cfg.Labels = map[string]string{ownerLabel: token}
	deadline := time.Now().Add(req.TTL())
	op := database.Operation{ID: "docker:" + token, RuntimeKind: "docker", PublicID: sandbox.CreationID(ctx, ""), NativeName: nativeName, Token: token, Kind: "create", Deadline: &deadline}
	if err := c.repo.BeginCreate(op); err != nil {
		return response, err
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
	defer func() {
		if committed {
			return
		}
		c.cancelTimer(result.ID)
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if _, err := c.cli.ContainerRemove(cleanupCtx, result.ID, moby.ContainerRemoveOptions{Force: true}); err != nil && !errdefs.IsNotFound(err) {
			// Retain ownership if a newly created resource could not be rolled back.
			saveErr := c.repo.CreateOwnership(database.Sandbox{Warm: req.Warm, Ephemeral: req.Warm, ID: sandbox.CreationID(ctx, result.ID), NativeID: result.ID, Name: name, Image: sandbox.CreationImage(ctx, req.Image), Port: mainPort, RuntimeKind: "docker", Isolation: isolation, AttemptToken: token, ExpiresAt: &deadline, Security: &req.Security})
			createErr = errors.Join(createErr, fmt.Errorf("rollback sandbox %s: %w", result.ID, err), saveErr)
		} else {
			createErr = errors.Join(createErr, c.repo.DeleteOperation(op))
		}
	}()
	unlock, err := c.lifecycle.Bind(ctx, result.ID)
	if err != nil {
		return response, err
	}
	defer unlock()
	if err := c.repo.BindCreation(&op, result.ID); err != nil {
		return response, err
	}
	if req.Security.Constrained() || isolation == "gvisor" {
		if len(result.Warnings) != 0 {
			return response, fmt.Errorf("%w: Docker returned a warning for a constrained sandbox", sandbox.ErrUnsupported)
		}
		created, err := c.cli.ContainerInspect(ctx, result.ID, moby.ContainerInspectOptions{})
		if err != nil {
			return response, err
		}
		if err := verifyIsolation(created.Container, isolation); err != nil {
			return response, err
		}
		if err := verifySecurity(created.Container, req.Security); err != nil {
			return response, err
		}
	}

	if _, err := c.cli.ContainerStart(ctx, result.ID, moby.ContainerStartOptions{}); err != nil {
		return runtimeio.CreateSandboxResponse{}, err
	}

	// Verify the running configuration before publishing ownership.
	info, err := c.cli.ContainerInspect(ctx, result.ID, moby.ContainerInspectOptions{})
	if err != nil {
		return runtimeio.CreateSandboxResponse{}, err
	}

	if err := verifyIsolation(info.Container, isolation); err != nil {
		return response, err
	}
	if err := verifySecurity(info.Container, req.Security); err != nil {
		return response, err
	}
	if !matchesLimits(info.Container.HostConfig, limits) {
		return response, fmt.Errorf("%w: Docker did not confirm the requested CPU and memory limits", sandbox.ErrUnsupported)
	}
	assignedPorts := extractPorts(info.Container.NetworkSettings.Ports)

	// A successful create must have durable ownership metadata.
	if err := c.repo.CommitCreation(op, database.Sandbox{
		Warm: req.Warm, Ephemeral: req.Ephemeral, ImageRef: req.ImageRef,
		Security:    &req.Security,
		Isolation:   isolation,
		ID:          sandbox.CreationID(ctx, result.ID),
		NativeID:    result.ID,
		Name:        name,
		Image:       sandbox.CreationImage(ctx, req.Image),
		Ports:       database.JSONMap(assignedPorts),
		Port:        mainPort,
		RuntimeKind: "docker", AttemptToken: token, ExpiresAt: &deadline,
	}, runtimeio.AwaitAdoption(ctx)); err != nil {
		return runtimeio.CreateSandboxResponse{}, err
	}
	if runtimeio.AwaitAdoption(ctx) {
		c.createAttempts.Store(result.ID, op)
	}
	committed = true
	c.scheduleDeadline(result.ID, deadline, time.Until(deadline))

	return runtimeio.CreateSandboxResponse{
		ID:    result.ID,
		Name:  name,
		Ports: portKeys(assignedPorts),
	}, nil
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
