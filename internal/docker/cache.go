package docker

import (
	"archive/tar"
	"bufio"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/containerd/errdefs"
	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/tarball"
	"github.com/klauspost/compress/zstd"
	"opensbx/internal/images"
	"opensbx/internal/runtimeio"
	"opensbx/internal/sandbox"
)

// ImageExists checks if an image exists locally.
func (c *Client) ImageExists(ctx context.Context, image string) (bool, error) {
	_, err := c.cli.ImageInspect(ctx, image)
	if err != nil {
		if errdefs.IsNotFound(err) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// Serialize each private tag across clients. External tag changes are harmless:
// verification and subsequent creation use the inspected immutable ID, not the tag.
var materializeLocks runtimeio.KeyLocks

// A proof binds every byte of a previously verified Docker export to its
// source. Never key a hit on a tag, native ID or advertised layer metadata.
type exportProof struct {
	manifest, config, archive v1.Hash
	platform                  sandbox.Platform
}

type verifiedExports struct {
	mu      sync.Mutex
	entries map[exportProof]struct{}
}

func (v *verifiedExports) contains(proof exportProof) bool {
	v.mu.Lock()
	defer v.mu.Unlock()
	_, ok := v.entries[proof]
	return ok
}

func (v *verifiedExports) remember(proof exportProof) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.entries == nil || len(v.entries) >= 64 {
		v.entries = make(map[exportProof]struct{})
	}
	v.entries[proof] = struct{}{}
}

func (c *Client) Materialize(ctx context.Context, image sandbox.Image) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	tag, err := name.NewTag("localhost/opensbx-cache:" + strings.TrimPrefix(image.ManifestDigest, "sha256:"))
	if err != nil {
		return "", err
	}
	release, err := materializeLocks.Acquire(ctx, tag.String())
	if err != nil {
		return "", err
	}
	defer release()
	dir, err := os.MkdirTemp("", "opensbx-cache-*")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(dir)
	// A classic store uses config IDs; a containerd store may use a synthesized
	// manifest or index ID. Neither the private tag nor its native ID proves that
	// the selected source content survived the archive conversion.
	result, inspectErr := c.cli.ImageInspect(ctx, tag.String())
	if inspectErr == nil {
		return c.verifyCache(ctx, image, result.ID, dir)
	}
	if !errdefs.IsNotFound(inspectErr) {
		return "", inspectErr
	}
	path := filepath.Join(dir, "image.tar")
	archive, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return "", err
	}
	if err := writeCacheArchive(tag, image.Content, archive); err != nil {
		return "", err
	}
	if err := c.loadCacheArchive(ctx, path); err != nil {
		return "", err
	}
	result, err = c.cli.ImageInspect(ctx, tag.String())
	if err != nil {
		return "", err
	}
	return c.verifyCache(ctx, image, result.ID, dir)
}

// Finish the local archive before allowing Docker to read it. A failed
// conversion takes precedence over any subsequent close error.
func writeCacheArchive(tag name.Tag, image v1.Image, archive io.WriteCloser) error {
	err := writeImageArchive(tag, image, archive)
	closeErr := archive.Close()
	if err != nil {
		return err
	}
	return closeErr
}

func (c *Client) loadCacheArchive(ctx context.Context, path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	loaded, err := c.cli.ImageLoad(ctx, f)
	if err != nil {
		return err
	}
	defer loaded.Close()
	return checkImageResponse(loaded)
}

func checkImageResponse(r io.Reader) error {
	dec := json.NewDecoder(io.LimitReader(r, 16<<20))
	for {
		var message struct {
			Error string `json:"error"`
		}
		err := dec.Decode(&message)
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		if message.Error != "" {
			return errors.New(message.Error)
		}
	}
}

func (c *Client) verifyCache(ctx context.Context, image sandbox.Image, id, dir string) (string, error) {
	h, err := v1.NewHash(id)
	if err != nil || h.Algorithm != "sha256" || len(h.Hex) != 64 || strings.Trim(h.Hex, "0123456789abcdef") != "" {
		return "", errors.New("runtime: Docker cache has no immutable image ID")
	}
	// Bind the expected config to the selected source manifest, not just to a
	// caller-supplied config digest. Docker archives can change compression and
	// manifest media types, so verify config bytes and ordered uncompressed layers.
	manifest, err := image.Content.Digest()
	if err != nil {
		return "", err
	}
	config, err := image.Content.ConfigName()
	if err != nil {
		return "", err
	}
	if manifest.String() != image.ManifestDigest || config.String() != image.ConfigDigest {
		return "", errors.New("runtime: Docker cache source manifest/config mismatch")
	}
	saved, err := c.cli.ImageSave(ctx, []string{id})
	if err != nil {
		return "", err
	}
	defer saved.Close()
	path := filepath.Join(dir, "verified.tar")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return "", err
	}
	digest, err := saveCacheExport(ctx, f, saved, images.MaxArchiveBytes)
	if err != nil {
		return "", err
	}
	proof := exportProof{manifest: manifest, config: config, archive: digest, platform: image.Platform}
	if c.exports.contains(proof) {
		return id, nil
	}
	exported, err := tarball.ImageFromPath(path, nil)
	if err != nil {
		return "", err
	}
	if err := verifyCacheContents(ctx, path, exported, proof); err != nil {
		return "", err
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	c.exports.remember(proof)
	return id, nil
}

func verifyCacheContents(ctx context.Context, path string, exported v1.Image, proof exportProof) error {
	actualConfig, err := exported.ConfigName()
	if err != nil {
		return err
	}
	if actualConfig != proof.config {
		return errors.New("runtime: Docker cache config digest mismatch")
	}
	cfg, err := exported.ConfigFile()
	if err != nil {
		return err
	}
	variant := cfg.Variant
	if cfg.Architecture == "arm64" && variant == "v8" || cfg.Architecture == "amd64" && variant == "v1" {
		variant = ""
	}
	wantVariant := proof.platform.Variant
	if proof.platform.Architecture == "arm64" && wantVariant == "v8" || proof.platform.Architecture == "amd64" && wantVariant == "v1" {
		wantVariant = ""
	}
	if cfg.OS != proof.platform.OS || cfg.Architecture != proof.platform.Architecture || variant != wantVariant {
		return errors.New("runtime: Docker cache platform mismatch")
	}
	archiveManifest, err := tarball.LoadManifest(func() (io.ReadCloser, error) { return os.Open(path) })
	if err != nil {
		return err
	}
	if len(archiveManifest) != 1 || cfg.RootFS.Type != "layers" || len(archiveManifest[0].Layers) != len(cfg.RootFS.DiffIDs) {
		return errors.New("runtime: Docker cache layer count mismatch")
	}
	return verifyCacheLayers(ctx, path, archiveManifest[0].Layers, cfg.RootFS.DiffIDs)
}

// saveCacheExport owns dst. Only return a digest after the entire export has
// been written and closed within the disk budget.
func saveCacheExport(ctx context.Context, dst io.WriteCloser, src io.Reader, budget int64) (v1.Hash, error) {
	digest, n, copyErr := v1.SHA256(io.TeeReader(io.LimitReader(src, budget+1), dst))
	closeErr := dst.Close()
	// Cancellation can close the HTTP body while Copy is blocked. Preserve the
	// caller's context error instead of leaking the resulting transport error.
	if err := ctx.Err(); err != nil {
		return v1.Hash{}, err
	}
	if copyErr != nil {
		return v1.Hash{}, copyErr
	}
	if closeErr != nil {
		return v1.Hash{}, closeErr
	}
	if n > budget {
		return v1.Hash{}, errors.New("runtime: Docker cache export exceeds disk budget")
	}
	return digest, nil
}

// Hash actual archive entries, not Layer.DiffID metadata. In particular, an
// image abstraction may resolve repeated DiffIDs to the first matching layer,
// hiding different bytes in a later archive entry with the same claimed DiffID.
func verifyCacheLayers(ctx context.Context, path string, paths []string, diffIDs []v1.Hash) error {
	wanted := make(map[string]v1.Hash, len(paths))
	for i, path := range paths {
		path = strings.TrimPrefix(path, "./")
		if previous, ok := wanted[path]; ok && previous != diffIDs[i] {
			return errors.New("runtime: Docker cache conflicting layer identities")
		}
		wanted[path] = diffIDs[i]
	}
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	tr := tar.NewReader(cacheContextReader{ctx, f})
	seen := make(map[string]bool, len(wanted))
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		entry := strings.TrimPrefix(h.Name, "./")
		want, ok := wanted[entry]
		if !ok {
			continue
		}
		if seen[entry] || h.Typeflag != tar.TypeReg {
			return errors.New("runtime: Docker cache layers must be unique regular files")
		}
		seen[entry] = true
		actual, err := cacheLayerHash(ctx, tr)
		if err != nil {
			return err
		}
		if actual != want {
			return errors.New("runtime: Docker cache layer content mismatch")
		}
	}
	if len(seen) != len(wanted) {
		return errors.New("runtime: Docker cache layer missing")
	}
	return nil
}

func cacheLayerHash(ctx context.Context, input io.Reader) (v1.Hash, error) {
	return cacheLayerHashBudget(ctx, input, images.MaxArchiveBytes)
}

func cacheLayerHashBudget(ctx context.Context, input io.Reader, budget int64) (v1.Hash, error) {
	b := bufio.NewReader(input)
	magic, _ := b.Peek(4)
	var r io.Reader = b
	if len(magic) >= 2 && magic[0] == 0x1f && magic[1] == 0x8b {
		gz, err := gzip.NewReader(b)
		if err != nil {
			return v1.Hash{}, err
		}
		defer gz.Close()
		r = gz
	} else if string(magic) == "\x28\xb5\x2f\xfd" {
		z, err := zstd.NewReader(b, zstd.WithDecoderMaxMemory(64<<20), zstd.WithDecoderConcurrency(1))
		if err != nil {
			return v1.Hash{}, err
		}
		defer z.Close()
		r = z
	}
	hash, size, err := v1.SHA256(io.LimitReader(cacheContextReader{ctx, r}, budget+1))
	if err == nil && size > budget {
		err = errors.New("runtime: Docker cache expanded layer exceeds budget")
	}
	return hash, err
}

type cacheContextReader struct {
	ctx context.Context
	io.Reader
}

func (r cacheContextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.Reader.Read(p)
}
