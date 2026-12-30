package database

import (
	"time"

	"opensbx/internal/sandbox"

	"gorm.io/gorm"
)

// ObserveRunning records evidence before the native stop. A lost response can
// then be reconciled without mistaking a repeated stop for a transition.
func (r *Repository) ObserveRunning(op *Operation) error {
	if op.SnapshotTrigger == "" || op.StopObserved {
		return nil
	}
	result := r.db.Model(&Operation{}).
		Where("id = ? AND kind = 'stop' AND token = ? AND public_id = ? AND native_id = ? AND runtime_kind = ? AND snapshot_trigger = ?",
			op.ID, op.Token, op.PublicID, op.NativeID, op.RuntimeKind, op.SnapshotTrigger).
		Update("stop_observed", true)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != 1 {
		return sandbox.ErrSnapshotConflict
	}
	op.StopObserved = true
	return nil
}

// The owner doubles as the durable queue entry. No subsequent lifecycle
// transition is admitted until this generation finishes or exhausts retries.
func (r *Repository) NextCapture(runtime string, now time.Time) (*Sandbox, error) {
	var row Sandbox
	result := r.db.Where("runtime_kind = ? AND snapshot_status = 'pending' AND snapshot_retry_at <= ?", runtime, now.UTC()).
		Order("snapshot_retry_at, id").Limit(1).Find(&row)
	if result.RowsAffected == 0 || result.Error != nil {
		return nil, result.Error
	}
	return &row, nil
}

func finishCapture(db *gorm.DB, owner Sandbox, fields map[string]any) error {
	result := db.Model(&Sandbox{}).
		Where("id = ? AND native_id = ? AND runtime_kind = ? AND attempt_token = ? AND generation = ?", owner.ID, owner.NativeID, owner.RuntimeKind, owner.AttemptToken, owner.Generation).
		Where("snapshot_status = 'pending' AND snapshot_attempts = ?", owner.SnapshotAttempts).Updates(fields)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != 1 {
		return sandbox.ErrSnapshotConflict
	}
	return nil
}

func (r *Repository) FailCapture(owner Sandbox, reason string, retryAt *time.Time) error {
	status := "pending"
	if retryAt == nil {
		status = "failed"
	}
	return finishCapture(r.db, owner, map[string]any{"snapshot_status": status, "snapshot_attempts": owner.SnapshotAttempts + 1,
		"snapshot_error": reason, "snapshot_retry_at": retryAt})
}

func (r *Repository) PublishCapture(owner Sandbox, row Snapshot) error {
	return r.db.Transaction(func(tx *gorm.DB) error {
		if err := finishCapture(tx, owner, map[string]any{"snapshot_status": "ready", "snapshot_error": "", "snapshot_retry_at": nil, "last_snapshot_id": row.ID}); err != nil {
			return err
		}
		return (&Repository{db: tx}).PublishSnapshot(row)
	})
}
