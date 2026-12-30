package service

import (
	"context"
	"fmt"
	"slices"
	"time"

	"opensbx/internal/database"
	"opensbx/internal/sandbox"
)

var _ sandbox.IdentityService = (*Service)(nil)

func (s *Service) ResolveTarget(ctx context.Context, target string) ([]sandbox.Identity, error) {
	if target == "" {
		return nil, sandbox.ErrInvalidInput
	}
	return s.repo.WithContext(ctx).ResolveTarget(s.caps.Runtime, target)
}

func (s *Service) Ensure(ctx context.Context, opts sandbox.CreateOptions, start bool) (sandbox.Created, error) {
	return s.provision(ctx, opts, provisionRequest{ensure: true, start: start})
}

func (s *Service) SetTags(ctx context.Context, id sandbox.SandboxID, tags map[string]string) error {
	if tags == nil || id == "" {
		return fmt.Errorf("%w: sandbox id and tags are required", sandbox.ErrInvalidInput)
	}
	if err := sandbox.ValidateTags(tags); err != nil {
		return err
	}
	return s.repo.WithContext(ctx).SetTags(s.caps.Runtime, string(id), tags)
}

// reuse runs under the name lock. Only an explicit start can change an
// existing sandbox; creation settings never overwrite live metadata or TTL.
func (s *Service) reuse(ctx context.Context, owner *database.Sandbox, image sandbox.Image, policy sandbox.SecurityPolicy, req provisionRequest) (sandbox.Created, error) {
	if owner.ImageRoot != image.RootDigest || owner.ImageManifest != image.ManifestDigest {
		return sandbox.Created{}, fmt.Errorf("%w: image content differs", sandbox.ErrConflict)
	}
	if owner.Security == nil || *owner.Security != policy || owner.Isolation != s.caps.Isolation {
		return sandbox.Created{}, fmt.Errorf("%w: isolation policy differs", sandbox.ErrConflict)
	}
	id := sandbox.SandboxID(owner.ID)
	mounts, err := s.repo.WithContext(ctx).VolumeMounts(owner.ID)
	if err != nil {
		return sandbox.Created{}, err
	}
	if !slices.EqualFunc(mounts, req.mounts, func(a, b sandbox.ResolvedMount) bool {
		return a.Ref == b.Ref && a.Destination == b.Destination && a.ReadOnly == b.ReadOnly
	}) {
		return sandbox.Created{}, fmt.Errorf("%w: volume mounts differ", sandbox.ErrConflict)
	}
	detail, err := s.Runtime.Inspect(ctx, id)
	if err != nil {
		return sandbox.Created{}, err
	}
	state, action := detail.State, "reused"
	generation := owner.Generation
	switch state {
	case "exited", "stopped":
		state = "stopped"
		if req.start {
			started, err := s.Runtime.Start(ctx, id)
			if err != nil {
				return sandbox.Created{}, err
			}
			state, action, detail.Ports = "running", "started", started.Ports
			generation++
		}
	case "running", "paused":
	default:
		return sandbox.Created{}, fmt.Errorf("%w: sandbox is not in a stable state", sandbox.ErrConflict)
	}
	// Deletion, expiry and other lifecycle changes use the native lock. Never
	// return a stale observation for a removed or replaced owner.
	current, err := s.repo.WithContext(ctx).NamedOwner(s.caps.Runtime, owner.Name)
	if err != nil {
		return sandbox.Created{}, err
	}
	if current == nil || current.ID != owner.ID || current.NativeID != owner.NativeID || current.AttemptToken != owner.AttemptToken {
		return sandbox.Created{}, sandbox.ErrNotFound
	}
	if current.Generation != generation {
		return sandbox.Created{}, fmt.Errorf("%w: sandbox lifecycle changed during inspection", sandbox.ErrConflict)
	}
	if state != "stopped" && current.ExpiresAt != nil && !current.ExpiresAt.After(time.Now()) {
		return sandbox.Created{}, fmt.Errorf("%w: sandbox expiration pending", sandbox.ErrConflict)
	}
	return sandbox.Created{ID: id, Name: current.Name, Action: action, State: state, Image: current.ImageRoot,
		Tags: current.Tags, Ports: detail.Ports, URL: s.url(*current)}, nil
}
