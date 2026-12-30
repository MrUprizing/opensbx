package database

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"opensbx/internal/sandbox"
	"opensbx/internal/testsupport"
)

func publishTestOwner(t *testing.T, r *Repository, id string, now time.Time) Sandbox {
	t.Helper()
	deadline := now.Add(time.Hour)
	row := Sandbox{ID: id, Name: id, NativeID: "native-" + id, AttemptToken: "token-" + id, RuntimeKind: "docker", Isolation: "default",
		Security: testsupport.CompatiblePolicy(), ExpiresAt: &deadline, Publication: &sandbox.Publication{Started: now, TTL: time.Hour}}
	require.NoError(t, r.CreateOwnership(row))
	require.NoError(t, publishMetadata(r.db, row, false, now))
	return row
}

func TestRestartEvidenceAndLateCommand(t *testing.T) {
	r := executionRepo(t, ":memory:")
	now := time.Now().UTC().Add(-time.Minute)
	row := publishTestOwner(t, r, "app", now)
	publishTestOwner(t, r, "other", now)
	require.NoError(t, r.SaveCommand(Command{ID: "cmd", SandboxID: row.ID, StartedAt: now.UnixMilli()}))
	for _, boot := range []string{"", "old", "new"} {
		op, err := r.BeginOperation("docker", row.NativeID, "restart", row.ExpiresAt)
		require.NoError(t, err)
		if boot != "" {
			require.NoError(t, r.RememberBoot(op, "old"))
		}
		require.NoError(t, r.RecoverLaunch(*op, nil, row.ExpiresAt, boot))
		if boot != "new" {
			m, err := r.Metadata(row.ID)
			require.NoError(t, err)
			require.Equal(t, now, *m.LastStartedAt)
		}
	}
	require.NoError(t, r.RecordDirectExit(row.ID, now, time.Now(), 1))
	require.NoError(t, r.db.Exec(`CREATE TRIGGER reject_result BEFORE INSERT ON event_feed BEGIN SELECT RAISE(ABORT,'reject result'); END`).Error)
	require.ErrorContains(t, r.UpdateCommandFinished("cmd", 7, now.UnixMilli()+99), "reject result")
	require.NoError(t, r.db.Exec(`DROP TRIGGER reject_result`).Error)
	for range 2 {
		require.NoError(t, r.UpdateCommandFinished("cmd", 7, now.UnixMilli()+99))
	}
	h, err := r.Events("docker", row.ID)
	require.NoError(t, err)
	require.Len(t, h.Sessions, 2)
	require.Equal(t, "restart", h.Sessions[0].Reason)
	require.Equal(t, h.Sessions[1].StartedAt, *h.Sessions[0].EndedAt)
	require.GreaterOrEqual(t, *h.Sessions[0].DurationMS, int64(60000))
	require.EqualValues(t, 1, h.Sessions[0].FailedCommands)
	require.Zero(t, h.Sessions[1].Commands)
	require.Len(t, h.Events, 3)
	require.EqualValues(t, 3, h.Events[1].ID)
	require.Equal(t, "restarted", h.Events[1].Type)
	require.Equal(t, "command.completed", h.Events[2].Type)
	require.EqualValues(t, 1, h.Events[2].SessionID)
	require.Equal(t, 7, *h.Events[2].ExitCode)
	require.EqualValues(t, 99, *h.Events[2].DurationMS)
	require.NoError(t, r.DeleteSandbox(row.ID))
	var types []string
	require.NoError(t, r.db.Raw(`SELECT event_type FROM event_feed WHERE runtime_kind='docker' ORDER BY id`).Scan(&types).Error)
	require.Equal(t, []string{"created", "created", "restarted", "command.completed", "deleted"}, types)
}

func TestHistoryRejectsUnreadableData(t *testing.T) {
	for _, tc := range []struct{ table, column string }{
		{"sandboxes", ""}, {"operations", ""}, {"operations", "retry_count"}, {"sandbox_events", ""}, {"sandbox_events", "session_id"},
		{"sandbox_sessions", ""}, {"sandbox_sessions", "cpu_ns"}, {"event_feed", "occurred_at"},
	} {
		t.Run(tc.table+"/"+tc.column, func(t *testing.T) {
			r := executionRepo(t, ":memory:")
			row := publishTestOwner(t, r, "app", time.Now())
			stmt := "DROP TABLE " + tc.table
			if tc.column != "" {
				if tc.table == "operations" {
					_, err := r.BeginStop("docker", row.NativeID, "stop")
					require.NoError(t, err)
				}
				stmt = "UPDATE " + tc.table + " SET " + tc.column + "='invalid'"
			}
			require.NoError(t, r.db.Exec(stmt).Error)
			if tc.table == "event_feed" {
				_, err := r.RuntimeEvents("docker", new(int64(0)))
				require.Error(t, err)
				require.NotErrorIs(t, err, sandbox.ErrEventCursor)
				return
			}
			_, err := r.Events("docker", row.ID)
			require.Error(t, err)
			require.NotErrorIs(t, err, sandbox.ErrNotFound)
		})
	}
}

func TestCancelWhileCheckingReplayCursor(t *testing.T) {
	r := executionRepo(t, ":memory:")
	publishTestOwner(t, r, "app", time.Now())
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	require.NoError(t, r.db.Callback().Row().Before("gorm:row").Register("test:cancel-cursor-check", func(tx *gorm.DB) {
		if strings.HasPrefix(tx.Statement.SQL.String(), "SELECT EXISTS") {
			cancel()
		}
	}))
	_, err := r.WithContext(ctx).RuntimeEvents("docker", new(int64(1)))
	require.ErrorIs(t, err, context.Canceled)
}

func TestFailedHistoryWritesLeaveOwnershipAndCountersIntact(t *testing.T) {
	r := executionRepo(t, ":memory:")
	now := time.Now()
	row := publishTestOwner(t, r, "app", now)
	before, err := r.RuntimeEvents("docker", nil)
	require.NoError(t, err)
	for _, target := range []string{"UPDATE OF commands ON sandbox_sessions", "UPDATE OF expires_at ON sandboxes", "INSERT ON event_feed"} {
		require.NoError(t, r.db.Exec(`CREATE TRIGGER reject BEFORE `+target+` BEGIN SELECT RAISE(ABORT,'read only'); END`).Error)
		switch target {
		case "UPDATE OF commands ON sandbox_sessions":
			require.ErrorContains(t, r.RecordDirectExit(row.ID, now, now, 5), "read only")
		case "UPDATE OF expires_at ON sandboxes":
			require.ErrorContains(t, r.SetDeadline(row.NativeID, "docker", new(now.Add(time.Minute))), "read only")
		default:
			require.ErrorContains(t, r.DeleteSandbox(row.ID), "read only")
		}
		require.NoError(t, r.db.Exec("DROP TRIGGER reject").Error)
	}
	select {
	case <-before.Changed:
		t.Fatal("rolled back writes woke subscribers")
	default:
	}
	m, err := r.Metadata(row.ID)
	require.NoError(t, err)
	require.Zero(t, m.Activity.Commands)
	h, err := r.Events("docker", row.ID)
	require.NoError(t, err)
	require.Len(t, h.Events, 1)
	require.Zero(t, h.Sessions[0].Commands)
	require.Equal(t, row.ExpiresAt.UnixMilli(), h.Events[0].ExpiresAt.UnixMilli())
}

func TestRestartCanRecoverAfterHistoryWriteFailure(t *testing.T) {
	r := executionRepo(t, ":memory:")
	row := publishTestOwner(t, r, "app", time.Now())
	op, err := r.BeginOperation("docker", row.NativeID, "restart", row.ExpiresAt)
	require.NoError(t, err)
	require.NoError(t, r.RecordRetry(*op, sandbox.ErrNotFound))
	for _, column := range []string{"previous_boot", "deadline_ms", "sampled_ms", "ended_ms", "session_id"} {
		table, boot := "sandbox_metadata", "after"
		switch column {
		case "previous_boot":
			table = "operations"
		case "deadline_ms":
			boot = "before"
		case "sampled_ms", "ended_ms":
			table = "sandbox_sessions"
		}
		require.NoError(t, r.db.Exec(`CREATE TRIGGER reject BEFORE UPDATE OF `+column+` ON `+table+` BEGIN SELECT RAISE(ABORT,'disk full'); END`).Error)
		if column == "previous_boot" {
			require.ErrorContains(t, r.RememberBoot(op, "before"), "disk full")
			require.Empty(t, op.PreviousBoot)
			require.NoError(t, r.db.Exec("DROP TRIGGER reject").Error)
			require.NoError(t, r.RememberBoot(op, "before"))
			require.ErrorIs(t, r.RememberBoot(op, "different"), sandbox.ErrConflict)
			op.FinalSample = &UsageSample{SessionID: 1, At: time.Now(), Stats: sandbox.Stats{Memory: sandbox.MemoryUsage{Limit: 512, Usage: 16}}}
			continue
		}
		require.ErrorContains(t, r.RecoverLaunch(*op, nil, row.ExpiresAt, boot), "disk full")
		require.NoError(t, r.db.Exec("DROP TRIGGER reject").Error)
		h, err := r.Events("docker", row.ID)
		require.NoError(t, err)
		require.Equal(t, "not_found", h.Pending.LastErrorCode)
		require.Len(t, h.Sessions, 1)
		require.Nil(t, h.Sessions[0].EndedAt)
		require.Nil(t, h.Sessions[0].SampledAt)
	}
	require.NoError(t, r.RecoverLaunch(*op, nil, row.ExpiresAt, "after"))
	h, err := r.Events("docker", row.ID)
	require.NoError(t, err)
	require.Len(t, h.Sessions, 2)
	require.Nil(t, h.Pending)
	require.EqualValues(t, 16, *h.Sessions[0].PeakMemoryBytes)
}

func TestBoundedSessionAndReplayWindows(t *testing.T) {
	r := executionRepo(t, ":memory:")
	now := time.Now()
	row := publishTestOwner(t, r, "app", now)
	for i := range 130 {
		require.NoError(t, recordTransition(r.db, Operation{PublicID: row.ID, Kind: "restart"}, now.Add(time.Duration(i)*time.Second), true, false))
	}
	other := publishTestOwner(t, r, "busy", now)
	for i := range 4097 {
		require.NoError(t, appendEvent(r.db, other.ID, "renewed", fmt.Sprint(i), now, nil, ""))
	}
	var count, first, last int
	require.NoError(t, r.db.Raw(`SELECT count(*),min(id),max(id) FROM event_feed`).Row().Scan(&count, &first, &last))
	require.Equal(t, []int{4096, 4, 4099}, []int{count, first, last})
	h, err := r.Events("docker", row.ID)
	require.NoError(t, err)
	require.Len(t, h.Sessions, 128)
	require.EqualValues(t, 4, h.Sessions[0].ID)
	require.Len(t, h.Events, 1)
	_, err = r.RuntimeEvents("docker", new(int64(2)))
	require.ErrorIs(t, err, sandbox.ErrEventCursor)
	page, err := r.RuntimeEvents("docker", new(int64(3)))
	require.NoError(t, err)
	require.True(t, page.More)
	require.Len(t, page.Events, 128)
	require.EqualValues(t, 4, page.Events[0].ID)
	page, err = r.RuntimeEvents("docker", nil)
	require.NoError(t, err)
	require.Len(t, page.Events, 128)
	require.EqualValues(t, 4099, page.Events[127].ID)
	_, err = r.RuntimeEvents("docker", new(int64(4100)))
	require.ErrorIs(t, err, sandbox.ErrEventCursor)
}

func TestExpiryRechecksDeadlineAndReplay(t *testing.T) {
	r := executionRepo(t, ":memory:")
	now := time.Now().UTC().Truncate(time.Millisecond)
	row := publishTestOwner(t, r, "app", now)
	at, changed, err := r.NextWarning("docker")
	require.NoError(t, err)
	require.True(t, at.Equal(now.Add(59*time.Minute)))
	before, err := r.RuntimeEvents("docker", nil)
	require.NoError(t, err)
	require.NoError(t, r.db.Exec(`CREATE TRIGGER reject_renewal BEFORE INSERT ON event_feed BEGIN SELECT RAISE(ABORT,'reject'); END`).Error)
	require.Error(t, r.SetDeadline(row.NativeID, "docker", &now))
	select {
	case <-before.Changed:
		t.Fatal("rollback published")
	default:
	}
	require.NoError(t, r.db.Exec("DROP TRIGGER reject_renewal").Error)
	next := now.Add(2 * time.Hour)
	require.NoError(t, r.NativeView().WithContext(t.Context()).SetDeadline(row.NativeID, "docker", &next))
	for _, ch := range []<-chan struct{}{changed, before.Changed} {
		select {
		case <-ch:
		default:
			t.Fatal("commit did not wake readers")
		}
	}
	require.NoError(t, r.WarnExpiring("docker", at))
	for range 2 {
		require.NoError(t, r.WarnExpiring("docker", next.Add(-time.Second)))
	}
	after := int64(1)
	page, err := r.RuntimeEvents("docker", &after)
	require.NoError(t, err)
	require.Len(t, page.Events, 2)
	require.Equal(t, "renewed", page.Events[0].Type)
	require.Equal(t, "expiring", page.Events[1].Type)
	require.False(t, page.Events[1].Obsolete)
	require.Equal(t, next, *page.Events[1].ExpiresAt)
	require.NoError(t, r.SetDeadline(row.NativeID, "docker", &now))
	require.NoError(t, r.WarnExpiring("docker", now))
	page, err = r.RuntimeEvents("docker", &after)
	require.NoError(t, err)
	require.Len(t, page.Events, 3)
	require.True(t, page.Events[1].Obsolete)
	at, _, err = r.NextWarning("docker")
	require.NoError(t, err)
	require.True(t, at.IsZero())
	page, err = r.RuntimeEvents("container", nil)
	require.NoError(t, err)
	require.Empty(t, page.Events)
}

func TestBoundedEventHistoryAndRetryDiagnostics(t *testing.T) {
	r := executionRepo(t, ":memory:")
	now := time.Now()
	idle := now.Add(time.Hour)
	row := Sandbox{ID: "public", NativeID: "native", RuntimeKind: "docker", Isolation: "default", AttemptToken: "owner",
		Security: testsupport.CompatiblePolicy(), Warm: true, Ephemeral: true, ExpiresAt: &idle}
	require.NoError(t, r.CreateOwnership(row))
	_, err := r.Events("docker", row.ID)
	require.ErrorIs(t, err, sandbox.ErrNotFound)
	row.Publication = &sandbox.Publication{Started: now, TTL: time.Minute}
	require.NoError(t, r.ClaimWarm(row, false, now, now.Add(time.Minute)))
	for range 130 {
		require.NoError(t, r.SetDeadline(row.NativeID, "docker", &idle))
	}
	op, err := r.BeginStop("docker", row.NativeID, "stop")
	require.NoError(t, err)
	require.NoError(t, r.ObserveRunning(op))
	stale := *op
	stale.Token = "replacement"
	require.NoError(t, r.RecordRetry(stale, sandbox.ErrConflict))
	require.NoError(t, r.RecordRetry(*op, context.Canceled))
	require.NoError(t, r.RecordRetry(*op, context.DeadlineExceeded))
	require.NoError(t, r.RecordRetry(*op, errors.New("private native diagnostic")))
	summary, err := r.RecoverySummary("docker")
	require.NoError(t, err)
	require.Equal(t, 1, summary.Pending)
	require.Equal(t, 1, summary.Retrying)
	h, err := r.Events("docker", row.ID)
	require.NoError(t, err)
	require.Len(t, h.Events, 128)
	require.EqualValues(t, 4, h.Events[0].ID)
	require.EqualValues(t, 131, h.Events[127].ID)
	require.Equal(t, "renewed", h.Events[127].Type)
	require.Equal(t, 2, h.Pending.RetryCount)
	require.NotNil(t, h.Pending.LastAttemptAt)
	require.Equal(t, "recovery_failed", h.Pending.LastErrorCode)
	_, err = r.Events("container", row.ID)
	require.ErrorIs(t, err, sandbox.ErrNotFound)
	require.NoError(t, r.db.Exec(`CREATE TRIGGER reject_event BEFORE INSERT ON sandbox_events
		BEGIN SELECT RAISE(ABORT, 'event rejected'); END`).Error)
	require.ErrorContains(t, r.CompleteOperation(*op, nil, nil), "event rejected")
	m, err := r.Metadata(row.ID)
	require.NoError(t, err)
	require.Nil(t, m.LastStoppedAt)
	require.NoError(t, r.db.Exec("DROP TRIGGER reject_event").Error)
	require.NoError(t, r.CompleteOperation(*op, nil, nil))
	h, err = r.Events("docker", row.ID)
	require.NoError(t, err)
	require.Nil(t, h.Pending)
	require.Len(t, h.Events, 128)
	require.Equal(t, "stopped", h.Events[127].Type)
	require.NoError(t, r.DeleteSandbox(row.ID))
	_, err = r.Events("docker", row.ID)
	require.ErrorIs(t, err, sandbox.ErrNotFound)
}
