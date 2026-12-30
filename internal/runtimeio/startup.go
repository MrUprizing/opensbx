package runtimeio

import (
	"context"
	"errors"
	"log"
	"time"

	"opensbx/internal/database"
	"opensbx/internal/sandbox"
)

// StartupRecovery registers every durable obligation before spending a bounded
// warm-up budget on native IO. Native identity checks stay with the backend.
type StartupRecovery struct {
	Runtime   string
	Now       func() time.Time
	Validate  func(database.Operation) error
	Retry     func(database.Operation)
	Schedule  func(string, time.Time, time.Duration)
	Reconcile func(context.Context, database.Operation) error
	Stop      func(context.Context, string) error
}

func (s StartupRecovery) Run(ctx context.Context, lifecycle *Lifecycle, repo *database.Repository) error {
	unlock, err := lifecycle.Exclusive(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	repo = repo.WithContext(ctx)
	rows, err := repo.FindAll()
	if err != nil {
		return err
	}
	// A run cannot outlive the daemon that owned its client connection.
	// Convert interrupted runs to ordinary verified deletes before admission.
	for _, row := range rows {
		if row.RuntimeKind == s.Runtime && row.Ephemeral {
			if row.AttemptToken == "" || row.NativeID == "" {
				return errors.New("ephemeral sandbox lacks native ownership")
			}
			if _, err := repo.BeginOperation(s.Runtime, row.NativeID, "delete", nil); err != nil {
				return err
			}
		}
	}
	ops, err := repo.Operations(s.Runtime)
	if err != nil {
		return err
	}
	for _, op := range ops {
		if err := repo.ValidateOperation(op); err != nil {
			return err
		}
		if err := s.Validate(op); err != nil {
			return err
		}
		s.Retry(op)
	}
	for _, row := range rows {
		if row.RuntimeKind != s.Runtime || row.Ephemeral || row.ExpiresAt == nil {
			continue
		}
		delay := row.ExpiresAt.Sub(s.Now())
		if delay <= 0 {
			delay = RecoveryRetryDelay
		}
		s.Schedule(row.NativeID, *row.ExpiresAt, delay)
	}
	warm, cancel := context.WithTimeout(ctx, RecoveryWarmupBudget)
	defer cancel()
	deferred := func(err error) bool {
		return IsDeferredRecovery(err) || (warm.Err() != nil && errors.Is(err, warm.Err()))
	}
	for _, op := range ops {
		if warm.Err() != nil {
			break
		}
		if err := s.Reconcile(warm, op); err != nil {
			if !deferred(err) {
				return err
			}
			recordRetry(ctx, repo, op, err)
			log.Printf("%s startup intent %s deferred to background recovery: %v", s.Runtime, op.ID, err)
		}
	}
	for _, row := range rows {
		if warm.Err() != nil {
			break
		}
		if row.RuntimeKind != s.Runtime || row.Ephemeral || row.ExpiresAt == nil || row.ExpiresAt.After(s.Now()) {
			continue
		}
		id := row.NativeID
		// Reconciliation can have replaced an overdue TTL with a future one.
		current, err := repo.FindByNativeID(id)
		if err != nil {
			return err
		}
		if current == nil || current.ExpiresAt == nil || current.ExpiresAt.After(s.Now()) {
			continue
		}
		pending, err := repo.Pending(s.Runtime, id)
		if err != nil {
			return err
		}
		if pending != nil {
			continue
		}
		if err := s.Stop(warm, id); err != nil && !errors.Is(err, sandbox.ErrAlreadyStopped) && !errors.Is(err, sandbox.ErrNotFound) {
			if !deferred(err) {
				return err
			}
			log.Printf("%s overdue sandbox %s deferred to background recovery: %v", s.Runtime, id, err)
		}
	}
	if warm.Err() != nil && ctx.Err() == nil {
		log.Printf("%s startup warm-up budget exhausted; all durable work remains registered", s.Runtime)
	}
	return ctx.Err()
}
