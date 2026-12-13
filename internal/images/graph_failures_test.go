package images

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"opensbx/internal/sandbox"

	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/types"
	"github.com/stretchr/testify/require"
)

func storeBlob(t *testing.T, dir string, d v1.Descriptor) v1.Descriptor {
	t.Helper()
	require.NoError(t, putBlob(dir, d, bytes.NewReader(d.Data)))
	d.Data = nil
	return d
}

func TestDamagedMetadataCannotBeSelectedOrVerified(t *testing.T) {
	s, err := Open(t.TempDir())
	require.NoError(t, err)
	badConfig := storeBlob(t, s.dir, inlineBlob([]byte("!"), types.OCIConfigJSON))
	config := descriptor([]byte("missing"), types.OCIConfigJSON)
	manifest := func(cfg v1.Descriptor) v1.Descriptor {
		return storeBlob(t, s.dir, jsonBlob(t, v1.Manifest{SchemaVersion: 2, Config: cfg}, types.OCIManifestSchema1))
	}
	for _, tc := range []struct {
		name    string
		d       v1.Descriptor
		missing bool
	}{
		{"missing manifest", descriptor([]byte("missing"), types.OCIManifestSchema1), true},
		{"invalid manifest", storeBlob(t, s.dir, inlineBlob([]byte("{"), types.OCIManifestSchema1)), false},
		{"missing config", manifest(config), true},
		{"invalid config", manifest(badConfig), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, selectErr := selectManifest(s.dir, tc.d, v1.Platform{}, 0)
			_, configErr := s.SnapshotConfig(tc.d.Digest.String(), sandbox.Platform{})
			_, verifyErr := s.verified(t.Context(), tc.d)
			for _, err := range []error{selectErr, configErr, verifyErr, validateLayers(s.dir, tc.d)} {
				if tc.missing {
					require.ErrorIs(t, err, os.ErrNotExist)
				} else {
					require.ErrorAs(t, err, new(*json.SyntaxError))
				}
			}
			require.Empty(t, s.verifiedCache.entries)
		})
	}
}

func TestGraphRejectsMissingNestedMetadataAndExcessiveDepth(t *testing.T) {
	s, err := Open(t.TempDir())
	require.NoError(t, err)
	d := descriptor([]byte("absent index"), types.OCIImageIndex)
	_, err = selectManifest(s.dir, d, v1.Platform{}, 0)
	require.ErrorIs(t, err, os.ErrNotExist)
	for i := range 17 {
		d = storeBlob(t, s.dir, jsonBlob(t, v1.IndexManifest{SchemaVersion: 2, Manifests: []v1.Descriptor{d}}, types.OCIImageIndex))
		if i == 0 {
			_, err = graphSize(s.dir, d, map[string]bool{})
			require.ErrorIs(t, err, os.ErrNotExist)
		}
	}
	root := storeBlob(t, s.dir, jsonBlob(t, v1.Manifest{SchemaVersion: 2, Config: d}, types.OCIManifestSchema1))
	_, err = s.verified(t.Context(), root)
	require.ErrorContains(t, err, "graph exceeds limits")
	require.Empty(t, s.verifiedCache.entries)
}

func TestInvalidDescriptorsAndFailedBlobWrites(t *testing.T) {
	s, err := Open(t.TempDir())
	require.NoError(t, err)
	invalid := v1.Descriptor{MediaType: types.OCIManifestSchema1}
	require.ErrorContains(t, putBlob(s.dir, invalid, bytes.NewReader(nil)), "sha256")
	_, err = validateGraph(s.dir, invalid, 0, map[string]bool{})
	require.ErrorContains(t, err, "sha256")
	_, err = s.verified(t.Context(), invalid)
	require.ErrorContains(t, err, "sha256")
	layer := descriptor([]byte("payload"), types.OCIUncompressedLayer)
	cfg := storeBlob(t, s.dir, jsonBlob(t, v1.ConfigFile{
		RootFS: v1.RootFS{Type: "layers", DiffIDs: []v1.Hash{layer.Digest}},
	}, types.OCIConfigJSON))
	// The layer descriptor has no digest, but the config declares one diffID.
	configJSON, err := json.Marshal(cfg)
	require.NoError(t, err)
	raw := []byte(`{"schemaVersion":2,"config":` + string(configJSON) + `,"layers":[{}]}`)
	root := storeBlob(t, s.dir, inlineBlob(raw, types.OCIManifestSchema1))
	require.ErrorContains(t, validateLayers(s.dir, root), "sha256")
	require.ErrorIs(t, putBlob(s.dir, layer, failingReadCloser{io.ErrUnexpectedEOF}), io.ErrUnexpectedEOF)
	path, err := blobPath(s.dir, layer.Digest)
	require.NoError(t, err)
	require.NoFileExists(t, path)
	requireNoStaging(t, filepath.Dir(path))
	require.NoError(t, os.Mkdir(path, 0700))
	_, err = readBlob(s.dir, layer)
	require.ErrorAs(t, err, new(*os.PathError))
}

func TestStreamedLayerAccountingDeduplicatesAndEnforcesAggregateLimit(t *testing.T) {
	s, err := Open(t.TempDir())
	require.NoError(t, err)
	layer := descriptor([]byte("streamed layer"), types.OCILayer)
	layer.Size = MaxArchiveBytes / 2
	other := descriptor([]byte("other layer"), types.OCILayer)
	other.Size = layer.Size
	streamed := map[v1.Hash]int64{layer.Digest: layer.Size, other.Digest: other.Size}
	index := func(kids ...v1.Descriptor) v1.Descriptor {
		return storeBlob(t, s.dir, jsonBlob(t, v1.IndexManifest{SchemaVersion: 2, Manifests: kids}, types.OCIImageIndex))
	}
	shared := index(layer, layer)
	n, err := validateGraphBlobs(t.Context(), s.dir, shared, 0, map[string]bool{}, streamed)
	require.NoError(t, err)
	require.Equal(t, shared.Size+layer.Size, n)
	_, err = validateGraphBlobs(t.Context(), s.dir, index(layer, other), 0, map[string]bool{}, streamed)
	require.ErrorContains(t, err, "graph exceeds disk budget")
}

func TestRepeatedLayerCountedOnceButVerifiedAtEachPosition(t *testing.T) {
	s, err := Open(t.TempDir())
	require.NoError(t, err)
	layer := storeBlob(t, s.dir, inlineBlob(snapshotRootFS(t), types.OCIUncompressedLayer))
	for _, second := range []v1.Hash{layer.Digest, descriptor([]byte("wrong"), types.OCIUncompressedLayer).Digest} {
		cfg := storeBlob(t, s.dir, jsonBlob(t, v1.ConfigFile{
			RootFS: v1.RootFS{Type: "layers", DiffIDs: []v1.Hash{layer.Digest, second}},
		}, types.OCIConfigJSON))
		root := storeBlob(t, s.dir, jsonBlob(t, v1.Manifest{
			SchemaVersion: 2, Config: cfg, Layers: []v1.Descriptor{layer, layer},
		}, types.OCIManifestSchema1))
		n, err := s.verified(t.Context(), root)
		if second != layer.Digest {
			require.ErrorContains(t, err, "diffID mismatch")
			continue
		}
		require.NoError(t, err)
		require.Equal(t, root.Size+cfg.Size+layer.Size, n)
		// Both layer positions consume expanded bytes despite sharing a blob.
		require.NoError(t, validateLayerBudget(t.Context(), s.dir, root, 2*layer.Size))
		require.ErrorContains(t, validateLayerBudget(t.Context(), s.dir, root, 2*layer.Size-1), "expanded OCI rootfs exceeds disk budget")
		out := filepath.Join(t.TempDir(), "repeated.tar")
		require.NoError(t, s.exportDescriptor(t.Context(), root, out, fixtureRef))
		// Import rejects duplicate archive paths, even for identical bytes.
		target, err := Open(t.TempDir())
		require.NoError(t, err)
		require.NoError(t, target.Import(t.Context(), out, "", v1.Platform{}))
	}
}

// Synchronize cancellation and filesystem changes with actual I/O checkpoints
// instead of depending on timing or large fixtures.
type checkpointContext struct {
	context.Context
	check func()
}

func (c checkpointContext) Err() error {
	c.check()
	return c.Context.Err()
}

func TestGraphCancellationAfterOpeningBlob(t *testing.T) {
	s, err := Open(t.TempDir())
	require.NoError(t, err)
	d := storeBlob(t, s.dir, inlineBlob([]byte("payload"), types.OCILayer))
	seen := map[string]bool{}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	watch := checkpointContext{ctx, func() {
		if seen[d.Digest.String()] {
			cancel()
		}
	}}
	n, err := validateGraphContext(watch, s.dir, d, 0, seen)
	require.ErrorIs(t, err, context.Canceled)
	require.Zero(t, n)
}

func TestVerificationDetectsReplacementWithIdenticalBytes(t *testing.T) {
	dir := t.TempDir()
	digest, err := WriteSnapshot(t.Context(), dir, &v1.ConfigFile{}, bytes.NewReader(snapshotRootFS(t)))
	require.NoError(t, err)
	d, err := manifestAt(dir, digest)
	require.NoError(t, err)
	path, err := blobPath(dir, d.Digest)
	require.NoError(t, err)
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	s := &Store{dir: dir}
	ctx := checkpointContext{t.Context(), sync.OnceFunc(func() {
		require.NoError(t, atomicFile(path, raw))
	})}
	_, err = s.verified(ctx, d)
	require.ErrorContains(t, err, "content changed during validation")
	require.Empty(t, s.verifiedCache.entries)
	_, err = s.verified(t.Context(), d)
	require.NoError(t, err)
}
