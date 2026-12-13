package docker

import (
	"bytes"
	"compress/gzip"
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/tarball"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"opensbx/internal/sandbox"
)

type exportSink struct {
	bytes.Buffer
	closed   bool
	closeErr error
}

func (s *exportSink) Close() error {
	s.closed = true
	return s.closeErr
}

func TestCacheArchiveWriteAndCloseFailures(t *testing.T) {
	image := dockerCacheTestImage(t)
	tag, err := name.NewTag("localhost/cache-fixture:verification")
	require.NoError(t, err)
	sink := &exportSink{closeErr: io.ErrClosedPipe}
	require.ErrorIs(t, writeCacheArchive(tag, image.Content, sink), io.ErrClosedPipe)
	require.True(t, sink.closed)
	require.NotZero(t, sink.Len())

	// A close failure must not mask the underlying source failure.
	sink = &exportSink{closeErr: io.ErrClosedPipe}
	err = writeCacheArchive(tag, unavailableLayers{image.Content}, sink)
	require.ErrorIs(t, err, os.ErrNotExist)
	require.True(t, sink.closed)
}

func TestCacheArchiveMustStillExistWhenLoading(t *testing.T) {
	c, f := newDockerFixture(t)
	err := c.loadCacheArchive(t.Context(), filepath.Join(t.TempDir(), "absent.tar"))
	require.ErrorIs(t, err, os.ErrNotExist)
	require.Empty(t, f.requests)
}

func TestCacheVerificationNeedsReadableConfigAndArchiveManifest(t *testing.T) {
	image := dockerCacheTestImage(t)
	path := filepath.Join(t.TempDir(), "export.tar")
	require.NoError(t, os.WriteFile(path, dockerArchiveForImage(t, image), 0600))
	exported, err := tarball.ImageFromPath(path, nil)
	require.NoError(t, err)
	config, err := image.Content.ConfigName()
	require.NoError(t, err)
	proof := exportProof{config: config, platform: image.Platform}
	unreadable := imageConfigError{Image: exported, err: io.ErrUnexpectedEOF}
	require.ErrorIs(t, verifyCacheContents(t.Context(), path, unreadable, proof), io.ErrUnexpectedEOF)

	// The parsed config survives removal, but the manifest and layers must
	// still come from the actual Docker archive.
	require.NoError(t, os.Remove(path))
	require.ErrorIs(t, verifyCacheContents(t.Context(), path, exported, proof), os.ErrNotExist)
}

func TestCacheExportBudgetBoundsDiskWritesAndRequiresClose(t *testing.T) {
	source := bytes.Repeat([]byte("x"), 1024)
	want, _, err := v1.SHA256(bytes.NewReader(source))
	require.NoError(t, err)
	sink := &exportSink{}
	digest, err := saveCacheExport(t.Context(), sink, bytes.NewReader(source), 1024)
	require.NoError(t, err)
	require.Equal(t, want, digest)
	require.True(t, sink.closed)
	require.Equal(t, source, sink.Bytes())
	sink = &exportSink{}
	digest, err = saveCacheExport(t.Context(), sink, bytes.NewReader(source), 100)
	require.ErrorContains(t, err, "disk budget")
	require.Zero(t, digest)
	require.True(t, sink.closed)
	require.LessOrEqual(t, sink.Len(), 101)
	sink = &exportSink{closeErr: io.ErrClosedPipe}
	digest, err = saveCacheExport(t.Context(), sink, bytes.NewReader(source), 1024)
	require.ErrorIs(t, err, io.ErrClosedPipe)
	require.Zero(t, digest)
}

func TestCacheLayerBudgetAppliesAfterDecompression(t *testing.T) {
	var compressed bytes.Buffer
	gz := gzip.NewWriter(&compressed)
	data := bytes.Repeat([]byte("x"), 1024)
	_, err := gz.Write(data)
	require.NoError(t, err)
	require.NoError(t, gz.Close())
	require.Less(t, compressed.Len(), 1023)
	_, err = cacheLayerHashBudget(t.Context(), bytes.NewReader(compressed.Bytes()), 1023)
	require.ErrorContains(t, err, "expanded layer exceeds budget")
	got, err := cacheLayerHashBudget(t.Context(), bytes.NewReader(compressed.Bytes()), 1024)
	require.NoError(t, err)
	want, _, err := v1.SHA256(bytes.NewReader(data))
	require.NoError(t, err)
	require.Equal(t, want, got)
}

type unavailableLayers struct{ v1.Image }

func (unavailableLayers) Layers() ([]v1.Layer, error) { return nil, os.ErrNotExist }

type unavailableLayer struct{ v1.Layer }

func (unavailableLayer) Compressed() (io.ReadCloser, error) { return nil, os.ErrNotExist }

func TestArchiveFailsWhenSourceLayersDisappear(t *testing.T) {
	image := dockerCacheTestImage(t)
	require.ErrorIs(t, writeTrackedImageArchive(t, unavailableLayers{image.Content}, io.Discard), os.ErrNotExist)
	layers, err := image.Content.Layers()
	require.NoError(t, err)
	content := &trackedLayerImage{Image: image.Content, layer: unavailableLayer{layers[0]}}
	require.ErrorIs(t, writeTrackedImageArchive(t, content, io.Discard), os.ErrNotExist)
}

func TestCacheVerificationRejectsUnreadableLayerArchives(t *testing.T) {
	path := filepath.Join(t.TempDir(), "verified.tar")
	require.ErrorIs(t, verifyCacheLayers(t.Context(), path, nil, nil), os.ErrNotExist)
	require.NoError(t, os.WriteFile(path, []byte("truncated"), 0600))
	require.ErrorIs(t, verifyCacheLayers(t.Context(), path, nil, nil), io.ErrUnexpectedEOF)
	image := dockerCacheTestImage(t)
	archive := dockerArchiveForImage(t, image)
	pathInTar := dockerArchiveManifest(t, archive)[0].Layers[0]
	entries := dockerArchiveEntries(t, archive)
	for i := range entries {
		if entries[i].header.Name == pathInTar {
			entries[i].body = []byte{0x1f, 0x8b, 0, 0}
		}
	}
	require.NoError(t, os.WriteFile(path, writeDockerArchive(t, entries), 0600))
	err := verifyCacheLayers(t.Context(), path, []string{pathInTar}, []v1.Hash{{}})
	require.ErrorIs(t, err, io.ErrUnexpectedEOF)
}

func TestMaterializeRejectsUnavailableSourceOrWorkspaceBeforeLoad(t *testing.T) {
	base := dockerCacheTestImage(t)
	for _, scenario := range []string{"canceled", "temp root missing", "workspace removed", "inspect error", "config unreadable"} {
		t.Run(scenario, func(t *testing.T) {
			c, f := newDockerFixture(t)
			image := base
			configureDockerCacheFixture(f, image)
			inspect := "GET /images/" + f.cacheTag + "/json"
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			want := os.ErrNotExist
			switch scenario {
			case "canceled":
				cancel()
				want = context.Canceled
			case "temp root missing", "workspace removed":
				root := t.TempDir()
				if scenario == "temp root missing" {
					root = filepath.Join(root, "missing")
				}
				t.Setenv("TMPDIR", root)
				t.Setenv("TMP", root)
				f.handlers[inspect] = func(w http.ResponseWriter, _ *http.Request) {
					assert.NoError(t, os.RemoveAll(root))
					writeDockerFixtureFailure(w, http.StatusNotFound)
				}
			case "inspect error":
				f.fail[inspect] = 500
			case "config unreadable":
				f.cacheLoaded = true
				image.Content = imageConfigError{Image: base.Content, err: os.ErrNotExist}
			}
			_, err := c.Materialize(ctx, image)
			if scenario == "inspect error" {
				require.ErrorContains(t, err, "fixture error")
			} else {
				require.ErrorIs(t, err, want)
			}
			require.NotContains(t, f.requests, "POST /images/load")
		})
	}
}

func TestCacheAcceptsEquivalentBaselineVariants(t *testing.T) {
	image := dockerCacheTestImage(t)
	cfg, err := image.Content.ConfigFile()
	require.NoError(t, err)
	cfg.Architecture, cfg.Variant = "arm64", "v8"
	image.Content, err = mutate.ConfigFile(image.Content, cfg)
	require.NoError(t, err)
	digest, err := image.Content.Digest()
	require.NoError(t, err)
	config, err := image.Content.ConfigName()
	require.NoError(t, err)
	image.ManifestDigest, image.ConfigDigest = digest.String(), config.String()
	image.Platform = sandbox.Platform{OS: cfg.OS, Architecture: cfg.Architecture}
	c, f, _ := seedDockerCacheFixture(t, image)
	image.Platform.Variant = "v8"
	id, err := c.Materialize(t.Context(), image)
	require.NoError(t, err)
	require.Equal(t, f.cacheNativeID, id)
	image.Platform.Variant = "v9"
	_, err = c.Materialize(t.Context(), image)
	require.ErrorContains(t, err, "platform mismatch")
}

type pinnedConfig struct {
	v1.Image
	hash v1.Hash
}

func (p pinnedConfig) ConfigName() (v1.Hash, error) { return p.hash, nil }

func TestCacheRejectsMalformedConfigEvenWithMatchingDigest(t *testing.T) {
	image := dockerCacheTestImage(t)
	archive := dockerArchiveForImage(t, image)
	cfg := dockerArchiveManifest(t, archive)[0].Config
	entries := dockerArchiveEntries(t, archive)
	for i := range entries {
		if entries[i].header.Name == cfg {
			entries[i].body = []byte(`{"architecture":`)
			hash, _, err := v1.SHA256(bytes.NewReader(entries[i].body))
			require.NoError(t, err)
			image.ConfigDigest = hash.String()
			image.Content = pinnedConfig{image.Content, hash}
		}
	}
	c, f := newDockerFixture(t)
	configureDockerCacheFixture(f, image)
	f.cacheLoaded, f.cacheSavedArchive = true, writeDockerArchive(t, entries)
	_, err := c.Materialize(t.Context(), image)
	require.ErrorContains(t, err, "unexpected")
	require.Empty(t, c.exports.entries)
}
