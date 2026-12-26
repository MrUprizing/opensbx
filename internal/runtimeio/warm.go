package runtimeio

import (
	"context"
	"time"

	"opensbx/internal/database"
	"opensbx/internal/egress"
	"opensbx/internal/sandbox"
)

// WarmAction is private to the native boundary. Check, claim and discard all
// re-read ownership under the same lock as expiration and verified deletion.
type WarmAction struct {
	Name                      string
	Tags                      map[string]string
	ID                        sandbox.SandboxID
	Image                     sandbox.WarmImage
	Resources                 sandbox.ResourceLimits
	Claim, Ephemeral, Discard bool
	TTL                       time.Duration
}

// Finish follows the backend's native checks under the same lifecycle lock.
// Never open a reserve's network gate before the durable ownership transfer.
func (action WarmAction) Finish(repo *database.Repository, row *database.Sandbox, manager *egress.Manager, clock func() time.Time, schedule func(string, time.Time, time.Duration)) error {
	var activate func(time.Time)
	if row.Security.Network == "allowlist" {
		var err error
		activate, err = manager.ReservedEgress(row.NativeID, *row.Security)
		if err != nil {
			return err
		}
	}
	if !action.Claim {
		return nil
	}
	now := clock()
	deadline := now.Add(action.TTL)
	if err := repo.ClaimWarm(*row, action.Ephemeral, now, deadline); err != nil {
		return err
	}
	if activate != nil {
		activate(deadline)
	}
	schedule(row.NativeID, deadline, deadline.Sub(clock()))
	return nil
}

func (a *Adapter) warm(ctx context.Context, action WarmAction) error {
	engine, ok := a.engine.(interface {
		HandleWarm(context.Context, string, WarmAction) error
	})
	if !ok {
		return sandbox.ErrUnsupported
	}
	row, err := a.repo.WithContext(ctx).FindByID(string(action.ID))
	if err != nil {
		return err
	}
	if row == nil || !row.Warm || row.NativeID == "" {
		return sandbox.ErrNotFound
	}
	return engine.HandleWarm(ctx, row.NativeID, action)
}

func (a *Adapter) CheckWarm(ctx context.Context, id sandbox.SandboxID, image sandbox.WarmImage) error {
	return a.warm(ctx, WarmAction{ID: id, Image: image})
}

func (a *Adapter) ClaimWarm(ctx context.Context, id sandbox.SandboxID, image sandbox.WarmImage, opts sandbox.CreateOptions, ephemeral bool) error {
	ttl := opts.Timeout
	if ttl == 0 {
		ttl = DefaultTTL
	}
	return a.warm(ctx, WarmAction{ID: id, Image: image, Resources: opts.Resources.WithDefaults(), Claim: true, Ephemeral: ephemeral, TTL: ttl, Name: opts.Name, Tags: opts.Tags})
}

func (a *Adapter) DiscardWarm(ctx context.Context, id sandbox.SandboxID) error {
	return a.warm(ctx, WarmAction{ID: id, Discard: true})
}

func (action WarmAction) Owner(repo *database.Repository, runtime, id string, now time.Time) (*database.Sandbox, error) {
	row, err := repo.FindByNativeID(id)
	if err != nil {
		return nil, err
	}
	if row == nil || !row.Warm || !row.Ephemeral || row.ID != string(action.ID) ||
		row.NativeID != id || row.RuntimeKind != runtime || row.AttemptToken == "" {
		return nil, sandbox.ErrNotFound
	}
	if action.Discard {
		return row, nil
	}
	if row.Security == nil || *row.Security != action.Image.Policy || row.Isolation != action.Image.Isolation ||
		row.ImageRoot != action.Image.Root ||
		row.ImageManifest != action.Image.Manifest || row.ImageRef != action.Image.Ref || len(row.Ports) != 0 ||
		row.ExpiresAt == nil || !row.ExpiresAt.After(now) || row.RecoveryError != "" {
		return nil, sandbox.ErrNotRunning
	}
	if action.Claim {
		if action.Name != "" {
			row.Name = action.Name
		}
		row.Tags = action.Tags
	}
	return row, repo.RequireIdle(runtime, id)
}
