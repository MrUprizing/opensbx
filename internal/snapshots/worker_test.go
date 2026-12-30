package snapshots

import (
	"context"
	"errors"
	"io"
	"testing"
	"time"

	"opensbx/internal/database"
	"opensbx/internal/sandbox"

	"github.com/stretchr/testify/require"
)

func queueCapture(t *testing.T, s *Store, trigger string) database.Sandbox {
	t.Helper()
	row, err := s.repo.FindByID("source")
	require.NoError(t, err)
	row.SnapshotPolicy = sandbox.SnapshotPolicy{OnStop: true, Expiration: time.Hour, KeepLast: 2}
	require.NoError(t, s.repo.Save(*row))
	op, err := s.repo.BeginStop("docker", "source", trigger)
	require.NoError(t, err)
	require.NoError(t, s.repo.ObserveRunning(op))
	// A shutdown retry must retain both the original cause and evidence.
	retry, err := s.repo.BeginStop("docker", "source", "")
	require.NoError(t, err)
	require.Equal(t, op, retry)
	require.NoError(t, s.repo.CompleteOperation(*retry, nil, nil))
	job, err := s.repo.NextCapture("docker", time.Now())
	require.NoError(t, err)
	require.NotNil(t, job)
	require.Equal(t, trigger, job.SnapshotTrigger)
	return *job
}

func TestCaptureRecoveryAndGenerationFence(t *testing.T) {
	s, ctx := newStore(t), t.Context()
	job := queueCapture(t, s, "ttl")
	for _, kind := range []string{"start", "restart", "stop", "delete"} {
		_, err := s.repo.BeginOperation("docker", "source", kind, nil)
		require.ErrorIs(t, err, sandbox.ErrSnapshotConflict)
	}
	require.ErrorIs(t, s.repo.SetDeadline("source", "docker", nil), sandbox.ErrSnapshotConflict)
	require.ErrorIs(t, s.repo.PublishCapture(job, database.Snapshot{ID: "missing"}), sandbox.ErrSnapshotConflict)
	// Cancellation does not retire the pending job, even if export started.
	cancelled, cancel := context.WithCancel(ctx)
	s.exporter = exportFunc(func(context.Context, sandbox.SandboxID, io.Writer) (sandbox.ResourceLimits, error) {
		cancel()
		return sandbox.ResourceLimits{}, context.Canceled
	})
	_, err := s.processNext(cancelled, time.Now())
	require.ErrorIs(t, err, context.Canceled)
	s, err = Open(ctx, s.dir, s.repo, s.images, s.caps, exportFunc(rootFS), s.budget)
	require.NoError(t, err)
	for _, want := range []bool{true, false} {
		more, err := s.processNext(ctx, time.Now())
		require.NoError(t, err)
		require.Equal(t, want, more)
	}
	all, err := s.List(ctx)
	require.NoError(t, err)
	require.Len(t, all, 1)
	got := all[0]
	require.Equal(t, "ttl", got.Trigger)
	require.Equal(t, job.Generation, got.SourceGeneration)
	require.Equal(t, 2, got.KeepLast)
	require.Equal(t, got.CreatedAt.Add(time.Hour), *got.ExpiresAt)
	require.ErrorIs(t, s.repo.FailCapture(job, "stale", nil), sandbox.ErrSnapshotConflict)
	owner, err := s.repo.FindByID(job.ID)
	require.NoError(t, err)
	require.Equal(t, "ready", owner.SnapshotStatus)
	require.Equal(t, got.ID, owner.LastSnapshotID)
}

func TestAutomaticCaptureFailureIsBounded(t *testing.T) {
	s, ctx := newStore(t), t.Context()
	queueCapture(t, s, "stop")
	for range cap(s.slots) {
		s.slots <- struct{}{}
	}
	more, err := s.processNext(ctx, time.Now())
	require.NoError(t, err)
	require.False(t, more)
	for range cap(s.slots) {
		<-s.slots
	}
	s.exporter = exportFunc(func(context.Context, sandbox.SandboxID, io.Writer) (sandbox.ResourceLimits, error) {
		return sandbox.ResourceLimits{}, errors.New("private path")
	})
	for attempt := range 4 {
		more, err = s.processNext(ctx, time.Now().Add(time.Minute))
		require.NoError(t, err)
		require.True(t, more)
		owner, err := s.repo.FindByID("source")
		require.NoError(t, err)
		require.Equal(t, attempt+1, owner.SnapshotAttempts)
		require.Equal(t, "capture failed", owner.SnapshotError)
		require.Equal(t, attempt == 3, owner.SnapshotStatus == "failed")
	}
	_, err = s.repo.BeginOperation("docker", "source", "delete", nil)
	require.NoError(t, err)
	rows, err := s.repo.Snapshots(false)
	require.NoError(t, err)
	require.Empty(t, rows)
}
