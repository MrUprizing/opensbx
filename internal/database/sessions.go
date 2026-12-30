package database

import (
	"database/sql"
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

func openSession(tx *gorm.DB, id string, base *sandbox.Counters) error {
	// A fresh boot starts at zero. An unknown warm baseline must stay NULL:
	// including the reserve's idle consumption would overstate user usage.
	if base == nil {
		zero := uint64(0)
		base = &sandbox.Counters{CPUNS: &zero, RXBytes: &zero, TXBytes: &zero}
	}
	return tx.Exec(`INSERT INTO sandbox_sessions (sandbox_id,id,started_ms,base_cpu_ns,base_rx_bytes,base_tx_bytes)
		SELECT sandbox_id,session_id,active_since_ms,?,?,? FROM sandbox_metadata WHERE sandbox_id=?`,
		counter(base.CPUNS), counter(base.RXBytes), counter(base.TXBytes), id).Error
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

func optionalCounter(value sql.NullInt64) *int64 {
	if !value.Valid {
		return nil
	}
	return new(value.Int64)
}

func readSessions(tx *gorm.DB, id string) ([]sandbox.SessionRecord, error) {
	rows, err := tx.Raw(`SELECT s.id,s.started_ms,s.ended_ms,s.reason,s.commands,s.failed_commands,
		m.memory_mib,s.peak_memory_bytes,s.cpu_ns,s.rx_bytes,s.tx_bytes,s.sampled_ms,m.session_id
		FROM sandbox_metadata m JOIN sandbox_sessions s ON s.sandbox_id=m.sandbox_id
		WHERE m.sandbox_id=? ORDER BY s.id`, id).Rows()
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var sessions []sandbox.SessionRecord
	// Reuse scan destinations. Session IDs are contiguous, so the current
	// ID gives the retained length without a COUNT or a second query.
	var s sandbox.SessionRecord
	var start, last int64
	var end, sampled, peak, cpu, rx, txBytes sql.NullInt64
	for rows.Next() {
		if err := rows.Scan(&s.ID, &start, &end, &s.Reason, &s.Commands, &s.FailedCommands,
			&s.MemoryMiB, &peak, &cpu, &rx, &txBytes, &sampled, &last); err != nil {
			return nil, err
		}
		if sessions == nil {
			sessions = make([]sandbox.SessionRecord, 0, min(max(0, last), 128))
		}
		s.PeakMemoryBytes, s.CPUNS = optionalCounter(peak), optionalCounter(cpu)
		s.RXBytes, s.TXBytes = optionalCounter(rx), optionalCounter(txBytes)
		s.StartedAt = time.UnixMilli(start).UTC()
		if sampled.Valid {
			s.SampledAt = new(time.UnixMilli(sampled.Int64).UTC())
		}
		if end.Valid {
			s.EndedAt = new(time.UnixMilli(end.Int64).UTC())
			s.DurationMS = new(max(0, end.Int64-start))
		}
		sessions = append(sessions, s)
		s = sandbox.SessionRecord{}
	}
	return sessions, rows.Err()
}
