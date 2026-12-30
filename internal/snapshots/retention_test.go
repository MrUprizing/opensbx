package snapshots

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"opensbx/internal/database"
	"opensbx/internal/sandbox"

	"github.com/stretchr/testify/require"
)

func TestRetentionOrderAndScope(t *testing.T) {
	now := time.Now()
	rows := []database.Snapshot{
		{ID: "manual", Trigger: "manual", SandboxID: "a", Size: 1024, ExpiresAt: &now},
		{ID: "new", Trigger: "stop", SandboxID: "a", Size: 10, KeepLast: 1},
		{ID: "old", Trigger: "ttl", SandboxID: "a", Size: 10, KeepLast: 1},
		{ID: "expired", Trigger: "stop", SandboxID: "a", Size: 10, KeepLast: 1, ExpiresAt: &now},
		{ID: "other", Trigger: "ttl", SandboxID: "b", Size: 10, KeepLast: 1},
		{ID: "protected", Trigger: "ttl", SandboxID: "c", Size: 10, ExpiresAt: &now},
	}
	plan := retentionPlan(rows, map[string]string{"protected": "in-use"}, now, 20)
	require.EqualValues(t, 50, plan.UsedBytes)
	require.EqualValues(t, 30, plan.ReclaimableBytes)
	require.Zero(t, plan.OverBudgetBytes)
	require.Equal(t, []sandbox.PruneItem{
		{ID: "old", SandboxID: "a", Size: 10, Reason: "keep-last"},
		{ID: "expired", SandboxID: "a", Size: 10, Reason: "expired"},
		{ID: "other", SandboxID: "b", Size: 10, Reason: "budget"},
	}, plan.Candidates)
	require.Equal(t, []sandbox.PruneItem{{ID: "protected", SandboxID: "c", Size: 10, Reason: "in-use"}}, plan.Protected)
}

func captureAutomatic(t *testing.T, s *Store) sandbox.Snapshot {
	t.Helper()
	queueCapture(t, s, "stop")
	more, err := s.processNext(t.Context(), time.Now())
	require.NoError(t, err)
	require.True(t, more)
	row, err := s.repo.FindByID("source")
	require.NoError(t, err)
	require.Equal(t, "ready", row.SnapshotStatus)
	snap, err := s.Get(t.Context(), string(row.LastSnapshotID))
	require.NoError(t, err)
	return snap
}

func TestRetentionPublishesAndPrunesUnderRestorePin(t *testing.T) {
	s, ctx := newStore(t), t.Context()
	manual, _, err := s.Capture(ctx, "source", "manual", nil)
	require.NoError(t, err)
	first := captureAutomatic(t, s)
	second := captureAutomatic(t, s)
	var third sandbox.Snapshot
	_, err = s.Restore(ctx, string(first.ID), func(sandbox.Snapshot, sandbox.Image, string) (sandbox.Created, error) {
		third = captureAutomatic(t, s)
		plan, err := s.Prune(ctx, false)
		require.NoError(t, err)
		require.Empty(t, plan.Candidates)
		require.Len(t, plan.Protected, 1)
		require.Equal(t, first.ID, plan.Protected[0].ID)
		return sandbox.Created{}, nil
	})
	require.NoError(t, err)
	preview, err := s.Prune(ctx, true)
	require.NoError(t, err)
	require.Equal(t, first.Size, preview.ReclaimableBytes)
	_, err = s.Get(ctx, string(first.ID))
	require.NoError(t, err)
	dir := filepath.Join(s.dir, string(first.ID))
	require.DirExists(t, dir)
	applied, err := s.Prune(ctx, false)
	require.NoError(t, err)
	require.Equal(t, preview.Candidates, applied.Candidates)
	require.NoDirExists(t, dir)
	s.budget = third.Size
	applied, err = s.Prune(ctx, false)
	require.NoError(t, err)
	require.Equal(t, []sandbox.PruneItem{{ID: second.ID, SandboxID: "source", Size: second.Size, Reason: "budget"}}, applied.Candidates)
	all, err := s.List(ctx)
	require.NoError(t, err)
	require.ElementsMatch(t, []sandbox.Snapshot{third, manual}, all)
}

func TestBudgetFailureKeepsPreviousCopy(t *testing.T) {
	s, ctx := newStore(t), t.Context()
	first := captureAutomatic(t, s)
	s.budget = first.Size - 1
	queueCapture(t, s, "ttl")
	for _, status := range []string{"pending", "failed"} {
		row, err := s.repo.FindByID("source")
		require.NoError(t, err)
		require.Equal(t, status, row.SnapshotStatus)
		report, err := s.Prune(ctx, false)
		require.NoError(t, err)
		require.EqualValues(t, 1, report.OverBudgetBytes)
		require.Empty(t, report.Candidates)
		require.Equal(t, "last-valid", report.Protected[0].Reason)
		_, err = s.processNext(ctx, time.Now())
		require.NoError(t, err)
	}
	items, err := s.List(ctx)
	require.NoError(t, err)
	require.Equal(t, []sandbox.Snapshot{first}, items)
	entries, err := os.ReadDir(s.dir)
	require.NoError(t, err)
	require.Len(t, entries, 1)
	s.budget = first.Size
	replacement := captureAutomatic(t, s)
	items, err = s.List(ctx)
	require.NoError(t, err)
	require.Equal(t, []sandbox.Snapshot{replacement}, items)
}

func TestWorkerStartupPrunesOrphanOverBudget(t *testing.T) {
	s := newStore(t)
	snap := captureAutomatic(t, s)
	require.NoError(t, s.repo.Delete("source"))
	s.budget = 1
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); s.Run(ctx) }()
	defer func() { cancel(); <-done }()
	require.Eventually(t, func() bool {
		_, err := os.Stat(filepath.Join(s.dir, string(snap.ID)))
		return os.IsNotExist(err)
	}, 5*time.Second, 10*time.Millisecond)
}

func TestRetentionDefersFailedFilesystemCleanup(t *testing.T) {
	s, ctx := newStore(t), t.Context()
	snap := captureAutomatic(t, s)
	s.budget = 1
	dir := s.dir
	s.dir += "\x00"
	report, err := s.Prune(ctx, false)
	require.NoError(t, err)
	require.Equal(t, []sandbox.SnapshotID{snap.ID}, report.Deferred)
	_, err = s.Get(ctx, string(snap.ID))
	require.ErrorIs(t, err, sandbox.ErrSnapshotNotFound)
	_, err = Open(ctx, dir, s.repo, s.images, s.caps, s.exporter, s.budget)
	require.NoError(t, err)
	require.NoDirExists(t, filepath.Join(dir, string(snap.ID)))
}
