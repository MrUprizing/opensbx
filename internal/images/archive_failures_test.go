package images

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"

	"opensbx/internal/sandbox"
	"opensbx/internal/testsupport"

	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/types"
	"github.com/stretchr/testify/require"
)

func TestMalformedArchiveNeverPublishes(t *testing.T) {
	s, err := Open(t.TempDir())
	require.NoError(t, err)
	header := func(name string, size int64) []byte {
		var buf bytes.Buffer
		require.NoError(t, tar.NewWriter(&buf).WriteHeader(&tar.Header{Name: name, Size: size}))
		return buf.Bytes()
	}
	for _, tc := range []struct {
		name string
		raw  []byte
		want string
	}{
		{"short header", []byte("not a tar"), "unexpected EOF"},
		{"metadata over limit", header("index.json", maxMetadataBytes+1), "metadata exceeds limit"},
		{"truncated metadata", header("oci-layout", 4), "unexpected EOF"},
		{"invalid layout", append(header("oci-layout", 1), '{'), "unexpected end"},
		{"invalid index", append(header("index.json", 1), '{'), "unexpected end"},
		{"invalid blob name", header("blobs/sha256/invalid", 0), "non-hex"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "bad.tar")
			require.NoError(t, os.WriteFile(path, tc.raw, 0600))
			require.ErrorContains(t, s.Import(t.Context(), path, fixtureRef, v1.Platform{}), tc.want)
			requireNoStaging(t, s.dir)
			require.NoFileExists(t, filepath.Join(s.dir, "catalog.json"))
		})
	}
	path, p := testsupport.OCIArchive(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, s.Import(ctx, path, fixtureRef, p), context.Canceled)
	requireNoStaging(t, s.dir)
}

func TestArchiveLimitsIncludeDirectoryHeadersAndEndMarkers(t *testing.T) {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	require.NoError(t, tw.WriteHeader(&tar.Header{Name: "blobs/", Typeflag: tar.TypeDir}))
	require.NoError(t, tw.Close())
	consume := func(string, v1.IndexManifest) error {
		t.Fatal("over-budget archive reached publication")
		return nil
	}
	for _, n := range []int{512, buf.Len()} {
		r := &io.LimitedReader{R: bytes.NewReader(buf.Bytes()), N: int64(n)}
		require.ErrorContains(t, stageArchive(t.Context(), t.TempDir(), r, putBlob, consume), "archive exceeds disk budget")
	}
	// Reuse one allowed directory header to exceed the count limit without
	// materializing a large archive or creating files.
	r := &io.LimitedReader{R: &repeatedHeader{header: buf.Bytes()[:512]}, N: 100002 * 512}
	require.ErrorContains(t, stageArchive(t.Context(), t.TempDir(), r, putBlob, consume), "too many entries")
}

type repeatedHeader struct {
	header []byte
	offset int
}

func (r *repeatedHeader) Read(p []byte) (int, error) {
	n := copy(p, r.header[r.offset:])
	r.offset = (r.offset + n) % len(r.header)
	return n, nil
}

type unreadableImage struct {
	v1.Image
	manifestErr, digestErr, configErr error
}

func (i unreadableImage) Manifest() (*v1.Manifest, error) {
	if i.manifestErr != nil {
		return nil, i.manifestErr
	}
	return i.Image.Manifest()
}
func (i unreadableImage) Digest() (v1.Hash, error)     { return v1.Hash{}, i.digestErr }
func (i unreadableImage) ConfigName() (v1.Hash, error) { return v1.Hash{}, i.configErr }

func TestNativeArchiveRequiresMatchingSourceAndPlatform(t *testing.T) {
	ctx := t.Context()
	path, p := testsupport.OCIArchive(t)
	s, err := Open(t.TempDir())
	require.NoError(t, err)
	require.NoError(t, s.Import(ctx, path, fixtureRef, p))
	platform := sandbox.Platform{OS: p.OS, Architecture: p.Architecture}
	img, err := s.ResolveImage(ctx, fixtureRef, platform)
	require.NoError(t, err)
	broken := errors.New("source unavailable")
	_, err = s.pinnedImage(ctx, Artifact{Image: unreadableImage{configErr: broken}}, platform)
	require.ErrorIs(t, err, broken)
	for _, content := range []v1.Image{
		unreadableImage{manifestErr: broken}, unreadableImage{Image: img.Content, digestErr: broken},
	} {
		copy := img
		copy.Content = content
		require.ErrorIs(t, VerifyNativeArchive(ctx, path, copy), broken)
	}
	other := img
	other.Content = empty.Image
	require.ErrorContains(t, VerifyNativeArchive(ctx, path, other), "source verification failed")
	other = img
	other.Platform.Architecture = "s390x"
	require.ErrorContains(t, VerifyNativeArchive(ctx, path, other), "platform")

	entries := readArchiveEntries(t, path)
	var index v1.IndexManifest
	require.NoError(t, json.Unmarshal(entries["index.json"].body, &index))
	index.Manifests = append(index.Manifests, index.Manifests[0])
	entries["index.json"] = archiveEntry{body: jsonBlob(t, index, types.OCIImageIndex).Data}
	multi := filepath.Join(t.TempDir(), "multi.tar")
	writeArchiveEntries(t, multi, entries)
	require.ErrorContains(t, VerifyNativeArchive(ctx, multi, img), "single native archive root")
}

func TestNativeArchiveWithoutLocalProofRecomputesExpandedIdentities(t *testing.T) {
	path, p := testsupport.OCIArchive(t)
	for _, archive := range []string{path, rewriteArchiveDiffID(t, path)} {
		entries := readArchiveEntries(t, archive)
		var index v1.IndexManifest
		require.NoError(t, json.Unmarshal(entries["index.json"].body, &index))
		root := index.Manifests[0]
		var m v1.Manifest
		require.NoError(t, json.Unmarshal(entries["blobs/sha256/"+root.Digest.Hex].body, &m))
		img := sandbox.Image{
			Platform:       sandbox.Platform{OS: p.OS, Architecture: p.Architecture},
			ManifestDigest: root.Digest.String(), ConfigDigest: m.Config.Digest.String(),
		}
		err := VerifyNativeArchive(t.Context(), archive, img)
		if archive == path {
			require.NoError(t, err)
		} else {
			require.ErrorContains(t, err, "diffID mismatch")
		}
	}
}

type limitedArchiveWriter struct{ remaining int }

func (w *limitedArchiveWriter) Write(p []byte) (int, error) {
	if len(p) > w.remaining {
		return w.remaining, io.ErrClosedPipe
	}
	w.remaining -= len(p)
	return len(p), nil
}

func TestExportPropagatesFailuresAcrossTheArchiveStream(t *testing.T) {
	ctx := t.Context()
	path, p := testsupport.OCIArchive(t)
	s, err := Open(t.TempDir())
	require.NoError(t, err)
	require.NoError(t, s.Import(ctx, path, fixtureRef, p))
	a, err := s.Resolve(ctx, fixtureRef, p)
	require.NoError(t, err)
	var complete bytes.Buffer
	require.NoError(t, s.writeArchive(ctx, &complete, a.Root, fixtureRef))
	// Interrupt each tar block, including header, payload and final padding.
	for n := 0; n < complete.Len(); n += 512 {
		err := s.writeArchive(ctx, &limitedArchiveWriter{n}, a.Root, fixtureRef)
		require.ErrorIs(t, err, io.ErrClosedPipe, "offset %d", n)
	}
	stopped, cancel := context.WithCancel(ctx)
	cancel()
	require.ErrorIs(t, s.writeArchive(stopped, io.Discard, a.Root, fixtureRef), context.Canceled)
	require.ErrorContains(t, s.writeArchive(ctx, io.Discard, v1.Descriptor{}, fixtureRef), "sha256")
	invalid := storeBlob(t, s.dir, inlineBlob([]byte("{"), types.OCIManifestSchema1))
	err = s.writeArchive(ctx, io.Discard, invalid, fixtureRef)
	require.ErrorAs(t, err, new(*json.SyntaxError))
	m, err := a.Image.Manifest()
	require.NoError(t, err)
	child, err := blobPath(s.dir, m.Config.Digest)
	require.NoError(t, err)
	require.NoError(t, os.Remove(child))
	require.ErrorIs(t, s.writeArchive(ctx, io.Discard, a.Root, fixtureRef), os.ErrNotExist)
}

func TestExportDoesNotPublishWhenCanceledAfterValidation(t *testing.T) {
	path, p := testsupport.OCIArchive(t)
	s, err := Open(t.TempDir())
	require.NoError(t, err)
	require.NoError(t, s.Import(t.Context(), path, fixtureRef, p))
	dir := t.TempDir()
	out := filepath.Join(dir, "image.tar")
	require.ErrorIs(t, s.Export(t.Context(), "missing:latest", out, p, false), sandbox.ErrImageNotFound)
	require.ErrorAs(t, s.Export(t.Context(), fixtureRef, filepath.Join(path, "child"), p, false), new(*os.PathError))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	watch := checkpointContext{ctx, func() {
		files, err := os.ReadDir(dir)
		require.NoError(t, err)
		if len(files) != 0 {
			cancel()
		}
	}}
	require.ErrorIs(t, s.Export(watch, fixtureRef, out, p, false), context.Canceled)
	require.NoFileExists(t, out)
	requireNoStaging(t, dir)
}
