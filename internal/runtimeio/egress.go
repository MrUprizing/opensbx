package runtimeio

import (
	"context"
	"errors"
	"fmt"
	"time"

	"opensbx/internal/egress"
	"opensbx/internal/sandbox"
)

type egressEngine interface {
	sessionEngine
	OpenEgress(context.Context, string, sandbox.SecurityPolicy, *time.Time, egress.Run) error
	CloseEgress()
}

// RestoreEgress runs after recovery and minimum-profile validation, before
// admission. Session rechecks native ownership and isolation under lock.
func (a *Adapter) RestoreEgress(ctx context.Context) error {
	e, ok := a.engine.(egressEngine)
	if !ok {
		return nil
	}
	rows, err := a.repo.WithContext(ctx).FindAll()
	if err != nil {
		return err
	}
	for _, row := range rows {
		if row.Security == nil || row.Security.Network != "allowlist" || row.Ephemeral || row.ExpiresAt == nil || !row.ExpiresAt.After(time.Now()) {
			continue
		}
		if pending, err := a.repo.WithContext(ctx).Pending(row.RuntimeKind, row.NativeID); err != nil {
			return err
		} else if pending != nil {
			continue
		}
		info, err := a.engine.Inspect(ctx, row.NativeID)
		if errors.Is(err, sandbox.ErrNotFound) {
			continue
		}
		if err != nil {
			return err
		}
		if !info.Running || info.Status == "paused" {
			continue
		}
		if err := e.OpenEgress(ctx, row.NativeID, *row.Security, row.ExpiresAt, e.Session); err != nil {
			// A broken guest must not prevent the operator from removing it.
			if stop := a.engine.Stop(ctx, row.NativeID); stop != nil && !errors.Is(stop, sandbox.ErrAlreadyStopped) && !errors.Is(stop, sandbox.ErrNotFound) {
				return fmt.Errorf("restore egress for %s: %w", row.ID, errors.Join(err, stop))
			}
		}
	}
	return nil
}

func (a *Adapter) CloseEgress() {
	if e, ok := a.engine.(egressEngine); ok {
		e.CloseEgress()
	}
}
