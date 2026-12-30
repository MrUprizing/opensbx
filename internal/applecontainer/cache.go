package applecontainer

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"opensbx/internal/images"
	"opensbx/internal/runtimeio"
	"opensbx/internal/sandbox"
)

// CacheReference uses an explicit DNS authority recognized identically by OCI
// tooling and Apple. go-containerregistry treats bare localhost as a Docker Hub
// path, while Apple's parser recognizes it as an authority.
func CacheReference(manifestDigest string) (string, error) {
	h, err := v1.NewHash(manifestDigest)
	if err != nil || h.Algorithm != "sha256" || len(h.Hex) != 64 || strings.Trim(h.Hex, "0123456789abcdef") != "" {
		return "", errors.New("invalid cache manifest digest")
	}
	return canonicalCacheReference("opensbx.invalid/cache@" + h.String())
}

// A cache key must identify the same digest under both native and OCI parsing.
func canonicalCacheReference(candidate string) (string, error) {
	ref, err := imageRef(candidate)
	if err != nil {
		return "", err
	}
	oci, err := name.NewDigest(ref, name.StrictValidation)
	if err != nil {
		return "", err
	}
	if oci.Name() != ref {
		return "", errors.New("cache reference normalization mismatch")
	}
	return ref, nil
}

func (c *Client) Capabilities(ctx context.Context) (sandbox.Capabilities, error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	version, err := c.runtimeVersion(ctx)
	if err != nil {
		return sandbox.Capabilities{}, err
	}
	// Only 1.7.1 has a validated native volume and mount inventory schema.
	volumes := version == "1.7.1"
	return sandbox.Capabilities{Runtime: "container", Workspace: true, Version: version + "/oci-load-v1", Platform: sandbox.Platform{OS: "linux", Architecture: "arm64"},
		Volumes:  sandbox.VolumeCapabilities{Enabled: volumes, Quota: volumes, Versions: volumes},
		Security: sandbox.SecurityCapabilities{NetworkNone: true, ReadOnly: true, DropAllCapabilities: true, BoundedTmp: true}}, nil
}

var materializeLocks runtimeio.KeyLocks

func (c *Client) Materialize(ctx context.Context, image sandbox.Image) (string, error) {
	unlock, err := materializeLocks.Acquire(ctx, image.ManifestDigest)
	if err != nil {
		return "", err
	}
	defer unlock()
	if image.Platform.OS != "linux" || image.Platform.Architecture != "arm64" || image.Platform.Variant != "" {
		return "", sandbox.ErrUnsupported
	}
	dir, err := os.MkdirTemp("", "opensbx-apple-cache-*")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(dir)
	ref, err := CacheReference(image.ManifestDigest)
	if err != nil {
		return "", err
	}
	// Only a confirmed local miss permits loading. A hit still needs a fresh
	// export: the native index ID is not the selected OCI manifest digest.
	local, err := c.findImage(ctx, ref)
	switch {
	case errors.Is(err, sandbox.ErrImageNotFound):
		archive := filepath.Join(dir, "image.tar")
		if err = image.Archive(archive, ref); err != nil {
			return "", err
		}
		if _, err = c.run(ctx, nil, "image", "load", "--input", archive); err != nil {
			return "", err
		}
	case err != nil:
		return "", err
	default:
		if _, err := nativeVariant(local); err != nil {
			return "", err
		}
	}
	saved := filepath.Join(dir, "verified.tar")
	if _, err = c.run(ctx, nil, "image", "save", "--output", saved, "--platform", "linux/arm64", ref); err != nil {
		return "", err
	}
	if err = images.VerifyNativeArchive(ctx, saved, image); err != nil {
		return "", err
	}
	return ref, nil
}
