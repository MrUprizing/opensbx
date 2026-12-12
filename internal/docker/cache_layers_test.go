package docker

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"opensbx/internal/sandbox"

	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/klauspost/compress/zstd"
)

func TestDockerMaterializeClosesLayerStreamsAfterArchiveConversion(t *testing.T) {
	for _, tc := range []struct {
		name      string
		readError error
	}{
		{name: "success"},
		{name: "archive conversion error", readError: errors.New("injected compressed layer read failure")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := dockerCacheTestImage(t)
			layers, err := base.Content.Layers()
			if err != nil {
				t.Fatal(err)
			}
			if len(layers) == 0 {
				t.Fatal("fixture image has no layers")
			}
			tracked := &trackedCompressedLayer{Layer: layers[0], readError: tc.readError}
			content := &trackedLayerImage{Image: base.Content, layer: tracked}
			base.Content = content
			client, fixture := newDockerFixture(t)
			configureDockerCacheFixture(fixture, base)

			_, materializeErr := client.Materialize(context.Background(), base)
			if tc.readError == nil && materializeErr != nil {
				t.Fatalf("Materialize() error = %v", materializeErr)
			}
			if tc.readError != nil && !errors.Is(materializeErr, tc.readError) {
				t.Fatalf("Materialize() error = %v, want original layer read error", materializeErr)
			}
			if opened, closed := tracked.counts(); opened != 1 || closed != 1 {
				t.Fatalf("compressed layer stream opened/closed = %d/%d, want 1/1 before Materialize returns", opened, closed)
			}
		})
	}
}

type trackedLayerImage struct {
	v1.Image
	layer v1.Layer
}

func (i *trackedLayerImage) Layers() ([]v1.Layer, error) {
	layers, err := i.Image.Layers()
	if err != nil {
		return nil, err
	}
	if len(layers) == 0 {
		return layers, nil
	}
	return append([]v1.Layer{i.layer}, layers[1:]...), nil
}

type trackedCompressedLayer struct {
	v1.Layer
	mu        sync.Mutex
	opened    int
	closed    int
	readError error
}

func (l *trackedCompressedLayer) Compressed() (io.ReadCloser, error) {
	r, err := l.Layer.Compressed()
	if err != nil {
		return nil, err
	}
	l.mu.Lock()
	l.opened++
	l.mu.Unlock()
	var reader io.Reader = r
	if l.readError != nil {
		reader = failingLayerReader{err: l.readError}
	}
	return &trackedLayerReadCloser{Reader: reader, closer: r, onClose: func() {
		l.mu.Lock()
		l.closed++
		l.mu.Unlock()
	}}, nil
}

func (l *trackedCompressedLayer) counts() (int, int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.opened, l.closed
}

type trackedLayerReadCloser struct {
	io.Reader
	closer  io.Closer
	onClose func()
	once    sync.Once
}

func (r *trackedLayerReadCloser) Close() error {
	var err error
	r.once.Do(func() {
		err = r.closer.Close()
		r.onClose()
	})
	return err
}

type failingLayerReader struct{ err error }

func (r failingLayerReader) Read([]byte) (int, error) { return 0, r.err }

func TestDockerCacheVerifierBindsExpectedSourceManifestAndConfig(t *testing.T) {
	image := dockerCacheTestImage(t)
	client, fixture, _ := seedDockerCacheFixture(t, image)
	for _, tc := range []struct {
		name string
		edit func(*sandbox.Image)
		want string
	}{
		{name: "manifest pin", edit: func(image *sandbox.Image) { image.ManifestDigest = "sha256:" + strings.Repeat("0", 64) }, want: "source manifest/config mismatch"},
		{name: "config pin", edit: func(image *sandbox.Image) { image.ConfigDigest = "sha256:" + strings.Repeat("0", 64) }, want: "source manifest/config mismatch"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			candidate := image
			tc.edit(&candidate)
			_, err := client.verifyCache(context.Background(), candidate, fixture.cacheNativeID, t.TempDir())
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("verifyCache() error=%v want %q", err, tc.want)
			}
		})
	}
}

func TestDockerVerifyCacheLayersRejectsDuplicateNonregularAndMissingEntries(t *testing.T) {
	image := dockerCacheTestImage(t)
	_, _, archive := seedDockerCacheFixture(t, image)
	manifest := dockerArchiveManifest(t, archive)
	if len(manifest) != 1 || len(manifest[0].Layers) == 0 {
		t.Fatalf("expected one archive manifest with a layer: %+v", manifest)
	}
	layerPath := manifest[0].Layers[0]
	config, err := image.Content.ConfigFile()
	if err != nil || len(config.RootFS.DiffIDs) == 0 {
		t.Fatalf("read source rootfs diff IDs: %+v err=%v", config, err)
	}
	diffID := config.RootFS.DiffIDs[0]
	for _, tc := range []struct {
		name    string
		archive []byte
		paths   []string
		diffIDs []v1.Hash
		want    string
	}{
		{name: "duplicate archive entry", archive: duplicateDockerLayerEntry(t, archive, layerPath), paths: []string{layerPath}, diffIDs: []v1.Hash{diffID}, want: "unique regular files"},
		{name: "nonregular archive entry", archive: changeDockerLayerToDirectory(t, archive, layerPath), paths: []string{layerPath}, diffIDs: []v1.Hash{diffID}, want: "unique regular files"},
		{name: "referenced layer absent", archive: archive, paths: []string{"missing/layer.tar"}, diffIDs: []v1.Hash{diffID}, want: "layer missing"},
		{name: "conflicting identities for duplicate path", archive: archive, paths: []string{layerPath, layerPath}, diffIDs: []v1.Hash{diffID, v1.Hash{Algorithm: "sha256", Hex: strings.Repeat("0", 64)}}, want: "conflicting layer identities"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "verified.tar")
			if err := os.WriteFile(path, tc.archive, 0600); err != nil {
				t.Fatal(err)
			}
			err := verifyCacheLayers(context.Background(), path, tc.paths, tc.diffIDs)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("verifyCacheLayers() error=%v want %q", err, tc.want)
			}
		})
	}
}

func TestDockerCacheLayerHashAcceptsPlainGzipAndZstdAndRejectsCorruption(t *testing.T) {
	plain := []byte("small synthetic uncompressed layer")
	want, _, err := v1.SHA256(bytes.NewReader(plain))
	if err != nil {
		t.Fatal(err)
	}
	var gzipBytes bytes.Buffer
	gz := gzip.NewWriter(&gzipBytes)
	if _, err := gz.Write(plain); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	encoder, err := zstd.NewWriter(nil, zstd.WithEncoderConcurrency(1))
	if err != nil {
		t.Fatal(err)
	}
	zstdBytes := encoder.EncodeAll(plain, nil)
	encoder.Close()
	for _, tc := range []struct {
		name string
		data []byte
	}{
		{name: "plain", data: plain},
		{name: "gzip", data: gzipBytes.Bytes()},
		{name: "zstd", data: zstdBytes},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := cacheLayerHash(context.Background(), bytes.NewReader(tc.data))
			if err != nil || got != want {
				t.Fatalf("cacheLayerHash()=%s err=%v want %s", got, err, want)
			}
		})
	}
	if _, err := cacheLayerHash(context.Background(), bytes.NewReader([]byte{0x1f, 0x8b, 0, 0})); err == nil {
		t.Fatal("corrupt gzip layer accepted")
	}
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := cacheLayerHash(canceled, bytes.NewReader(plain)); !errors.Is(err, context.Canceled) {
		t.Fatalf("cacheLayerHash() canceled read error=%v want context.Canceled", err)
	}
}
