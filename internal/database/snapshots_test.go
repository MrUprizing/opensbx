package database

import (
	"context"
	"testing"
	"time"

	"opensbx/internal/sandbox"

	"github.com/stretchr/testify/require"
)

func TestSnapshotPublicationAndCleanup(t *testing.T) {
	r := executionRepo(t, ":memory:")
	row := Snapshot{ID: "first", Name: "base", SandboxID: "owner", CreatedAt: time.Now().UTC(),
		Platform: sandbox.Platform{OS: "linux", Architecture: "arm64"}, Security: sandbox.SecurityPolicy{Version: 1}}
	require.NoError(t, r.ReserveSnapshot(&row))
	require.ErrorIs(t, r.ReserveSnapshot(&Snapshot{ID: "second", Name: row.Name}), sandbox.ErrSnapshotConflict)
	require.ErrorIs(t, r.ReserveSnapshot(&Snapshot{ID: row.ID, Name: "other"}), sandbox.ErrSnapshotConflict)
	_, err := r.FindSnapshot(row.Name)
	require.ErrorIs(t, err, sandbox.ErrSnapshotNotFound)
	pending, err := r.Snapshots(false)
	require.NoError(t, err)
	require.Equal(t, []Snapshot{row}, pending)

	// Capture supplies only the artifact fields; it cannot replace the reservation.
	row.Digest, row.Size = "sha256:artifact", 4096
	row.Resources = sandbox.ResourceLimits{MemoryMB: 512, CPUs: 0.5}
	captured := row
	captured.Name, captured.SandboxID = "renamed", "other"
	require.NoError(t, r.PublishSnapshot(captured))
	require.ErrorIs(t, r.PublishSnapshot(Snapshot{ID: row.ID}), sandbox.ErrSnapshotConflict)
	require.NoError(t, r.ForgetSnapshot(row.ID))
	row.Ready = true
	for _, ref := range []string{row.ID, row.Name} {
		got, err := r.FindSnapshot(ref)
		require.NoError(t, err)
		require.Equal(t, row, got)
	}
	newer := Snapshot{ID: "second", Name: "next", CreatedAt: row.CreatedAt.Add(time.Hour)}
	require.NoError(t, r.ReserveSnapshot(&newer))
	require.NoError(t, r.PublishSnapshot(newer))
	newer.Ready = true
	ready, err := r.Snapshots(true)
	require.NoError(t, err)
	require.Equal(t, []Snapshot{newer, row}, ready)

	require.NoError(t, r.UnpublishSnapshot(row.ID))
	require.ErrorIs(t, r.UnpublishSnapshot(row.ID), sandbox.ErrSnapshotNotFound)
	_, err = r.FindSnapshot(row.ID)
	require.ErrorIs(t, err, sandbox.ErrSnapshotNotFound)
	replacement := &Snapshot{ID: "replacement", Name: row.Name}
	require.ErrorIs(t, r.ReserveSnapshot(replacement), sandbox.ErrSnapshotConflict)
	require.NoError(t, r.ForgetSnapshot(row.ID))
	require.NoError(t, r.ReserveSnapshot(replacement))
}

func TestSnapshotCancellationIsNotAConflictOrMiss(t *testing.T) {
	r := executionRepo(t, ":memory:")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	r = r.WithContext(ctx)
	row := Snapshot{ID: "snapshot", Name: "base"}
	require.ErrorIs(t, r.ReserveSnapshot(&row), context.Canceled)
	require.ErrorIs(t, r.PublishSnapshot(row), context.Canceled)
	require.ErrorIs(t, r.UnpublishSnapshot(row.ID), context.Canceled)
	_, err := r.FindSnapshot(row.Name)
	require.ErrorIs(t, err, context.Canceled)
}

func TestSnapshotEventCommitsOnlyWithPublication(t *testing.T) {
	r := executionRepo(t, ":memory:")
	owner := publishTestOwner(t, r, "app", time.Now())
	row := Snapshot{ID: "snap", SandboxID: owner.ID, CreatedAt: time.Now()}
	require.NoError(t, r.ReserveSnapshot(&row))
	for _, target := range []string{"UPDATE ON snapshots", "INSERT ON event_feed"} {
		require.NoError(t, r.db.Exec("CREATE TRIGGER reject BEFORE "+target+" BEGIN SELECT RAISE(ABORT,'disk full'); END").Error)
		require.ErrorContains(t, r.PublishSnapshot(row), "disk full")
		require.NoError(t, r.db.Exec("DROP TRIGGER reject").Error)
		_, err := r.FindSnapshot(row.ID)
		require.ErrorIs(t, err, sandbox.ErrSnapshotNotFound)
	}
	require.NoError(t, r.PublishSnapshot(row))
	h, err := r.Events("docker", owner.ID)
	require.NoError(t, err)
	require.Len(t, h.Events, 2)
	require.Equal(t, row.ID, h.Events[1].SnapshotID)
}
