package database

import (
	"time"

	"gorm.io/gorm"
	"opensbx/internal/sandbox"
)

func sessionDeadline(t *time.Time) (*int64, *int64) {
	if t == nil {
		return nil, nil
	}
	end, warning := t.UnixMilli(), t.Add(-time.Minute).UnixMilli()
	return &end, &warning
}

func updateDeadline(tx *gorm.DB, id string, deadline *time.Time) error {
	end, warning := sessionDeadline(deadline)
	return tx.Exec(`UPDATE sandbox_metadata SET deadline_ms=?,warning_ms=? WHERE sandbox_id=?`, end, warning, id).Error
}

func openSession(tx *gorm.DB, id string) error {
	return tx.Exec(`INSERT INTO sandbox_sessions (sandbox_id,id,started_ms)
		SELECT sandbox_id,session_id,active_since_ms FROM sandbox_metadata WHERE sandbox_id=?`, id).Error
}

func closeSession(tx *gorm.DB, op Operation, now time.Time, started, stopped bool) error {
	// Never infer a stop time for a guest that disappeared between observations.
	reason := "unobserved"
	var end *int64
	if stopped || started && op.Kind == "restart" {
		reason = op.StopReason
		if started {
			reason = "restart"
		}
		end = new(now.UnixMilli())
	}
	return tx.Exec(`UPDATE sandbox_sessions SET ended_ms=?,reason=? WHERE sandbox_id=?
		AND id=(SELECT session_id FROM sandbox_metadata WHERE sandbox_id=?) AND reason=''`, end, reason, op.PublicID, op.PublicID).Error
}

func readSessions(tx *gorm.DB, id string) ([]sandbox.SessionRecord, error) {
	rows, err := tx.Raw(`SELECT id,started_ms,ended_ms,reason,commands,failed_commands
		FROM sandbox_sessions WHERE sandbox_id=? ORDER BY id`, id).Rows()
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var sessions []sandbox.SessionRecord
	for rows.Next() {
		var s sandbox.SessionRecord
		var start int64
		var end *int64
		if err := rows.Scan(&s.ID, &start, &end, &s.Reason, &s.Commands, &s.FailedCommands); err != nil {
			return nil, err
		}
		s.StartedAt = time.UnixMilli(start).UTC()
		if end != nil {
			s.EndedAt = new(time.UnixMilli(*end).UTC())
			s.DurationMS = new(max(0, *end-start))
		}
		sessions = append(sessions, s)
	}
	return sessions, rows.Err()
}
