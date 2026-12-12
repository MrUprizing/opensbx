package runtimeio

import (
	"context"
	"errors"
	"sync"
	"time"

	"opensbx/internal/database"
)

// NeedsRetry errs on the side of retaining durable work after lookup failures.
func NeedsRetry(repo *database.Repository, id string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	current, err := repo.WithContext(ctx).FindOperation(id)
	return err != nil || current != nil
}

// ScheduleOperation reloads durable state under the same lock as live mutations.
// A lost creation response has no native key yet, so discovery is exclusive.
func (q *RecoveryQueue) ScheduleOperation(op database.Operation, lifecycle *Lifecycle, repo *database.Repository, reconcile func(context.Context, database.Operation) error, attempts *sync.Map) {
	q.Schedule(op.ID, func(ctx context.Context) error {
		var unlock func()
		var err error
		if op.NativeID == "" {
			unlock, err = lifecycle.Exclusive(ctx)
		} else {
			unlock, err = lifecycle.Lock(ctx, op.NativeID)
		}
		if err != nil {
			return err
		}
		defer unlock()
		current, err := repo.WithContext(ctx).FindOperation(op.ID)
		if err != nil || current == nil {
			return err
		}
		if current.RuntimeKind != op.RuntimeKind || current.Token != op.Token || (op.NativeID != "" && current.NativeID != op.NativeID) {
			return errors.New("recovery attempt identity changed")
		}
		err = reconcile(ctx, *current)
		if err == nil && (current.Kind == "create" || current.Kind == "delete") {
			attempts.Delete(current.NativeID)
		}
		return err
	})
}
