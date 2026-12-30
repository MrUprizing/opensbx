package snapshots

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"opensbx/internal/database"
	"opensbx/internal/images"
	"opensbx/internal/sandbox"
	"opensbx/internal/testsupport"

	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

type exportFunc func(context.Context, sandbox.SandboxID, io.Writer) (sandbox.ResourceLimits, error)

func (f exportFunc) ExportRootFS(ctx context.Context, id sandbox.SandboxID, dst io.Writer) (sandbox.ResourceLimits, error) {
	return f(ctx, id, dst)
}

func rootFS(_ context.Context, _ sandbox.SandboxID, dst io.Writer) (sandbox.ResourceLimits, error) {
	tw := tar.NewWriter(dst)
	data := []byte{0, 255, 0, 7}
	if err := tw.WriteHeader(&tar.Header{Name: "work/bin", Size: int64(len(data)), Mode: 0751, Uid: 1024}); err != nil {
		return sandbox.ResourceLimits{}, err
	}
	if _, err := tw.Write(data); err != nil {
		return sandbox.ResourceLimits{}, err
	}
	return sandbox.ResourceLimits{CPUs: 0.5, MemoryMB: 512}, tw.Close()
}

func newStore(t *testing.T) *Store {
	t.Helper()
	store, _ := storeWithDB(t)
	return store
}

func storeWithDB(t *testing.T) (*Store, *gorm.DB) {
	t.Helper()
	ctx := t.Context()
	dir := t.TempDir()
	db := database.New(filepath.Join(dir, "test.db"))
	pool, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { pool.Close() })
	repo := database.NewRepository(db)
	catalog, err := images.Open(dir)
	require.NoError(t, err)
	archive, platform := testsupport.OCIArchive(t)
	const ref = "localhost/base:v1"
	require.NoError(t, catalog.Import(ctx, archive, ref, platform))
	artifact, err := catalog.Resolve(ctx, ref, platform)
	require.NoError(t, err)
	require.NoError(t, repo.CreateOwnership(database.Sandbox{NativeID: "source", AttemptToken: "source", Isolation: "default", ID: "source", RuntimeKind: "docker",
		ImageManifest: artifact.Manifest.Digest.String(), Security: &sandbox.SecurityPolicy{Version: 1, Profile: "compatible", Network: "none"}}))
	require.NoError(t, catalog.Remove(ctx, ref, false))
	store, err := Open(ctx, filepath.Join(dir, "snapshots"), repo, catalog, sandbox.Capabilities{Runtime: "docker",
		Platform: sandbox.Platform{OS: platform.OS, Architecture: platform.Architecture}}, exportFunc(rootFS), 10<<30)
	require.NoError(t, err)
	return store, db
}

func TestSnapshotIndependentOfSourceAndCatalog(t *testing.T) {
	s, ctx := newStore(t), t.Context()
	item, _, err := s.Capture(ctx, "source", "base", nil)
	require.NoError(t, err)
	_, _, err = s.Capture(ctx, "source", "base", nil)
	require.ErrorIs(t, err, sandbox.ErrSnapshotConflict)
	require.NoError(t, s.repo.Delete("source"))
	_, err = s.images.ResolveImage(ctx, item.Digest, item.Platform)
	require.ErrorIs(t, err, sandbox.ErrImageNotFound)
	_, err = s.Restore(ctx, "base", func(got sandbox.Snapshot, img sandbox.Image, base string) (sandbox.Created, error) {
		require.Equal(t, item.Resources, got.Resources)
		require.Equal(t, "none", got.Security.Network)
		require.NotEmpty(t, base)
		require.ErrorIs(t, s.Delete(ctx, string(item.ID)), sandbox.ErrSnapshotConflict)
		layers, err := img.Content.Layers()
		require.NoError(t, err)
		require.Len(t, layers, 1)
		r, err := layers[0].Uncompressed()
		require.NoError(t, err)
		defer r.Close()
		tr := tar.NewReader(r)
		h, err := tr.Next()
		require.NoError(t, err)
		require.Equal(t, 1024, h.Uid)
		require.EqualValues(t, 0751, h.Mode)
		data, err := io.ReadAll(tr)
		require.NoError(t, err)
		require.Equal(t, []byte{0, 255, 0, 7}, data)
		return sandbox.Created{ID: "restored"}, nil
	})
	require.NoError(t, err)
	dir := filepath.Join(s.dir, string(item.ID))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "blobs", "sha256", strings.TrimPrefix(item.Digest, "sha256:")), []byte("corrupt"), 0600))
	_, err = s.Restore(ctx, "base", nil)
	require.ErrorContains(t, err, "verification failed")
	require.NoError(t, s.Delete(ctx, "base"))
	require.NoDirExists(t, dir)
}

func TestCrashRecoveryAndFailedClone(t *testing.T) {
	s, ctx := newStore(t), t.Context()
	live, _, err := s.Capture(ctx, "source", "live", nil)
	require.NoError(t, err)
	removed, _, err := s.Capture(ctx, "source", "removed", nil)
	require.NoError(t, err)
	require.NoError(t, s.repo.UnpublishSnapshot(string(removed.ID)))
	orphan := "snap-" + strings.Repeat("0", 32)
	require.NoError(t, s.repo.ReserveSnapshot(&database.Snapshot{ID: orphan, Name: "orphan"}))
	require.NoError(t, os.Mkdir(filepath.Join(s.dir, orphan), 0700))
	s, err = Open(ctx, s.dir, s.repo, s.images, s.caps, s.exporter, s.budget)
	require.NoError(t, err)
	require.NoDirExists(t, filepath.Join(s.dir, orphan))
	require.NoDirExists(t, filepath.Join(s.dir, string(removed.ID)))
	require.DirExists(t, filepath.Join(s.dir, string(live.ID)))
	_, _, err = s.Capture(ctx, "source", "", func(sandbox.Snapshot, sandbox.Image, string) (sandbox.Created, error) {
		return sandbox.Created{}, errors.New("creation failed")
	})
	require.ErrorContains(t, err, "creation failed")
	s.exporter = exportFunc(func(_ context.Context, _ sandbox.SandboxID, w io.Writer) (sandbox.ResourceLimits, error) {
		_, _ = io.Copy(w, bytes.NewReader([]byte("truncated")))
		return sandbox.ResourceLimits{}, io.ErrUnexpectedEOF
	})
	_, _, err = s.Capture(ctx, "source", "failed", nil)
	require.Error(t, err)
	entries, err := os.ReadDir(s.dir)
	require.NoError(t, err)
	require.Len(t, entries, 1)
	pending, err := s.repo.Snapshots(false)
	require.NoError(t, err)
	require.Empty(t, pending)
}

func TestCloneCleanupFailurePreservesCreationOutcome(t *testing.T) {
	createErr := errors.New("creation failed")
	for _, tc := range []struct {
		name string
		err  error
	}{{"created", nil}, {"failed", createErr}} {
		t.Run(tc.name, func(t *testing.T) {
			s, ctx := newStore(t), t.Context()
			dir := s.dir
			snap, created, err := s.Capture(ctx, "source", "", func(sandbox.Snapshot, sandbox.Image, string) (sandbox.Created, error) {
				// Fail RemoveAll after export, independent of OS and permissions.
				s.dir = dir + "\x00"
				if tc.err != nil {
					return sandbox.Created{}, tc.err
				}
				return sandbox.Created{ID: "clone"}, nil
			})
			if tc.err == nil {
				require.NoError(t, err)
				require.Equal(t, sandbox.SandboxID("clone"), created.ID)
			} else {
				require.ErrorIs(t, err, createErr)
				var pathErr *os.PathError
				require.ErrorAs(t, err, &pathErr)
			}
			pending, err := s.repo.Snapshots(false)
			require.NoError(t, err)
			require.Len(t, pending, 1)
			require.Equal(t, string(snap.ID), pending[0].ID)
			stage := filepath.Join(dir, string(snap.ID))
			require.DirExists(t, stage)
			_, err = Open(ctx, dir, s.repo, s.images, s.caps, s.exporter, s.budget)
			require.NoError(t, err)
			require.NoDirExists(t, stage)
			pending, err = s.repo.Snapshots(false)
			require.NoError(t, err)
			require.Empty(t, pending)
		})
	}
}

func TestCaptureBoundAndCancellation(t *testing.T) {
	s := newStore(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	entered := make(chan struct{}, 2)
	s.exporter = exportFunc(func(ctx context.Context, _ sandbox.SandboxID, _ io.Writer) (sandbox.ResourceLimits, error) {
		entered <- struct{}{}
		<-ctx.Done()
		return sandbox.ResourceLimits{}, ctx.Err()
	})
	var wg sync.WaitGroup
	for range 2 {
		wg.Go(func() {
			_, _, err := s.Capture(ctx, "source", "", nil)
			if !errors.Is(err, context.Canceled) {
				t.Errorf("capture error: %v", err)
			}
		})
	}
	<-entered
	<-entered
	_, _, err := s.Capture(ctx, "source", "", nil)
	require.ErrorIs(t, err, sandbox.ErrSnapshotBusy)
	cancel()
	wg.Wait()
	rows, err := s.repo.Snapshots(false)
	require.NoError(t, err)
	require.Empty(t, rows)
}
