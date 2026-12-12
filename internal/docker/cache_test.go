package docker

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"opensbx/internal/images"
	"opensbx/internal/sandbox"
	"opensbx/internal/testsupport"

	v1 "github.com/google/go-containerregistry/pkg/v1"
)

func TestDockerMaterializeLoadsAndReusesVerifiedDaemonNativeImageID(t *testing.T) {
	ctx := context.Background()
	archive, platform := testsupport.OCIArchive(t)
	store, err := images.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Import(ctx, archive, "example.test/team/app:mutable", platform); err != nil {
		t.Fatal(err)
	}
	image, err := store.ResolveImage(ctx, "example.test/team/app:mutable", sandbox.Platform{OS: platform.OS, Architecture: platform.Architecture})
	if err != nil {
		t.Fatal(err)
	}
	dc, fixture := newDockerFixture(t)
	configureDockerCacheFixture(fixture, image)
	materialized, err := dc.Materialize(ctx, image)
	if err != nil {
		t.Fatal(err)
	}
	if materialized != fixture.cacheNativeID || materialized == image.ConfigDigest {
		t.Fatalf("Docker native handle=%q want daemon ID %q distinct from source config digest %q", materialized, fixture.cacheNativeID, image.ConfigDigest)
	}
	fixture.mu.Lock()
	loadedArchive := append([]byte(nil), fixture.loadedArchive...)
	requests := append([]string(nil), fixture.requests...)
	fixture.mu.Unlock()
	if len(loadedArchive) == 0 {
		t.Fatal("materializer did not send a Docker archive")
	}
	tr := tar.NewReader(bytes.NewReader(loadedArchive))
	var tags []string
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if h.Name == "manifest.json" {
			var manifest []struct {
				RepoTags []string `json:"RepoTags"`
			}
			if err := json.NewDecoder(tr).Decode(&manifest); err != nil {
				t.Fatal(err)
			}
			if len(manifest) > 0 {
				tags = manifest[0].RepoTags
			}
			break
		}
	}
	wantTag := "localhost/opensbx-cache:" + strings.TrimPrefix(image.ManifestDigest, "sha256:")
	if len(tags) != 1 || tags[0] != wantTag {
		t.Fatalf("Docker archive tags=%v want content-pinned %q", tags, wantTag)
	}
	loadCount, inspectCount, saveCount := 0, 0, 0
	wantInspect := "GET /images/" + fixture.cacheTag + "/json"
	for _, req := range requests {
		if req == "POST /images/load" {
			loadCount++
		}
		if req == wantInspect {
			inspectCount++
		}
		if req == "GET /images/get" {
			saveCount++
		}
	}
	if loadCount != 1 || inspectCount != 2 || saveCount != 1 {
		t.Fatalf("cache miss/load/verify requests=%v, want one load, two exact-tag inspections and one archive export", requests)
	}
	if got, err := dc.Materialize(ctx, image); err != nil || got != fixture.cacheNativeID {
		t.Fatalf("cache hit handle=%q err=%v", got, err)
	}
	fixture.mu.Lock()
	loadCount, inspectCount, saveCount = 0, 0, 0
	for _, req := range fixture.requests {
		if req == "POST /images/load" {
			loadCount++
		}
		if req == wantInspect {
			inspectCount++
		}
		if req == "GET /images/get" {
			saveCount++
		}
	}
	finalRequests := append([]string(nil), fixture.requests...)
	fixture.mu.Unlock()
	if loadCount != 1 || inspectCount != 3 || saveCount != 2 {
		t.Fatalf("verified cache hit must inspect/export actual daemon content without import: requests=%v", finalRequests)
	}
}

func TestDockerMaterializeReportsLoadStreamAndPostLoadVerificationFailures(t *testing.T) {
	archive, platform := testsupport.OCIArchive(t)
	store, err := images.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	const ref = "example.test/team/cache-errors:latest"
	if err := store.Import(context.Background(), archive, ref, platform); err != nil {
		t.Fatal(err)
	}
	image, err := store.ResolveImage(context.Background(), ref, sandbox.Platform{OS: platform.OS, Architecture: platform.Architecture})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name         string
		loadBody     string
		loadStatus   int
		inspectID    string
		inspectCodes []int
		want         string
	}{
		{name: "daemon load error", loadBody: `{"error":"synthetic daemon rejection"}` + "\n", want: "synthetic daemon rejection"},
		{name: "Docker API load failure", loadStatus: http.StatusInternalServerError, want: "fixture error"},
		{name: "malformed load stream", loadBody: `{"error":`, want: "unexpected EOF"},
		{name: "post-load inspect failure", inspectCodes: []int{404, 500}, want: "fixture error"},
		{name: "post-load invalid native ID", inspectID: "sha256:wrong-config", want: "no immutable image ID"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, fixture := newDockerFixture(t)
			configureDockerCacheFixture(fixture, image)
			fixture.cacheLoadBody = tc.loadBody
			fixture.cacheInspectID = tc.inspectID
			if tc.loadStatus != 0 {
				fixture.fail["POST /images/load"] = tc.loadStatus
			}
			if len(tc.inspectCodes) != 0 {
				fixture.responses = make(map[string][]int)
				fixture.responses["GET /images/"+fixture.cacheTag+"/json"] = append([]int(nil), tc.inspectCodes...)
			}
			if _, err := client.Materialize(context.Background(), image); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Materialize() error=%v want substring %q", err, tc.want)
			}
		})
	}
}

func TestDockerMaterializeSupportsClassicAndContainerdNativeIDs(t *testing.T) {
	for _, mode := range []string{"classic-config-id", "containerd-native-id"} {
		t.Run(mode, func(t *testing.T) {
			image := dockerCacheTestImage(t)
			nativeID := "sha256:" + strings.Repeat("c", 64)
			if mode == "classic-config-id" {
				nativeID = image.ConfigDigest
			}
			client, fixture := newDockerFixture(t)
			configureDockerCacheFixtureWithID(fixture, image, nativeID)
			got, err := client.Materialize(context.Background(), image)
			if err != nil || got != nativeID {
				t.Fatalf("Materialize() native ID=%q err=%v want actual daemon ID %q", got, err, nativeID)
			}
		})
	}
}

func TestDockerMaterializeRejectsUnverifiedExistingPrivateCacheWithoutChangingIt(t *testing.T) {
	for _, tc := range []struct {
		name      string
		mutate    func(*testing.T, []byte, sandbox.Image) ([]byte, sandbox.Image, string)
		mode      string
		wantError string
	}{
		{name: "wrong config", mutate: func(t *testing.T, _ []byte, _ sandbox.Image) ([]byte, sandbox.Image, string) {
			return dockerArchiveForImage(t, dockerCacheTestImage(t)), sandbox.Image{}, "config digest mismatch"
		}},
		{name: "wrong platform", mutate: func(_ *testing.T, archive []byte, image sandbox.Image) ([]byte, sandbox.Image, string) {
			image.Platform.OS = "windows"
			return archive, image, "platform mismatch"
		}},
		{name: "changed layer bytes", mutate: func(t *testing.T, archive []byte, image sandbox.Image) ([]byte, sandbox.Image, string) {
			return mutateDockerLayerBytes(t, archive), image, "layer content mismatch"
		}},
		{name: "truncated archive", mutate: func(_ *testing.T, archive []byte, image sandbox.Image) ([]byte, sandbox.Image, string) {
			return archive[:len(archive)/2], image, ""
		}},
		{name: "manifest layer count differs from config", mutate: func(t *testing.T, archive []byte, image sandbox.Image) ([]byte, sandbox.Image, string) {
			return mutateDockerArchiveLayers(t, archive, nil), image, "layer count mismatch"
		}},
		{name: "oversized advertised export without allocating its declared body", mutate: func(_ *testing.T, archive []byte, image sandbox.Image) ([]byte, sandbox.Image, string) {
			return archive, image, ""
		}, mode: "oversized-advertised"},
		{name: "reader failure during export", mutate: func(_ *testing.T, archive []byte, image sandbox.Image) ([]byte, sandbox.Image, string) {
			return archive, image, ""
		}, mode: "truncated-reader"},
		{name: "Docker image-save API failure", mutate: func(_ *testing.T, archive []byte, image sandbox.Image) ([]byte, sandbox.Image, string) {
			return archive, image, ""
		}, mode: "status-error", wantError: "fixture image-save error"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			image := dockerCacheTestImage(t)
			client, fixture, validArchive := seedDockerCacheFixture(t, image)
			badArchive, candidate, wantErr := tc.mutate(t, validArchive, image)
			if tc.wantError != "" {
				wantErr = tc.wantError
			}
			if tc.name == "wrong config" {
				badArchive = dockerArchiveForImage(t, dockerCacheTestImage(t))
				candidate = image
			}
			fixture.mu.Lock()
			fixture.cacheSavedArchive = badArchive
			fixture.cacheSaveMode = tc.mode
			originalNativeID := fixture.cacheNativeID
			originalArchive := append([]byte(nil), fixture.loadedArchive...)
			fixture.mu.Unlock()
			if candidate.ConfigDigest == "" {
				candidate = image
			}
			_, err := client.Materialize(context.Background(), candidate)
			if err == nil || wantErr != "" && !strings.Contains(err.Error(), wantErr) {
				t.Fatalf("Materialize() error=%v want rejection containing %q", err, wantErr)
			}
			fixture.mu.Lock()
			defer fixture.mu.Unlock()
			loads := 0
			for _, request := range fixture.requests {
				if request == "POST /images/load" {
					loads++
				}
			}
			if loads != 1 || fixture.cacheNativeID != originalNativeID || !bytes.Equal(fixture.loadedArchive, originalArchive) {
				t.Fatalf("failed cache verification mutated the stale private tag: loads=%d id=%s archiveSame=%t", loads, fixture.cacheNativeID, bytes.Equal(fixture.loadedArchive, originalArchive))
			}
		})
	}
}

type imageConfigError struct {
	v1.Image
	err error
}

func (i imageConfigError) ConfigName() (v1.Hash, error) { return v1.Hash{}, i.err }

func TestDockerMaterializeStopsBeforeLoadForInvalidPinnedTagOrUnreadableOCIConfig(t *testing.T) {
	archive, platform := testsupport.OCIArchive(t)
	store, err := images.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	const ref = "example.test/team/materialize-boundaries:latest"
	if err := store.Import(context.Background(), archive, ref, platform); err != nil {
		t.Fatal(err)
	}
	image, err := store.ResolveImage(context.Background(), ref, sandbox.Platform{OS: platform.OS, Architecture: platform.Architecture})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		edit func(*sandbox.Image)
		want string
	}{
		{name: "invalid content pin", edit: func(image *sandbox.Image) { image.ManifestDigest = "not a valid digest" }, want: "tag can only contain"},
		{name: "unreadable OCI config", edit: func(image *sandbox.Image) {
			image.Content = imageConfigError{Image: image.Content, err: errors.New("synthetic config read failure")}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, fixture := newDockerFixture(t)
			candidate := image
			tc.edit(&candidate)
			_, err := client.Materialize(context.Background(), candidate)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Materialize() error=%v want substring %q", err, tc.want)
			}
			fixture.mu.Lock()
			defer fixture.mu.Unlock()
			for _, request := range fixture.requests {
				if request == "POST /images/load" {
					t.Fatalf("invalid local content reached Docker image load: %v", fixture.requests)
				}
			}
		})
	}
}
