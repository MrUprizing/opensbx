package database

import (
	"slices"
	"sync"
	"time"

	"gorm.io/gorm"
	"opensbx/internal/sandbox"
)

type signals struct {
	events, deadlines broadcast
}

// Readers subscribe before reading SQLite. Commits coalesce into one wake-up;
// a slow reader never holds the only connection or stalls a writer.
type broadcast struct {
	mu sync.Mutex
	ch chan struct{}
}

func (b *broadcast) listen() <-chan struct{} {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.ch == nil {
		b.ch = make(chan struct{})
	}
	return b.ch
}

func (b *broadcast) notify() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.ch != nil {
		close(b.ch)
		b.ch = nil
	}
}

func (r *Repository) eventTransaction(deadlines bool, fn func(*gorm.DB) error) error {
	err := r.db.Transaction(fn)
	// Nested repositories are private to the outer transaction.
	if err == nil && r.signals != nil {
		r.signals.events.notify()
		if deadlines {
			r.signals.deadlines.notify()
		}
	}
	return err
}

// A nil cursor requests a snapshot. A non-nil cursor requests the next page
// in commit order. A gap means the client must explicitly take a new snapshot.
func (r *Repository) RuntimeEvents(runtime string, after *int64) (sandbox.EventBatch, error) {
	batch := sandbox.EventBatch{Changed: r.signals.events.listen()}
	// The correlated lookup only runs for warnings. Keep historical rows for
	// JSON; SSE can advance past superseded notices without alerting the user.
	const query = `SELECT ` + eventColumns + `,name,CASE WHEN event_type='expiring' THEN NOT EXISTS(
		SELECT 1 FROM sandbox_metadata m WHERE m.sandbox_id=f.sandbox_id AND m.session_id=f.session_id
			AND m.deadline_ms=f.deadline_ms AND m.active_since_ms IS NOT NULL
			AND NOT EXISTS(SELECT 1 FROM operations WHERE public_id=m.sandbox_id)
		) ELSE 0 END FROM event_feed f WHERE runtime_kind=?`
	var err error
	if after == nil {
		batch.Events, err = readEvents(r.db.Raw(query+` ORDER BY id DESC LIMIT 128`, runtime))
		slices.Reverse(batch.Events)
		return batch, err
	}
	batch.Events, err = readEvents(r.db.Raw(query+` AND id>? ORDER BY id LIMIT 129`, runtime, *after))
	if err != nil {
		return batch, err
	}
	if len(batch.Events) > 0 {
		if batch.Events[0].ID != *after+1 {
			return sandbox.EventBatch{}, sandbox.ErrEventCursor
		}
		if len(batch.Events) > 128 {
			batch.More = true
			batch.Events = batch.Events[:128]
		}
	} else if *after != 0 {
		var exists bool
		if err := r.db.Raw(`SELECT EXISTS(SELECT 1 FROM event_feed WHERE runtime_kind=? AND id=?)`, runtime, *after).Row().Scan(&exists); err != nil {
			return batch, err
		}
		if !exists {
			return sandbox.EventBatch{}, sandbox.ErrEventCursor
		}
	}
	return batch, nil
}

const eligibleWarning = `runtime_kind=? AND warning_ms IS NOT NULL AND active_since_ms IS NOT NULL
	AND NOT EXISTS(SELECT 1 FROM operations WHERE public_id=sandbox_metadata.sandbox_id)`

// A single indexed timer covers all sandboxes. Pending work is re-evaluated
// when its owner commits. No timer or polling is needed for an empty database.
func (r *Repository) NextWarning(runtime string) (time.Time, <-chan struct{}, error) {
	changed := r.signals.deadlines.listen()
	var at *int64
	err := r.db.Raw(`SELECT min(warning_ms) FROM sandbox_metadata WHERE `+eligibleWarning, runtime).Row().Scan(&at)
	if err != nil || at == nil {
		return time.Time{}, changed, err
	}
	return time.UnixMilli(*at), changed, nil
}

func (r *Repository) WarnExpiring(runtime string, now time.Time) error {
	return r.eventTransaction(false, func(tx *gorm.DB) error {
		// Re-select inside the write transaction: an old timer firing after a
		// renewal cannot publish a warning for the previous deadline.
		var row struct {
			SandboxID  string
			DeadlineMS int64
		}
		q := tx.Raw(`UPDATE sandbox_metadata SET warning_ms=NULL WHERE sandbox_id=(
			SELECT sandbox_id FROM sandbox_metadata WHERE `+eligibleWarning+` AND warning_ms<=?
			ORDER BY warning_ms LIMIT 1) RETURNING sandbox_id,deadline_ms`, runtime, now.UnixMilli()).Scan(&row)
		if q.Error != nil || q.RowsAffected == 0 || row.DeadlineMS <= now.UnixMilli() {
			return q.Error
		}
		return appendEvent(tx, row.SandboxID, "expiring", "ttl", now, nil, "")
	})
}
