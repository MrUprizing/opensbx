package database

import (
	"context"
	"errors"
	"time"

	"opensbx/internal/sandbox"

	"gorm.io/gorm"
)

// Only published owners have metadata. The maximum ID is a single reverse
// primary-key seek; the newest row is never trimmed, even after removal.
func appendEvent(tx *gorm.DB, id, kind, reason string, at time.Time, duration *int64, snapshotID string) error {
	return insertEvent(tx, sandbox.Event{SandboxID: id, Type: kind, Reason: reason, OccurredAt: at, DurationMS: duration, SnapshotID: snapshotID})
}

func insertEvent(tx *gorm.DB, e sandbox.Event) error {
	return tx.Exec(`INSERT INTO event_feed (runtime_kind,id,sandbox_id,name,session_id,event_type,occurred_at,reason,
		duration_ms,snapshot_id,command_id,exit_code,deadline_ms)
		SELECT m.runtime_kind, coalesce((SELECT id FROM event_feed WHERE runtime_kind=m.runtime_kind ORDER BY id DESC LIMIT 1),0)+1,
			m.sandbox_id,m.name,coalesce(nullif(?,0),m.session_id),?,?,?, ?,nullif(?,''),nullif(?,''),?,m.deadline_ms
		FROM sandbox_metadata m WHERE m.sandbox_id=?`,
		e.SessionID, e.Type, e.OccurredAt.UnixMilli(), e.Reason, e.DurationMS, e.SnapshotID, e.CommandID, e.ExitCode, e.SandboxID).Error
}

const eventColumns = `id,sandbox_id,session_id,event_type,reason,occurred_at,duration_ms,coalesce(snapshot_id,''),coalesce(command_id,''),exit_code,deadline_ms`

// Direct attachments (including one-off runs) have no retained command row.
// Discard a late observation if ownership ended or another session took over.
func (r *Repository) RecordDirectExit(id string, start, end time.Time, code int) error {
	return r.eventTransaction(false, func(tx *gorm.DB) error {
		q := tx.Exec(`UPDATE sandbox_metadata SET commands=commands+1,failed_commands=failed_commands+?
			WHERE sandbox_id=? AND active_since_ms<=?`, code != 0, id, start.UnixMilli())
		if q.Error != nil || q.RowsAffected == 0 {
			return q.Error
		}
		if err := tx.Exec(`UPDATE sandbox_sessions SET commands=commands+1,failed_commands=failed_commands+?
			WHERE sandbox_id=? AND id=(SELECT session_id FROM sandbox_metadata WHERE sandbox_id=?)`, code != 0, id, id).Error; err != nil {
			return err
		}
		duration := max(0, end.Sub(start).Milliseconds())
		return insertEvent(tx, sandbox.Event{SandboxID: id, Type: "command.completed", Reason: "direct", OccurredAt: end, ExitCode: &code, DurationMS: &duration})
	})
}

func readEvents(query *gorm.DB) ([]sandbox.Event, error) {
	rows, err := query.Rows()
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []sandbox.Event
	for rows.Next() {
		var e sandbox.Event
		var at int64
		var deadline *int64
		if err := rows.Scan(&e.ID, &e.SandboxID, &e.SessionID, &e.Type, &e.Reason, &at, &e.DurationMS, &e.SnapshotID, &e.CommandID, &e.ExitCode, &deadline, &e.Name, &e.Obsolete); err != nil {
			return nil, err
		}
		e.OccurredAt = time.UnixMilli(at).UTC()
		if deadline != nil {
			t := time.UnixMilli(*deadline).UTC()
			e.ExpiresAt = &t
		}
		result = append(result, e)
	}
	return result, rows.Err()
}

func (r *Repository) Events(runtime, id string) (sandbox.History, error) {
	var history sandbox.History
	err := r.db.Transaction(func(tx *gorm.DB) error {
		var owner Sandbox
		err := published(runtimeOwners(tx, runtime)).Select("id", "name").Where("id = ?", id).Take(&owner).Error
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
		history.Events, err = readEvents(tx.Raw(`SELECT `+eventColumns+`,?,0 FROM sandbox_events WHERE sandbox_id=? ORDER BY seq`, owner.Name, id))
		if err != nil {
			return err
		}
		history.Sessions, err = readSessions(tx, id)
		return err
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
