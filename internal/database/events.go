package database

import (
	"context"
	"errors"
	"time"

	"opensbx/internal/sandbox"

	"gorm.io/gorm"
)

// A contiguous, owner-local sequence makes insert, eviction and ordered reads
// use the same primary key. Only confirmed publications have metadata.
func appendEvent(tx *gorm.DB, id, kind, reason string, at time.Time, duration *int64, snapshotID string) error {
	return tx.Exec(`INSERT INTO sandbox_events (sandbox_id, id, event_type, reason, occurred_at, duration_ms, snapshot_id)
		SELECT ?, coalesce((SELECT id FROM sandbox_events WHERE sandbox_id = ? ORDER BY id DESC LIMIT 1), 0) + 1,
			?, ?, ?, ?, nullif(?, '')
		WHERE EXISTS (SELECT 1 FROM sandbox_metadata WHERE sandbox_id = ?)`,
		id, id, kind, reason, at.UnixMilli(), duration, snapshotID, id).Error
}

func (r *Repository) Events(runtime, id string) (sandbox.History, error) {
	var history sandbox.History
	err := r.db.Transaction(func(tx *gorm.DB) error {
		var owner Sandbox
		err := published(runtimeOwners(tx, runtime)).Select("id").Where("id = ?", id).Take(&owner).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return sandbox.ErrNotFound
		}
		if err != nil {
			return err
		}
		var op Operation
		q := tx.Select("kind", "created_at", "retry_count", "last_attempt_at", "last_error_code").
			Where("public_id = ? AND runtime_kind = ?", id, runtime).Limit(1).Find(&op)
		if q.Error != nil {
			return q.Error
		}
		if q.RowsAffected == 1 {
			history.Pending = &sandbox.PendingOperation{Kind: op.Kind, CreatedAt: time.UnixMilli(op.CreatedAt).UTC(), RetryCount: op.RetryCount, LastErrorCode: op.LastErrorCode}
			if op.LastAttemptAt > 0 {
				at := time.UnixMilli(op.LastAttemptAt).UTC()
				history.Pending.LastAttemptAt = &at
			}
		}
		rows, err := tx.Raw(`SELECT id, event_type, reason, occurred_at, duration_ms, coalesce(snapshot_id,'')
			FROM sandbox_events WHERE sandbox_id = ? ORDER BY id`, id).Rows()
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var e sandbox.Event
			var at int64
			if err := rows.Scan(&e.ID, &e.Type, &e.Reason, &at, &e.DurationMS, &e.SnapshotID); err != nil {
				return err
			}
			e.OccurredAt = time.UnixMilli(at).UTC()
			history.Events = append(history.Events, e)
		}
		return rows.Err()
	})
	return history, err
}

// Failed recovery attempts must never change or resurrect a newer intent.
func (r *Repository) RecordRetry(op Operation, cause error) error {
	code := "recovery_failed"
	switch {
	case errors.Is(cause, context.DeadlineExceeded):
		code = "timeout"
	case errors.Is(cause, context.Canceled):
		return nil
	case errors.Is(cause, sandbox.ErrNotFound):
		code = "not_found"
	case errors.Is(cause, sandbox.ErrConflict):
		code = "conflict"
	}
	return r.db.Exec(`UPDATE operations SET retry_count = retry_count + 1, last_attempt_at = ?, last_error_code = ?
		WHERE id = ? AND runtime_kind = ? AND public_id = ? AND token = ? AND kind = ?`,
		time.Now().UnixMilli(), code, op.ID, op.RuntimeKind, op.PublicID, op.Token, op.Kind).Error
}

func (r *Repository) RecoverySummary(runtime string) (sandbox.RecoverySummary, error) {
	var result sandbox.RecoverySummary
	var oldest int64
	err := r.db.Raw(`SELECT count(*), count(*) FILTER (WHERE retry_count > 0), coalesce(min(created_at),0)
		FROM operations WHERE runtime_kind = ?`, runtime).Row().Scan(&result.Pending, &result.Retrying, &oldest)
	if oldest > 0 {
		result.OldestAgeSeconds = max(0, (time.Now().UnixMilli()-oldest)/1000)
	}
	return result, err
}
