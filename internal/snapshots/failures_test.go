package snapshots

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"opensbx/internal/database"
	"opensbx/internal/sandbox"

	"github.com/stretchr/testify/require"
)

func TestOpenRejectsInvalidPendingIdentityBeforeCleanup(t *testing.T) {
	s, ctx := newStore(t), t.Context()
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	_, err := Open(canceled, s.dir, s.repo, s.images, s.caps, s.exporter)
	require.ErrorIs(t, err, context.Canceled)

	sibling := filepath.Join(filepath.Dir(s.dir), "sibling")
	require.NoError(t, os.Mkdir(sibling, 0700))
	row := database.Snapshot{ID: "../sibling", Name: "pending"}
	require.NoError(t, s.repo.ReserveSnapshot(&row))
	_, err = Open(ctx, s.dir, s.repo, s.images, s.caps, s.exporter)
	require.ErrorContains(t, err, "invalid pending snapshot identity")
	require.DirExists(t, sibling)
	pending, err := s.repo.Snapshots(false)
	require.NoError(t, err)
	require.Len(t, pending, 1)
}

func TestCaptureRejectsInvalidNamesAndIneligibleSourcesBeforeExport(t *testing.T) {
	s, ctx := newStore(t), t.Context()
	s.exporter = exportFunc(func(context.Context, sandbox.SandboxID, io.Writer) (sandbox.ResourceLimits, error) {
		t.Error("unexpected export")
		return sandbox.ResourceLimits{}, sandbox.ErrUnsupported
	})
	for _, name := range []string{"../escape", "snap-" + strings.Repeat("a", 32), strings.Repeat("a", 65)} {
		_, _, err := s.Capture(ctx, "source", name, nil)
		require.ErrorIs(t, err, sandbox.ErrInvalidInput)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	_, _, err := s.Capture(canceled, "source", "", nil)
	require.ErrorIs(t, err, context.Canceled)
	_, _, err = s.Capture(ctx, "missing", "", nil)
	require.ErrorIs(t, err, sandbox.ErrNotFound)

	source, err := s.repo.FindByID("source")
	require.NoError(t, err)
	for _, tc := range []struct {
		name string
		edit func(*database.Sandbox)
		want error
	}{
		{"warm", func(row *database.Sandbox) { row.Warm = true }, sandbox.ErrNotFound},
		{"ephemeral", func(row *database.Sandbox) { row.Ephemeral = true }, sandbox.ErrSnapshotConflict},
		{"foreign", func(row *database.Sandbox) { row.RuntimeKind = "other" }, sandbox.ErrSnapshotConflict},
		{"legacy", func(row *database.Sandbox) { row.Security = nil }, sandbox.ErrSnapshotConflict},
		{"unmanaged", func(row *database.Sandbox) { row.ImageManifest = "" }, sandbox.ErrSnapshotConflict},
		{"missing base", func(row *database.Sandbox) { row.BaseManifest = "sha256:" + strings.Repeat("0", 64) }, sandbox.ErrUnsupported},
	} {
		t.Run(tc.name, func(t *testing.T) {
			row := *source
			tc.edit(&row)
			require.NoError(t, s.repo.Save(row))
			_, _, err := s.Capture(ctx, "source", "", nil)
			require.ErrorIs(t, err, tc.want)
		})
	}
	require.NoDirExists(t, s.dir)
}

func TestCaptureFailureReleasesReservationAndStagedFiles(t *testing.T) {
	s, ctx := newStore(t), t.Context()
	capture := func(t *testing.T, afterExport func(*sandbox.ResourceLimits) error) error {
		t.Helper()
		s.exporter = exportFunc(func(ctx context.Context, id sandbox.SandboxID, w io.Writer) (sandbox.ResourceLimits, error) {
			limits, err := rootFS(ctx, id, w)
			if err == nil {
				err = afterExport(&limits)
			}
			return limits, err
		})
		_, _, failure := s.Capture(ctx, "source", "retry", nil)
		_, err := s.Get(ctx, "retry")
		require.ErrorIs(t, err, sandbox.ErrSnapshotNotFound)
		pending, err := s.repo.Snapshots(false)
		require.NoError(t, err)
		require.Empty(t, pending)
		files, err := os.ReadDir(s.dir)
		require.NoError(t, err)
		require.Empty(t, files)
		return failure
	}
	t.Run("late export error", func(t *testing.T) {
		// The reader sees a complete archive and ordinary EOF, but
		// the exporter reported a non-nil terminal status.
		err := capture(t, func(*sandbox.ResourceLimits) error { return io.EOF })
		require.ErrorIs(t, err, io.EOF)
	})
	t.Run("incomplete limits", func(t *testing.T) {
		err := capture(t, func(limits *sandbox.ResourceLimits) error {
			limits.MemoryMB = 0
			return nil
		})
		require.ErrorContains(t, err, "incomplete snapshot resource limits")
	})
	t.Run("damaged layer", func(t *testing.T) {
		err := capture(t, func(*sandbox.ResourceLimits) error {
			// The pipe is still open, so the gzip header is on disk
			// but the layer has not yet been verified or published.
			files, err := filepath.Glob(filepath.Join(s.dir, "*", "blobs", "sha256", ".layer-*"))
			if err != nil || len(files) != 1 {
				return errors.New("expected one staged layer")
			}
			f, err := os.OpenFile(files[0], os.O_WRONLY, 0)
			if err != nil {
				return err
			}
			_, err = f.WriteAt([]byte{0}, 0)
			return errors.Join(err, f.Close())
		})
		require.ErrorContains(t, err, "digest or size mismatch")
	})
	t.Run("lost reservation", func(t *testing.T) {
		err := capture(t, func(*sandbox.ResourceLimits) error {
			rows, err := s.repo.Snapshots(false)
			if err != nil || len(rows) != 1 {
				return errors.New("expected one pending snapshot")
			}
			return s.repo.ForgetSnapshot(rows[0].ID)
		})
		require.ErrorIs(t, err, sandbox.ErrSnapshotConflict)
	})
	s.exporter = exportFunc(rootFS)
	_, _, err := s.Capture(ctx, "source", "retry", nil)
	require.NoError(t, err)
}

func TestIncompatibleSnapshotRemainsVisibleAndDeletable(t *testing.T) {
	s, ctx := newStore(t), t.Context()
	item, _, err := s.Capture(ctx, "source", "original", nil)
	require.NoError(t, err)
	id := string(item.ID)
	other := s.caps
	other.Platform.Architecture = "other"
	incompatible, err := Open(ctx, s.dir, s.repo, s.images, other, s.exporter)
	require.NoError(t, err)
	_, err = incompatible.Restore(ctx, id, nil)
	require.ErrorIs(t, err, sandbox.ErrUnsupported)
	list, err := incompatible.List(ctx)
	require.NoError(t, err)
	require.Equal(t, []sandbox.Snapshot{item}, list)
	got, err := incompatible.Get(ctx, id)
	require.NoError(t, err)
	require.Equal(t, item, got)
	require.NoError(t, incompatible.Delete(ctx, id))
	_, err = s.Restore(ctx, item.Name, nil)
	require.ErrorIs(t, err, sandbox.ErrSnapshotNotFound)
}

func TestRestorePinsByIdentityUntilLastCallerReturns(t *testing.T) {
	s, ctx := newStore(t), t.Context()
	item, _, err := s.Capture(ctx, "source", "original", nil)
	require.NoError(t, err)
	id := string(item.ID)
	createErr := errors.New("provision failed")
	_, err = s.Restore(ctx, item.Name, func(sandbox.Snapshot, sandbox.Image, string) (sandbox.Created, error) {
		_, err := s.Restore(ctx, id, func(sandbox.Snapshot, sandbox.Image, string) (sandbox.Created, error) {
			return sandbox.Created{}, createErr
		})
		require.ErrorIs(t, err, createErr)
		require.ErrorIs(t, s.Delete(ctx, id), sandbox.ErrSnapshotConflict)
		return sandbox.Created{}, createErr
	})
	require.ErrorIs(t, err, createErr)
	require.NoError(t, s.Delete(ctx, item.Name))
	list, err := s.List(ctx)
	require.NoError(t, err)
	require.Empty(t, list)
}
