package database

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"opensbx/internal/sandbox"
	"opensbx/internal/testsupport"
)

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
