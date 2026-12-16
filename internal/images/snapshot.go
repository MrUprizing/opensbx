package images

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"

	"opensbx/internal/sandbox"

	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/types"
)

const MaxSnapshotBytes int64 = 4 << 30

// Snapshot content is private to the execution DB. No public reference, tag
// resolution or shared blob deletion is involved, including for temporary clones.
func manifestAt(dir, digest string) (v1.Descriptor, error) {
	hash, err := v1.NewHash(digest)
	if err != nil {
		return v1.Descriptor{}, err
	}
	p, err := blobPath(dir, hash)
	if err != nil {
		return v1.Descriptor{}, err
	}
	info, err := os.Lstat(p)
	if err != nil {
		return v1.Descriptor{}, err
	}
	if !info.Mode().IsRegular() {
		return v1.Descriptor{}, errors.New("snapshot manifest is not a regular file")
	}
	return v1.Descriptor{Digest: hash, Size: info.Size(), MediaType: types.OCIManifestSchema1}, nil
}

// SnapshotConfig reads only the original image's pinned manifest/config. Native
// inspect and commit both risk incorporating injected env or ownership labels.
func (s *Store) SnapshotConfig(base string, platform sandbox.Platform) (*v1.ConfigFile, error) {
	d, err := manifestAt(s.dir, base)
	if err != nil {
		return nil, err
	}
	img, err := contentAt(s.dir, d)
	if err != nil {
		return nil, err
	}
	cfg, err := img.ConfigFile()
	if err != nil {
		return nil, err
	}
	if len(cfg.Config.Volumes) > 0 || !samePlatform(v1.Platform{OS: cfg.OS, Architecture: cfg.Architecture, Variant: cfg.Variant},
		v1.Platform{OS: platform.OS, Architecture: platform.Architecture, Variant: platform.Variant}) {
		return nil, sandbox.ErrUnsupported
	}
	return cfg, nil
}

func SnapshotImage(ctx context.Context, dir, digest string, platform sandbox.Platform) (sandbox.Image, int64, error) {
	d, err := manifestAt(dir, digest)
	if err != nil {
		return sandbox.Image{}, 0, err
	}
	store := &Store{dir: dir}
	size, err := store.verified(ctx, d)
	if err != nil {
		return sandbox.Image{}, 0, err
	}
	d, err = selectManifest(dir, d, v1.Platform{OS: platform.OS, Architecture: platform.Architecture, Variant: platform.Variant}, 0)
	if err != nil {
		return sandbox.Image{}, 0, err
	}
	content, err := contentAt(dir, d)
	if err != nil {
		return sandbox.Image{}, 0, err
	}
	img, err := store.pinnedImage(ctx, Artifact{Root: d, Manifest: d, Image: content}, platform)
	return img, size, err
}

func snapshotMetadata(dir string, value any, media types.MediaType) (v1.Descriptor, error) {
	b, err := json.Marshal(value)
	if err != nil {
		return v1.Descriptor{}, err
	}
	d := descriptor(b, media)
	return d, putBlob(dir, d, bytesReader(b))
}

func WriteSnapshot(ctx context.Context, dir string, base *v1.ConfigFile, src io.Reader) (string, error) {
	blobs := filepath.Join(dir, "blobs", "sha256")
	if err := os.MkdirAll(blobs, 0700); err != nil {
		return "", err
	}
	f, err := os.CreateTemp(blobs, ".layer-*")
	if err != nil {
		return "", err
	}
	defer os.Remove(f.Name())
	raw, compressed := sha256.New(), sha256.New()
	var info os.FileInfo
	if err := writePending(f, func(dst io.Writer) error {
		if err := compressSnapshot(contextReader{ctx, src}, io.MultiWriter(dst, compressed), raw); err != nil {
			return err
		}
		info, err = f.Stat()
		return err
	}); err != nil {
		return "", err
	}
	layer := v1.Descriptor{MediaType: types.OCILayer, Size: info.Size(),
		Digest: v1.Hash{Algorithm: "sha256", Hex: hex.EncodeToString(compressed.Sum(nil))}}
	if err := os.Rename(f.Name(), filepath.Join(blobs, layer.Digest.Hex)); err != nil {
		return "", err
	}
	cfg := *base
	cfg.History = []v1.History{{CreatedBy: "opensbx snapshot"}}
	cfg.RootFS = v1.RootFS{Type: "layers", DiffIDs: []v1.Hash{{Algorithm: "sha256", Hex: hex.EncodeToString(raw.Sum(nil))}}}
	config, err := snapshotMetadata(dir, cfg, types.OCIConfigJSON)
	if err != nil {
		return "", err
	}
	manifest := v1.Manifest{SchemaVersion: 2, MediaType: types.OCIManifestSchema1, Config: config, Layers: []v1.Descriptor{layer}}
	d, err := snapshotMetadata(dir, manifest, manifest.MediaType)
	return d.Digest.String(), err
}

// Closing the gzip writer flushes buffered layer data and its checksum. A
// failure at that point must prevent the pending layer from being published.
func compressSnapshot(src io.Reader, dst, raw io.Writer) error {
	z, err := gzip.NewWriterLevel(dst, gzip.BestSpeed)
	if err != nil {
		return err
	}
	if err := repackRootFS(src, io.MultiWriter(z, raw)); err != nil {
		return err
	}
	return z.Close()
}

func rootPath(name string) bool {
	return name != "" && !path.IsAbs(name) && !strings.Contains(name, `\`) &&
		!strings.Contains("/"+name+"/", "/../") && !strings.Contains("/"+name, "/.wh.")
}

// Never extract guest paths on the host. Re-encode the archive so extensions
// cannot override validated names or introduce sparse data or OCI whiteouts.
func repackRootFS(src io.Reader, dst io.Writer) error {
	return repackLimitedRootFS(&io.LimitedReader{R: src, N: MaxSnapshotBytes + 1}, dst)
}

func repackLimitedRootFS(input *io.LimitedReader, dst io.Writer) (err error) {
	// The byte limit can be reached in a header, payload or trailing padding.
	defer func() {
		if input.N == 0 {
			err = sandbox.ErrSnapshotTooLarge
		}
	}()
	tr, tw := tar.NewReader(input), tar.NewWriter(dst)
	var files int
	var size int64
	for {
		before := input.N
		h, err := tr.Next()
		if err == io.EOF {
			// archive/tar also reports EOF for a missing end marker.
			if files == 0 || before-input.N < 1024 {
				return errors.New("empty or truncated root filesystem")
			}
			break
		}
		if err != nil {
			return err
		}
		files++
		if files > 1_000_000 || h.Size > MaxSnapshotBytes-size {
			return sandbox.ErrSnapshotTooLarge
		}
		if !rootPath(h.Name) || h.Size < 0 {
			return errors.New("invalid snapshot entry")
		}
		size += h.Size
		switch h.Typeflag {
		case tar.TypeDir, tar.TypeReg, tar.TypeSymlink:
		case tar.TypeLink:
			if !rootPath(h.Linkname) {
				return errors.New("invalid snapshot hard link")
			}
		default:
			return errors.New("unsupported snapshot entry type")
		}
		h.PAXRecords = nil
		h.Format = tar.FormatPAX
		if err := tw.WriteHeader(h); err != nil {
			return err
		}
		if _, err := io.Copy(tw, tr); err != nil {
			return err
		}
	}
	var padding [32 << 10]byte
	for {
		n, err := input.Read(padding[:])
		for _, b := range padding[:n] {
			if b != 0 {
				return errors.New("unexpected data after snapshot archive")
			}
		}
		if err == io.EOF {
			return tw.Close()
		}
		if err != nil {
			return err
		}
	}
}
