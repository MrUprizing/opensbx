package docker

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"opensbx/internal/images"
	"opensbx/internal/sandbox"
	"opensbx/internal/testsupport"

	"github.com/google/go-containerregistry/pkg/name"
)

func configureDockerCacheFixture(fixture *dockerAPIFixture, image sandbox.Image) {
	fixture.cacheDigest = image.ConfigDigest
	fixture.cacheTag = "localhost/opensbx-cache:" + strings.TrimPrefix(image.ManifestDigest, "sha256:")
	fixture.cacheNativeID = "sha256:" + strings.Repeat("b", 64)
}

func configureDockerCacheFixtureWithID(fixture *dockerAPIFixture, image sandbox.Image, nativeID string) {
	configureDockerCacheFixture(fixture, image)
	fixture.cacheNativeID = nativeID
}

func dockerCacheTestImage(t *testing.T) sandbox.Image {
	t.Helper()
	archive, platform := testsupport.OCIArchive(t)
	store, err := images.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	const ref = "example.test/team/cache-verification:latest"
	if err := store.Import(context.Background(), archive, ref, platform); err != nil {
		t.Fatal(err)
	}
	image, err := store.ResolveImage(context.Background(), ref, sandbox.Platform{OS: platform.OS, Architecture: platform.Architecture})
	if err != nil {
		t.Fatal(err)
	}
	return image
}

func seedDockerCacheFixture(t *testing.T, image sandbox.Image) (*Client, *dockerAPIFixture, []byte) {
	t.Helper()
	client, fixture := newDockerFixture(t)
	configureDockerCacheFixture(fixture, image)
	if _, err := client.Materialize(context.Background(), image); err != nil {
		t.Fatalf("seed valid verified Docker cache: %v", err)
	}
	fixture.mu.Lock()
	archive := append([]byte(nil), fixture.loadedArchive...)
	fixture.mu.Unlock()
	if len(archive) == 0 {
		t.Fatal("Docker fixture did not retain its imported archive")
	}
	return client, fixture, archive
}

func dockerArchiveForImage(t *testing.T, image sandbox.Image) []byte {
	t.Helper()
	path := filepath.Join(t.TempDir(), "image.tar")
	tag, err := name.NewTag("localhost/cache-fixture:verification")
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := writeImageArchive(tag, image.Content, f); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	archive, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return archive
}

func mutateDockerLayerBytes(t *testing.T, archive []byte) []byte {
	t.Helper()
	reader := tar.NewReader(bytes.NewReader(archive))
	var entries []struct {
		header *tar.Header
		body   []byte
	}
	var layerPaths []string
	for {
		header, err := reader.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(reader)
		if err != nil {
			t.Fatal(err)
		}
		entries = append(entries, struct {
			header *tar.Header
			body   []byte
		}{header: header, body: body})
		if header.Name == "manifest.json" {
			var manifest []struct {
				Layers []string `json:"Layers"`
			}
			if err := json.Unmarshal(body, &manifest); err != nil || len(manifest) != 1 || len(manifest[0].Layers) == 0 {
				t.Fatalf("read Docker archive layer paths: manifest=%+v err=%v", manifest, err)
			}
			layerPaths = manifest[0].Layers
		}
	}
	if len(layerPaths) == 0 {
		t.Fatal("Docker archive has no layer entries")
	}
	var out bytes.Buffer
	writer := tar.NewWriter(&out)
	mutated := false
	for _, entry := range entries {
		body := append([]byte(nil), entry.body...)
		if entry.header.Name == layerPaths[0] {
			compressed, err := gzip.NewReader(bytes.NewReader(body))
			if err != nil {
				t.Fatal(err)
			}
			layerBytes, err := io.ReadAll(compressed)
			_ = compressed.Close()
			if err != nil || len(layerBytes) == 0 {
				t.Fatalf("read first compressed Docker layer: len=%d err=%v", len(layerBytes), err)
			}
			layerBytes[len(layerBytes)/2] ^= 0xff
			var recompressed bytes.Buffer
			writer := gzip.NewWriter(&recompressed)
			if _, err := writer.Write(layerBytes); err != nil {
				t.Fatal(err)
			}
			if err := writer.Close(); err != nil {
				t.Fatal(err)
			}
			body = recompressed.Bytes()
			mutated = true
		}
		header := *entry.header
		header.Size = int64(len(body))
		if err := writer.WriteHeader(&header); err != nil {
			t.Fatal(err)
		}
		if _, err := writer.Write(body); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	if !mutated {
		t.Fatal("did not find a Docker layer to mutate")
	}
	return out.Bytes()
}

type dockerArchiveEntry struct {
	header tar.Header
	body   []byte
}

func dockerArchiveEntries(t *testing.T, archive []byte) []dockerArchiveEntry {
	t.Helper()
	reader := tar.NewReader(bytes.NewReader(archive))
	var entries []dockerArchiveEntry
	for {
		header, err := reader.Next()
		if err == io.EOF {
			return entries
		}
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(reader)
		if err != nil {
			t.Fatal(err)
		}
		entries = append(entries, dockerArchiveEntry{header: *header, body: body})
	}
}

func writeDockerArchive(t *testing.T, entries []dockerArchiveEntry) []byte {
	t.Helper()
	var output bytes.Buffer
	writer := tar.NewWriter(&output)
	for _, entry := range entries {
		header := entry.header
		header.Size = int64(len(entry.body))
		if err := writer.WriteHeader(&header); err != nil {
			t.Fatal(err)
		}
		if _, err := writer.Write(entry.body); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	return output.Bytes()
}

func dockerArchiveManifest(t *testing.T, archive []byte) []struct {
	Config   string   `json:"Config"`
	RepoTags []string `json:"RepoTags"`
	Layers   []string `json:"Layers"`
} {
	t.Helper()
	for _, entry := range dockerArchiveEntries(t, archive) {
		if entry.header.Name == "manifest.json" {
			var manifest []struct {
				Config   string   `json:"Config"`
				RepoTags []string `json:"RepoTags"`
				Layers   []string `json:"Layers"`
			}
			if err := json.Unmarshal(entry.body, &manifest); err != nil {
				t.Fatal(err)
			}
			return manifest
		}
	}
	t.Fatal("Docker archive has no manifest.json")
	return nil
}

func mutateDockerArchiveLayers(t *testing.T, archive []byte, layers []string) []byte {
	t.Helper()
	entries := dockerArchiveEntries(t, archive)
	for i := range entries {
		if entries[i].header.Name != "manifest.json" {
			continue
		}
		manifest := dockerArchiveManifest(t, archive)
		if len(manifest) != 1 {
			t.Fatalf("want one archive image manifest, got %d", len(manifest))
		}
		manifest[0].Layers = append([]string(nil), layers...)
		entries[i].body, _ = json.Marshal(manifest)
		return writeDockerArchive(t, entries)
	}
	t.Fatal("Docker archive has no manifest.json to mutate")
	return nil
}

func duplicateDockerLayerEntry(t *testing.T, archive []byte, layerPath string) []byte {
	t.Helper()
	entries := dockerArchiveEntries(t, archive)
	for _, entry := range entries {
		if entry.header.Name == layerPath {
			entries = append(entries, entry)
			return writeDockerArchive(t, entries)
		}
	}
	t.Fatalf("Docker archive has no layer entry %q", layerPath)
	return nil
}

func changeDockerLayerToDirectory(t *testing.T, archive []byte, layerPath string) []byte {
	t.Helper()
	entries := dockerArchiveEntries(t, archive)
	for i := range entries {
		if entries[i].header.Name == layerPath {
			entries[i].header.Typeflag = tar.TypeDir
			entries[i].header.Size = 0
			entries[i].body = nil
			return writeDockerArchive(t, entries)
		}
	}
	t.Fatalf("Docker archive has no layer entry %q", layerPath)
	return nil
}
