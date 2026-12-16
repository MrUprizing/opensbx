package images

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/stretchr/testify/require"
	"opensbx/internal/sandbox"
	"opensbx/internal/testsupport"
)

type interruptedFile struct {
	io.Writer
	syncErr, closeErr error
	synced, closed    bool
}

func (f *interruptedFile) Sync() error {
	f.synced = true
	return f.syncErr
}

func (f *interruptedFile) Close() error {
	f.closed = true
	return f.closeErr
}

func TestPendingFileAlwaysClosesAndPreservesFirstFailure(t *testing.T) {
	failedWrite := errors.New("write failed")
	failedSync := errors.New("sync failed")
	failedClose := errors.New("close failed")
	for _, tc := range []struct {
		name              string
		write, sync, want error
	}{
		{"write", failedWrite, failedSync, failedWrite},
		{"sync", nil, failedSync, failedSync},
		{"close", nil, nil, failedClose},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &interruptedFile{Writer: io.Discard, syncErr: tc.sync, closeErr: failedClose}
			err := writePending(f, func(io.Writer) error { return tc.write })
			require.ErrorIs(t, err, tc.want)
			require.True(t, f.closed)
			require.Equal(t, tc.write == nil, f.synced)
		})
	}
}

func TestFailedReplacementCleansStageAndPreservesPreviousFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "catalog.json")
	require.NoError(t, atomicFile(path, []byte("previous")))
	err := replaceFile(path, ".pending-*", func(dst io.Writer) error {
		_, err := io.WriteString(dst, "partial")
		require.NoError(t, err)
		return io.ErrUnexpectedEOF
	})
	require.ErrorIs(t, err, io.ErrUnexpectedEOF)
	got, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, "previous", string(got))
	requireNoStaging(t, dir)
}

func TestStoreRejectsUnreadableMetadataAndNullReferences(t *testing.T) {
	for _, name := range []string{"oci-layout", "catalog.json", "index.json"} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "images", name)
			require.NoError(t, os.MkdirAll(path, 0700))
			_, err := Open(dir)
			require.ErrorAs(t, err, new(*os.PathError))
			require.DirExists(t, path)
		})
	}
	s, err := Open(t.TempDir())
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(s.dir, "catalog.json"), []byte(`{"references":null}`), 0600))
	_, err = s.List(t.Context())
	require.ErrorContains(t, err, "invalid image catalog")
}

func TestStoreMissingStagingDirectories(t *testing.T) {
	s, err := Open(t.TempDir())
	require.NoError(t, err)
	require.ErrorIs(t, s.publish(t.Context(), t.TempDir(), nil), os.ErrNotExist)
	require.NoError(t, os.RemoveAll(s.dir))
	require.ErrorIs(t, atomicFile(filepath.Join(s.dir, "index.json"), nil), os.ErrNotExist)
	require.ErrorIs(t, s.Import(t.Context(), "unused.tar", fixtureRef, v1.Platform{}), os.ErrNotExist)
	require.ErrorIs(t, s.Pull(t.Context(), fixtureRef, v1.Platform{}), os.ErrNotExist)
	require.NoDirExists(t, s.dir)
}

func TestFailedIndexCommitLeavesPreviousCatalogRecoverable(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir)
	require.NoError(t, err)
	archive, p := testsupport.OCIArchive(t)
	require.NoError(t, s.Import(t.Context(), archive, fixtureRef, p))
	index := filepath.Join(s.dir, "index.json")
	err = s.transaction(t.Context(), func(c *catalog) error {
		delete(c.References, fixtureRef)
		require.NoError(t, os.Remove(index))
		return os.Mkdir(index, 0700)
	}, true)
	require.ErrorAs(t, err, new(*os.PathError))
	require.NoError(t, os.Remove(index))
	reopened, err := Open(dir)
	require.NoError(t, err)
	items, err := reopened.List(t.Context())
	require.NoError(t, err)
	require.Len(t, items, 1)
	require.Equal(t, []string{fixtureRef}, items[0].Tags)
	requireNoStaging(t, s.dir)
}

func TestListOrdersDistinctRootsAndRejectsPartialResults(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir)
	require.NoError(t, err)
	archive, p := testsupport.OCIArchive(t)
	require.NoError(t, s.Import(t.Context(), archive, fixtureRef, p))
	other, _ := testsupport.OCIArchive(t)
	const ref = "registry.example/team/second:latest"
	require.NoError(t, s.Import(t.Context(), other, ref, p))
	items, err := s.List(t.Context())
	require.NoError(t, err)
	require.Len(t, items, 2)
	require.Less(t, string(items[0].ID), string(items[1].ID))
	a, err := s.Resolve(t.Context(), ref, p)
	require.NoError(t, err)
	path, err := blobPath(s.dir, a.Manifest.Digest)
	require.NoError(t, err)
	require.NoError(t, os.Remove(path))
	items, err = s.List(t.Context())
	require.ErrorIs(t, err, os.ErrNotExist)
	require.Empty(t, items)
	_, err = s.Inspect(t.Context(), fixtureRef, p)
	require.ErrorIs(t, err, os.ErrNotExist)
	require.ErrorIs(t, CLI(t.Context(), []string{"list"}, dir, io.Discard), os.ErrNotExist)
}

func TestCanceledListDoesNotWaitForBusyStore(t *testing.T) {
	s, err := Open(t.TempDir())
	require.NoError(t, err)
	s.mu.Lock()
	defer s.mu.Unlock()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = s.List(ctx)
	require.ErrorIs(t, err, context.Canceled)
}

func TestCanceledPublicationNeverExposesPartialGraph(t *testing.T) {
	for _, when := range []string{"before first blob", "between blobs"} {
		t.Run(when, func(t *testing.T) {
			s, err := Open(t.TempDir())
			require.NoError(t, err)
			stage := t.TempDir()
			require.NoError(t, os.MkdirAll(filepath.Join(stage, "blobs", "sha256"), 0700))
			root := storeBlob(t, stage, inlineBlob([]byte("root"), "application/octet-stream"))
			storeBlob(t, stage, inlineBlob([]byte("second"), "application/octet-stream"))
			// The transaction restores a missing layout index after acquiring
			// the lock. Interrupt publication there or once a blob has moved.
			index := filepath.Join(s.dir, "index.json")
			require.NoError(t, os.Remove(index))
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			dest := filepath.Join(s.dir, "blobs", "sha256")
			watch := checkpointContext{ctx, func() {
				if when == "before first blob" {
					if _, err := os.Stat(index); err == nil {
						cancel()
					}
				} else if files, err := os.ReadDir(dest); err == nil && len(files) > 0 {
					cancel()
				}
			}}
			err = s.publish(watch, stage, map[string]Entry{fixtureRef: {Root: root}})
			require.ErrorIs(t, err, context.Canceled)
			_, err = s.Resolve(t.Context(), fixtureRef, v1.Platform{})
			require.ErrorIs(t, err, sandbox.ErrImageNotFound)
			require.NoFileExists(t, filepath.Join(s.dir, "catalog.json"))
		})
	}
}

func TestStoreSurfacesMissingArchiveDestinationAndBlobFilesystemErrors(t *testing.T) {
	ctx := context.Background()
	archive, platform := testsupport.OCIArchive(t)
	store, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Import(ctx, filepath.Join(t.TempDir(), "missing.oci.tar"), "example.test/team/missing:latest", platform); err == nil {
		t.Fatal("missing archive path imported")
	}
	const ref = "example.test/team/export-parent:latest"
	if err := store.Import(ctx, archive, ref, platform); err != nil {
		t.Fatal(err)
	}
	destination := filepath.Join(t.TempDir(), "absent-parent", "image.tar")
	if err := store.Export(ctx, ref, destination, platform, false); err == nil {
		t.Fatal("export created a missing parent directory")
	}
	digest, _, err := v1.SHA256(strings.NewReader("small blob"))
	if err != nil {
		t.Fatal(err)
	}
	if err := putBlob(t.TempDir(), v1.Descriptor{Digest: digest, Size: int64(len("small blob"))}, strings.NewReader("small blob")); err == nil {
		t.Fatal("blob publication succeeded without an OCI blob directory")
	}
}

func TestPublishCancellationAndBlobRenameFailureDoNotCommitCatalog(t *testing.T) {
	store, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	stage := t.TempDir()
	if err := os.MkdirAll(filepath.Join(stage, "blobs", "sha256"), 0700); err != nil {
		t.Fatal(err)
	}
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if err := store.publish(canceled, stage, map[string]Entry{}); err == nil {
		t.Fatal("canceled publication committed")
	}

	body := []byte("target collision")
	digest, _, err := v1.SHA256(strings.NewReader(string(body)))
	if err != nil {
		t.Fatal(err)
	}
	filename := digest.Hex
	if err := os.Mkdir(filepath.Join(store.dir, "blobs", "sha256", filename), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stage, "blobs", "sha256", filename), body, 0600); err != nil {
		t.Fatal(err)
	}
	ref := "example.test/team/rename-failure:latest"
	entry := Entry{Root: v1.Descriptor{Digest: digest, Size: int64(len(body))}, Prepared: map[string]v1.Descriptor{}}
	if err := store.publish(context.Background(), stage, map[string]Entry{ref: entry}); err == nil {
		t.Fatal("publication overwrote a non-regular target blob")
	}
	if refs, err := store.List(context.Background()); err != nil || len(refs) != 0 {
		t.Fatalf("failed blob publication committed catalog entry: refs=%+v err=%v", refs, err)
	}
}

func TestInspectDoesNotReportReferenceRemovedDuringVerification(t *testing.T) {
	archive, platform := testsupport.OCIArchive(t)
	s, err := Open(t.TempDir())
	require.NoError(t, err)
	require.NoError(t, s.Import(t.Context(), archive, fixtureRef, platform))
	// Remove the alias after Resolve reads the catalog, while it verifies
	// the pinned graph outside the transaction. The blobs remain valid.
	remove := sync.OnceFunc(func() {
		require.NoError(t, s.Remove(t.Context(), fixtureRef, false))
	})
	ctx := checkpointContext{t.Context(), func() {
		if s.mu.TryLock() {
			s.mu.Unlock()
			remove()
		}
	}}
	detail, err := s.Inspect(ctx, fixtureRef, platform)
	require.ErrorIs(t, err, sandbox.ErrImageNotFound)
	require.Empty(t, detail)
}

func TestResolveAndGraphSizeRejectMissingRootsAndCountSharedGraphOnce(t *testing.T) {
	ctx := context.Background()
	archive, platform := testsupport.OCIArchive(t)
	store, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	const ref = "example.test/team/missing-root:latest"
	if err := store.Import(ctx, archive, ref, platform); err != nil {
		t.Fatal(err)
	}
	artifact, err := store.Resolve(ctx, ref, platform)
	if err != nil {
		t.Fatal(err)
	}
	seen := make(map[string]bool)
	first, err := graphSize(store.dir, artifact.Manifest, seen)
	if err != nil || first <= 0 {
		t.Fatalf("first graph size=%d err=%v", first, err)
	}
	second, err := graphSize(store.dir, artifact.Manifest, seen)
	if err != nil || second != 0 {
		t.Fatalf("shared graph re-counted size=%d err=%v", second, err)
	}
	rootPath, err := blobPath(store.dir, artifact.Root.Digest)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(rootPath); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Resolve(ctx, ref, platform); err == nil {
		t.Fatal("Resolve accepted a catalog root whose immutable blob is missing")
	}
}

func TestImageReferenceParserRejectsMalformedNames(t *testing.T) {
	for _, raw := range []string{"", "not a reference", "example.test/team/image:bad tag"} {
		if _, err := reference(raw); err == nil {
			t.Errorf("malformed image reference %q parsed successfully", raw)
		}
	}
}
