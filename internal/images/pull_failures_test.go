package images

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/types"
	"github.com/stretchr/testify/require"
)

const fixtureRef = "registry.example/team/fixture:latest"

type interruptedImage struct {
	v1.Image
	config []byte
}

func (i interruptedImage) Manifest() (*v1.Manifest, error) {
	return &v1.Manifest{
		Config: descriptor(i.config, types.OCIConfigJSON),
		Layers: []v1.Descriptor{descriptor([]byte("layer"), types.OCILayer)},
	}, nil
}

func (i interruptedImage) ConfigFile() (*v1.ConfigFile, error) {
	return &v1.ConfigFile{OS: "linux", Architecture: "amd64"}, nil
}

func (i interruptedImage) RawConfigFile() ([]byte, error) {
	if i.config == nil {
		return nil, errors.New("secret config fetch error")
	}
	return i.config, nil
}

func (i interruptedImage) LayerByDigest(v1.Hash) (v1.Layer, error) {
	return nil, errors.New("secret layer fetch error")
}

func TestStagingSanitizesConfigAndLayerLookupFailures(t *testing.T) {
	for _, cfg := range [][]byte{nil, []byte(`{"os":"linux","architecture":"amd64"}`)} {
		store, err := Open(t.TempDir())
		require.NoError(t, err)
		var budget int64
		err = stageImage(store.dir, interruptedImage{config: cfg}, v1.Platform{OS: "linux", Architecture: "amd64"}, &budget, MaxArchiveBytes)
		require.EqualError(t, err, publicRegistryError)
		if cfg == nil {
			require.Zero(t, budget)
		} else {
			require.Equal(t, int64(len(cfg)+len("layer")), budget)
		}
		require.NoFileExists(t, filepath.Join(store.dir, "catalog.json"))
	}
}

// Keep the SDK's manifest parsing, digest checks and layer readers in the
// request path, including for graphs a conforming registry would never store.
type registryFixture map[string]v1.Descriptor

func (f registryFixture) RoundTrip(r *http.Request) (*http.Response, error) {
	resp := &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: http.NoBody}
	if r.URL.Path == "/v2/" {
		return resp, nil
	}
	d, ok := f[strings.TrimPrefix(r.URL.Path, "/v2/team/fixture/")]
	if !ok {
		resp.StatusCode = http.StatusNotFound
		return resp, nil
	}
	resp.Header.Set("Content-Type", string(d.MediaType))
	resp.Body = io.NopCloser(bytes.NewReader(d.Data))
	resp.ContentLength = int64(len(d.Data))
	return resp, nil
}

func inlineBlob(b []byte, media types.MediaType) v1.Descriptor {
	d := descriptor(b, media)
	d.Data = b
	return d
}

func jsonBlob(t *testing.T, v any, mt types.MediaType) v1.Descriptor {
	t.Helper()
	b, err := json.Marshal(v)
	require.NoError(t, err)
	return inlineBlob(b, mt)
}

func (f registryFixture) addManifest(d v1.Descriptor) v1.Descriptor {
	f["manifests/"+d.Digest.String()] = d
	d.Data = nil
	return d
}

func requireNoStaging(t *testing.T, dir string) {
	t.Helper()
	files, err := os.ReadDir(dir)
	require.NoError(t, err)
	for _, file := range files {
		require.False(t, strings.HasPrefix(file.Name(), "."), "left staging file %s", file.Name())
	}
}

func TestPullIndexConsistencyAndFirstMatchingVariant(t *testing.T) {
	isolateRegistryCredentials(t)
	p := v1.Platform{OS: "linux", Architecture: "amd64"}
	f := registryFixture{}
	index := func(kids ...v1.Descriptor) v1.Descriptor {
		return jsonBlob(t, v1.IndexManifest{SchemaVersion: 2, Manifests: kids}, types.OCIImageIndex)
	}
	config := jsonBlob(t, v1.ConfigFile{OS: p.OS, Architecture: p.Architecture, RootFS: v1.RootFS{Type: "layers"}}, types.OCIConfigJSON)
	first := f.addManifest(jsonBlob(t, v1.Manifest{SchemaVersion: 2, Config: config}, types.OCIManifestSchema1))
	first.Platform = &p
	absent := descriptor([]byte("absent"), types.OCIManifestSchema1)
	absent.Platform = &p
	shared := f.addManifest(index(first, absent))
	mismatch := shared
	mismatch.Size++
	deep := shared
	for range 17 {
		deep = f.addManifest(index(deep))
	}
	for _, tc := range []struct {
		name string
		root v1.Descriptor
		want string
	}{
		{"invalid JSON", inlineBlob([]byte("{"), types.OCIImageIndex), "unexpected end"},
		{"invalid schema", inlineBlob([]byte(`{"schemaVersion":1}`), types.OCIImageIndex), "invalid registry index schema"},
		{"missing child", index(absent), publicRegistryError},
		{"wrong child size", index(mismatch), "registry descriptor mismatch"},
		{"conflicting repeated index", index(shared, mismatch), "registry descriptor mismatch"},
		{"deep chain", index(deep), "nesting limit exceeded"},
		{"shared index and unavailable second match", index(shared, shared), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f["manifests/latest"] = tc.root
			recorder := &requestRecorder{RoundTripper: f}
			s, err := Open(t.TempDir(), WithTransport(recorder))
			require.NoError(t, err)
			err = s.Pull(t.Context(), fixtureRef, p)
			requireNoStaging(t, s.dir)
			if tc.want != "" {
				require.ErrorContains(t, err, tc.want)
				if tc.want == publicRegistryError {
					assertRegistryDiagnostic(t, err, "upstream_status", "manifest", http.StatusNotFound)
				}
				require.NoFileExists(t, filepath.Join(s.dir, "catalog.json"))
				return
			}
			require.NoError(t, err)
			a, err := s.Resolve(t.Context(), fixtureRef, p)
			require.NoError(t, err)
			require.Equal(t, tc.root.Digest, a.Root.Digest)
			require.Equal(t, first.Digest, a.Manifest.Digest)
			paths := strings.Join(recorder.snapshot(), "\n")
			require.Equal(t, 1, strings.Count(paths, shared.Digest.String()))
			require.NotContains(t, paths, absent.Digest.String())
		})
	}
}

func TestPullRejectsInvalidContentBeforePublishing(t *testing.T) {
	isolateRegistryCredentials(t)
	p := v1.Platform{OS: "linux", Architecture: "amd64"}
	layer := inlineBlob(snapshotRootFS(t), types.OCIUncompressedLayer)
	cfg := v1.ConfigFile{OS: p.OS, Architecture: p.Architecture, RootFS: v1.RootFS{Type: "layers", DiffIDs: []v1.Hash{layer.Digest}}}
	config := jsonBlob(t, cfg, types.OCIConfigJSON)
	badCfg := cfg.DeepCopy()
	badCfg.RootFS.DiffIDs[0] = config.Digest
	for _, tc := range []struct {
		name   string
		change func(*v1.Manifest, registryFixture)
		want   string
	}{
		{"unknown config size", func(m *v1.Manifest, f registryFixture) {
			f["blobs/"+config.Digest.String()] = config
			m.Config.Data, m.Config.Size = nil, -1
		}, "blob exceeds disk budget"},
		{"missing layer", func(m *v1.Manifest, _ registryFixture) {
			m.Layers[0].Data = nil
		}, publicRegistryError},
		{"corrupt layer", func(m *v1.Manifest, _ registryFixture) {
			m.Layers[0].Data = bytes.Repeat([]byte("x"), len(layer.Data))
		}, publicRegistryError},
		{"oversized layer", func(m *v1.Manifest, _ registryFixture) {
			m.Layers[0].Data, m.Layers[0].Size = nil, MaxArchiveBytes
		}, "pull exceeds disk budget"},
		{"invalid graph schema", func(m *v1.Manifest, _ registryFixture) {
			m.SchemaVersion = 1
		}, "invalid OCI manifest schema"},
		{"wrong expanded identity", func(m *v1.Manifest, _ registryFixture) {
			m.Config = jsonBlob(t, badCfg, types.OCIConfigJSON)
		}, "diffID mismatch"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := v1.Manifest{SchemaVersion: 2, Config: config, Layers: []v1.Descriptor{layer}}
			f := registryFixture{}
			tc.change(&m, f)
			f["manifests/latest"] = jsonBlob(t, m, types.OCIManifestSchema1)
			recorder := &requestRecorder{RoundTripper: f}
			s, err := Open(t.TempDir(), WithTransport(recorder))
			require.NoError(t, err)
			err = s.Pull(t.Context(), fixtureRef, p)
			require.ErrorContains(t, err, tc.want)
			if tc.name == "oversized layer" {
				require.False(t, pathHasDigest(recorder.snapshot(), layer.Digest))
			}
			requireNoStaging(t, s.dir)
			require.NoFileExists(t, filepath.Join(s.dir, "catalog.json"))
			files, err := os.ReadDir(filepath.Join(s.dir, "blobs", "sha256"))
			require.NoError(t, err)
			require.Empty(t, files)
		})
	}
}

func TestPullBudgetsIncludeNestedMetadataAndDownloadedContent(t *testing.T) {
	isolateRegistryCredentials(t)
	p := v1.Platform{OS: "linux", Architecture: "amd64"}
	f := registryFixture{}
	layer := inlineBlob(snapshotRootFS(t), types.OCIUncompressedLayer)
	f["blobs/"+layer.Digest.String()] = layer
	layer.Data = nil
	cfg := jsonBlob(t, v1.ConfigFile{
		OS: p.OS, Architecture: p.Architecture, RootFS: v1.RootFS{Type: "layers", DiffIDs: []v1.Hash{layer.Digest}},
	}, types.OCIConfigJSON)
	f["blobs/"+cfg.Digest.String()] = cfg
	cfg.Data = nil
	child := f.addManifest(jsonBlob(t, v1.Manifest{
		SchemaVersion: 2, Config: cfg, Layers: []v1.Descriptor{layer},
	}, types.OCIManifestSchema1))
	child.Platform = &p
	root := jsonBlob(t, v1.IndexManifest{SchemaVersion: 2, Manifests: []v1.Descriptor{child}}, types.OCIImageIndex)
	f["manifests/latest"] = root
	metadata := root.Size + child.Size
	total := metadata + cfg.Size + layer.Size
	for _, tc := range []struct {
		name  string
		count int
		bytes int64
		want  string
	}{
		{"descriptor count", 1, total, "descriptor limit"},
		{"aggregate metadata", 2, metadata - 1, "disk budget"},
		{"aggregate content", 2, total - 1, "disk budget"},
		{"exact limits", 2, total, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			recorder := &requestRecorder{RoundTripper: f}
			s, err := Open(t.TempDir(), WithTransport(recorder))
			require.NoError(t, err)
			err = s.pullBounded(t.Context(), fixtureRef, p, tc.count, tc.bytes)
			requireNoStaging(t, s.dir)
			if tc.want != "" {
				require.ErrorContains(t, err, tc.want)
				require.False(t, pathHasDigest(recorder.snapshot(), layer.Digest))
				require.NoFileExists(t, filepath.Join(s.dir, "catalog.json"))
				return
			}
			require.NoError(t, err)
			require.True(t, pathHasDigest(recorder.snapshot(), layer.Digest))
			a, err := s.Resolve(t.Context(), fixtureRef, p)
			require.NoError(t, err)
			require.Equal(t, child.Digest, a.Manifest.Digest)
		})
	}
}

func TestPullRejectsBadManifestAndInterruptedStaging(t *testing.T) {
	isolateRegistryCredentials(t)
	p := v1.Platform{OS: "linux", Architecture: "amd64"}
	f := registryFixture{"manifests/latest": inlineBlob([]byte("{"), types.OCIManifestSchema1)}
	s, err := Open(t.TempDir(), WithTransport(f))
	require.NoError(t, err)
	require.EqualError(t, s.Pull(t.Context(), fixtureRef, p), publicRegistryError)
	f["manifests/latest"] = inlineBlob(bytes.Repeat([]byte(" "), int(maxMetadataBytes+1)), types.OCIImageIndex)
	require.ErrorContains(t, s.Pull(t.Context(), fixtureRef, p), "metadata exceeds limit")
	f["manifests/latest"] = inlineBlob([]byte(`{"schemaVersion":2}`), types.OCIImageIndex)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	s.registryTransport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if strings.Contains(r.URL.Path, "/manifests/") {
			cancel()
		}
		return f.RoundTrip(r)
	})
	require.ErrorIs(t, s.Pull(ctx, fixtureRef, p), context.Canceled)
	s.registryTransport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if strings.Contains(r.URL.Path, "/manifests/") {
			stages, err := filepath.Glob(filepath.Join(s.dir, ".pull-*"))
			require.NoError(t, err)
			require.Len(t, stages, 1)
			require.NoError(t, os.Remove(filepath.Join(stages[0], "blobs", "sha256")))
		}
		return f.RoundTrip(r)
	})
	require.ErrorIs(t, s.Pull(t.Context(), fixtureRef, p), os.ErrNotExist)
	requireNoStaging(t, s.dir)
	require.NoFileExists(t, filepath.Join(s.dir, "catalog.json"))
}

func TestPullRejectsMalformedCredentialFileBeforeNetwork(t *testing.T) {
	isolateRegistryCredentials(t)
	dir := os.Getenv("DOCKER_CONFIG")
	require.NoError(t, os.MkdirAll(dir, 0700))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.json"), []byte(`{"auths":`), 0600))
	recorder := &requestRecorder{RoundTripper: registryFixture{}}
	s, err := Open(t.TempDir(), WithTransport(recorder))
	require.NoError(t, err)
	err = s.Pull(t.Context(), fixtureRef, v1.Platform{OS: "linux", Architecture: "amd64"})
	require.Error(t, err)
	assertRegistryDiagnostic(t, err, "authentication", "auth", 0)
	require.Empty(t, recorder.snapshot())
	requireNoStaging(t, s.dir)
}
