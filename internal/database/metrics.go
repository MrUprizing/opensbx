package database

import (
	"time"

	"opensbx/internal/sandbox"

	"gorm.io/gorm"
)

// The preference check and increment share the publication transaction. A
// history clear cannot race a read-modify-write of an old counter.
func recordCreation(tx *gorm.DB, row Sandbox, now time.Time, duration int64, hit, miss bool) error {
	return tx.Exec(`INSERT INTO image_metrics
		(runtime_kind, image_root, creations, provisioning_ms, warm_hits, warm_misses, last_used)
		SELECT ?, ?, 1, ?, ?, ?, ?
		WHERE NOT EXISTS (SELECT 1 FROM warm_histories WHERE runtime = ? AND disabled = 1)
		ON CONFLICT(runtime_kind, image_root) DO UPDATE SET
			creations = creations + 1,
			provisioning_ms = provisioning_ms + excluded.provisioning_ms,
			warm_hits = warm_hits + excluded.warm_hits,
			warm_misses = warm_misses + excluded.warm_misses,
			last_used = excluded.last_used`,
		row.RuntimeKind, row.ImageRoot, duration, hit, miss, now.UnixNano(), row.RuntimeKind).Error
}

func (r *Repository) ImageMetrics(runtime string) ([]sandbox.ImageMetrics, error) {
	rows, err := r.db.Raw(`SELECT image_root, creations, provisioning_ms * 1.0 / creations, warm_hits, warm_misses, last_used
		FROM image_metrics WHERE runtime_kind = ? ORDER BY last_used DESC, image_root`, runtime).Rows()
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []sandbox.ImageMetrics
	for rows.Next() {
		item := sandbox.ImageMetrics{Runtime: runtime}
		var at int64
		if err := rows.Scan(&item.ImageRoot, &item.Creations, &item.AverageMS, &item.WarmHits, &item.WarmMisses, &at); err != nil {
			return nil, err
		}
		item.LastUsed = time.Unix(0, at).UTC()
		result = append(result, item)
	}
	return result, rows.Err()
}

func (r *Repository) ObserveMemory(id string, bytes int64) error {
	return r.db.Exec(`UPDATE sandbox_metadata SET peak_memory_bytes = ?
		WHERE sandbox_id = ? AND (peak_memory_bytes IS NULL OR peak_memory_bytes < ?)`, bytes, id, bytes).Error
}

// Count allocated wall time (including pauses) across managed lifecycles.
// Never infer an interval from an unobserved exit or a missing guest.
func recordTransition(tx *gorm.DB, op Operation, now time.Time, started, stopped bool) error {
	if err := closeSession(tx, op, now, started, stopped); err != nil {
		return err
	}
	ms := now.UnixMilli()
	switch {
	case stopped:
		return tx.Exec(`UPDATE sandbox_metadata SET last_stopped_at = ?, stop_reason = ?,deadline_ms=NULL,warning_ms=NULL,
			active_time_ms = active_time_ms + max(0, ? - coalesce(active_since_ms, ?)), active_since_ms = NULL
			WHERE sandbox_id = ?`, now, op.StopReason, ms, ms, op.PublicID).Error
	case started:
		end, warning := sessionDeadline(op.Deadline)
		if err := tx.Exec(`UPDATE sandbox_metadata SET last_started_at = ?,session_id=session_id+1,deadline_ms=?,warning_ms=?,
			active_time_ms = active_time_ms + CASE WHEN ? = 'restart' THEN max(0, ? - coalesce(active_since_ms, ?)) ELSE 0 END,
			active_since_ms = ? WHERE sandbox_id = ?`, now, end, warning, op.Kind, ms, ms, ms, op.PublicID).Error; err != nil {
			return err
		}
		return openSession(tx, op.PublicID)
	default:
		return tx.Exec(`UPDATE sandbox_metadata SET active_since_ms = NULL,deadline_ms=NULL,warning_ms=NULL WHERE sandbox_id = ? AND active_since_ms IS NOT NULL`, op.PublicID).Error
	}
}
