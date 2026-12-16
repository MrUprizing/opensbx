package images

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"testing"
	"testing/iotest"
	"time"

	"opensbx/internal/sandbox"

	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/types"
	"github.com/stretchr/testify/require"
)

func snapshotRootFS(t *testing.T) []byte {
	t.Helper()
	var b bytes.Buffer
	w := tar.NewWriter(&b)
	require.NoError(t, w.WriteHeader(&tar.Header{Name: "app/", Typeflag: tar.TypeDir, Mode: 0755}))
	require.NoError(t, w.WriteHeader(&tar.Header{
		Name: "app/data", Mode: 0640, Uid: 1001, Size: 5,
		PAXRecords: map[string]string{"fixture.extra": "discard me"},
	}))
	_, err := io.WriteString(w, "hello")
	require.NoError(t, err)
	require.NoError(t, w.WriteHeader(&tar.Header{Name: "hard", Typeflag: tar.TypeLink, Linkname: "app/data"}))
	require.NoError(t, w.WriteHeader(&tar.Header{Name: "soft", Typeflag: tar.TypeSymlink, Linkname: "/app/data"}))
	require.NoError(t, w.Close())
	return b.Bytes()
}

func TestSnapshotRoundTripPinsFlattenedContent(t *testing.T) {
	ctx, dir := t.Context(), t.TempDir()
	base := &v1.ConfigFile{
		OS: "linux", Architecture: "arm64", Variant: "v8",
		Config:  v1.Config{Env: []string{"ORIGINAL=1"}, WorkingDir: "/app", User: "1001"},
		History: []v1.History{{CreatedBy: "base build"}},
		RootFS:  v1.RootFS{Type: "layers", DiffIDs: []v1.Hash{descriptor([]byte("old"), types.OCILayer).Digest}},
	}
	before := base.DeepCopy()
	src := append(snapshotRootFS(t), make([]byte, 512)...)
	digest, err := WriteSnapshot(ctx, dir, base, bytes.NewReader(src))
	require.NoError(t, err)
	require.Equal(t, before, base)
	require.NoFileExists(t, filepath.Join(dir, "catalog.json"))
	p := sandbox.Platform{OS: "linux", Architecture: "arm64"}
	store := &Store{dir: dir}
	cfg, err := store.SnapshotConfig(digest, p)
	require.NoError(t, err)
	require.Equal(t, base.Config, cfg.Config)
	require.Equal(t, []v1.History{{CreatedBy: "opensbx snapshot"}}, cfg.History)
	require.Len(t, cfg.RootFS.DiffIDs, 1)
	require.NotEqual(t, base.RootFS.DiffIDs, cfg.RootFS.DiffIDs)

	img, size, err := SnapshotImage(ctx, dir, digest, p)
	require.NoError(t, err)
	require.Equal(t, digest, img.RootDigest)
	require.Equal(t, digest, img.ManifestDigest)
	require.Equal(t, p, img.Platform)
	m, err := img.Content.Manifest()
	require.NoError(t, err)
	require.Len(t, m.Layers, 1)
	require.Equal(t, types.OCILayer, m.Layers[0].MediaType)
	require.Equal(t, m.Config.Digest.String(), img.ConfigDigest)
	manifestSize, err := img.Content.Size()
	require.NoError(t, err)
	require.Equal(t, manifestSize+m.Config.Size+m.Layers[0].Size, size)
	layer, err := img.Content.LayerByDigest(m.Layers[0].Digest)
	require.NoError(t, err)
	r, err := layer.Uncompressed()
	require.NoError(t, err)
	body, err := io.ReadAll(r)
	require.NoError(t, r.Close())
	require.NoError(t, err)
	require.Equal(t, cfg.RootFS.DiffIDs[0], descriptor(body, types.OCIUncompressedLayer).Digest)
	tr := tar.NewReader(bytes.NewReader(body))
	for _, want := range []tar.Header{
		{Name: "app/", Typeflag: tar.TypeDir}, {Name: "app/data", Typeflag: tar.TypeReg},
		{Name: "hard", Typeflag: tar.TypeLink, Linkname: "app/data"},
		{Name: "soft", Typeflag: tar.TypeSymlink, Linkname: "/app/data"},
	} {
		h, err := tr.Next()
		require.NoError(t, err)
		require.Equal(t, want.Name, h.Name)
		require.Equal(t, want.Typeflag, h.Typeflag)
		require.Equal(t, want.Linkname, h.Linkname)
		require.NotContains(t, h.PAXRecords, "fixture.extra")
		if h.Typeflag == tar.TypeReg {
			require.Equal(t, 1001, h.Uid)
			require.Equal(t, int64(0640), h.Mode)
			data, err := io.ReadAll(tr)
			require.NoError(t, err)
			require.Equal(t, "hello", string(data))
		}
	}
	_, err = tr.Next()
	require.ErrorIs(t, err, io.EOF)
	out := filepath.Join(t.TempDir(), "snapshot.tar")
	require.NoError(t, img.Archive(out, digest))
	require.NoError(t, VerifyNativeArchive(ctx, out, img))

	other := sandbox.Platform{OS: "linux", Architecture: "amd64"}
	_, err = store.SnapshotConfig(digest, other)
	require.ErrorIs(t, err, sandbox.ErrUnsupported)
	_, _, err = SnapshotImage(ctx, dir, digest, other)
	require.ErrorContains(t, err, "platform")
	// Config lookup only needs pinned metadata; execution needs every layer.
	path, err := blobPath(dir, m.Layers[0].Digest)
	require.NoError(t, err)
	require.NoError(t, os.Remove(path))
	_, err = store.SnapshotConfig(digest, p)
	require.NoError(t, err)
	require.ErrorIs(t, img.Validate(ctx), os.ErrNotExist)
	_, size, err = SnapshotImage(ctx, dir, digest, p)
	require.ErrorIs(t, err, os.ErrNotExist)
	require.Zero(t, size)
}

func TestSnapshotRejectsInvalidPinnedMetadata(t *testing.T) {
	store, err := Open(t.TempDir())
	require.NoError(t, err)
	p := sandbox.Platform{OS: "linux", Architecture: "amd64"}
	_, err = store.SnapshotConfig("../invalid", p)
	require.Error(t, err)
	missing := descriptor([]byte("missing"), types.OCIManifestSchema1)
	_, _, err = SnapshotImage(t.Context(), store.dir, missing.Digest.String(), p)
	require.ErrorIs(t, err, os.ErrNotExist)
	path, err := blobPath(store.dir, missing.Digest)
	require.NoError(t, err)
	require.NoError(t, os.Mkdir(path, 0700))
	_, err = store.SnapshotConfig(missing.Digest.String(), p)
	require.ErrorContains(t, err, "not a regular file")

	base := &v1.ConfigFile{OS: p.OS, Architecture: p.Architecture, Config: v1.Config{Volumes: map[string]struct{}{"/data": {}}}}
	digest, err := WriteSnapshot(t.Context(), store.dir, base, bytes.NewReader(snapshotRootFS(t)))
	require.NoError(t, err)
	_, err = store.SnapshotConfig(digest, p)
	require.ErrorIs(t, err, sandbox.ErrUnsupported)
}

func TestSnapshotStreamFailures(t *testing.T) {
	src := snapshotRootFS(t)
	// Allow the header, but fail when the compressed payload is flushed.
	require.ErrorIs(t, compressSnapshot(bytes.NewReader(src), &limitedArchiveWriter{remaining: 10}, io.Discard), io.ErrClosedPipe)
	require.ErrorIs(t, repackRootFS(bytes.NewReader(src[:30]), io.Discard), io.ErrUnexpectedEOF)
	require.ErrorIs(t, repackRootFS(bytes.NewReader(src), failingCLIWriter{io.ErrClosedPipe}), io.ErrClosedPipe)
	require.ErrorIs(t, repackRootFS(io.MultiReader(bytes.NewReader(src), iotest.ErrReader(io.ErrClosedPipe)), io.Discard), io.ErrClosedPipe)
	var truncated bytes.Buffer
	require.NoError(t, tar.NewWriter(&truncated).WriteHeader(&tar.Header{Name: "payload", Size: 5}))
	require.ErrorIs(t, repackRootFS(&truncated, io.Discard), io.ErrUnexpectedEOF)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	dir := t.TempDir()
	digest, err := WriteSnapshot(ctx, dir, &v1.ConfigFile{}, bytes.NewReader(src))
	require.ErrorIs(t, err, context.Canceled)
	require.Empty(t, digest)
	entries, err := os.ReadDir(filepath.Join(dir, "blobs", "sha256"))
	require.NoError(t, err)
	require.Empty(t, entries)
}

func TestSnapshotBudgetIncludesHeadersAndTrailingPadding(t *testing.T) {
	src := append(snapshotRootFS(t), make([]byte, 64)...)
	for _, budget := range []int{200, len(src) - 65, len(src) - 1, len(src)} {
		input := &io.LimitedReader{R: bytes.NewReader(src), N: int64(budget) + 1}
		err := repackLimitedRootFS(input, io.Discard)
		if budget == len(src) {
			require.NoError(t, err)
		} else {
			require.ErrorIs(t, err, sandbox.ErrSnapshotTooLarge)
		}
	}
}

func TestSnapshotPublicationFailures(t *testing.T) {
	dir, src := t.TempDir(), snapshotRootFS(t)
	write := func(dir string, base *v1.ConfigFile) (string, error) {
		return WriteSnapshot(t.Context(), dir, base, bytes.NewReader(src))
	}
	file := filepath.Join(dir, "file")
	require.NoError(t, os.WriteFile(file, nil, 0600))
	_, err := write(file, &v1.ConfigFile{})
	require.Error(t, err)
	badTime := v1.Time{Time: time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC)}
	digest, err := write(dir, &v1.ConfigFile{Created: badTime})
	require.ErrorAs(t, err, new(*json.MarshalerError))
	require.Empty(t, digest)

	base := &v1.ConfigFile{OS: "linux", Architecture: "amd64"}
	digest, err = write(dir, base)
	require.NoError(t, err)
	root, err := manifestAt(dir, digest)
	require.NoError(t, err)
	kids, err := children(dir, root)
	require.NoError(t, err)
	for _, d := range append(kids, root) {
		t.Run(string(d.MediaType), func(t *testing.T) {
			dest := t.TempDir()
			path, err := blobPath(dest, d.Digest)
			require.NoError(t, err)
			require.NoError(t, os.MkdirAll(path, 0700))
			_, err = write(dest, base)
			require.ErrorAs(t, err, new(*os.LinkError))
			require.DirExists(t, path)
			_, _, err = SnapshotImage(t.Context(), dest, digest, sandbox.Platform{})
			require.Error(t, err)
		})
	}
}

func TestRejectAmbiguousRootFS(t *testing.T) {
	for _, entry := range []tar.Header{
		{Name: "/absolute"}, {Name: "a/../escape"}, {Name: "dir/.wh.remove"}, {Name: ".wh.dir/file"},
		{Name: "x", Typeflag: tar.TypeLink, Linkname: "../outside"},
		{Name: "device", Typeflag: tar.TypeChar},
	} {
		var b bytes.Buffer
		w := tar.NewWriter(&b)
		require.NoError(t, w.WriteHeader(&entry))
		require.NoError(t, w.Close())
		require.Error(t, repackRootFS(&b, io.Discard), entry.Name)
	}
	var b bytes.Buffer
	w := tar.NewWriter(&b)
	require.NoError(t, w.WriteHeader(&tar.Header{Name: "valid"}))
	require.NoError(t, w.Close())
	require.Error(t, repackRootFS(bytes.NewReader(b.Bytes()[:512]), io.Discard))
	b.WriteString("another archive")
	require.Error(t, repackRootFS(&b, io.Discard))
}

func TestSnapshotRejectsOversizedEntryBeforeReadingPayload(t *testing.T) {
	var b bytes.Buffer
	w := tar.NewWriter(&b)
	require.NoError(t, w.WriteHeader(&tar.Header{Name: "oversized", Size: MaxSnapshotBytes + 1}))
	require.ErrorIs(t, repackRootFS(&b, io.Discard), sandbox.ErrSnapshotTooLarge)
}
