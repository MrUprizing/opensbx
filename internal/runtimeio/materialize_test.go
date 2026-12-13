package runtimeio

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"opensbx/internal/sandbox"

	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/stretchr/testify/require"
)

type damagedImage struct {
	v1.Image
	manifestErr, configErr error
}

func (i damagedImage) Digest() (v1.Hash, error) {
	if i.manifestErr != nil {
		return v1.Hash{}, i.manifestErr
	}
	return i.Image.Digest()
}

func (i damagedImage) ConfigName() (v1.Hash, error) { return v1.Hash{}, i.configErr }

type blockingCache struct {
	NativeCache
	calls   atomic.Int32
	release chan struct{}
	err     error
}

func (c *blockingCache) Materialize(ctx context.Context, image sandbox.Image) (string, error) {
	c.calls.Add(1)
	select {
	case <-c.release:
		return image.ManifestDigest, c.err
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

func TestVerificationSharesOnlyLiveIdenticalRequests(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cache := &blockingCache{release: make(chan struct{})}
		a := &Adapter{cache: cache}
		var validations atomic.Int32
		manifest, err := empty.Image.Digest()
		require.NoError(t, err)
		config, err := empty.Image.ConfigName()
		require.NoError(t, err)
		image := sandbox.Image{
			RootDigest: "root", ManifestDigest: manifest.String(), ConfigDigest: config.String(),
			Content:  empty.Image,
			Platform: sandbox.Platform{OS: "linux", Architecture: "arm64"},
			Validate: func(context.Context) error { validations.Add(1); return nil },
		}
		request := func(ctx context.Context, img sandbox.Image) <-chan error {
			result := make(chan error, 1)
			go func() {
				_, err := a.Materialize(ctx, img)
				result <- err
			}()
			synctest.Wait()
			return result
		}
		leaderCtx, cancelLeader := context.WithCancel(t.Context())
		leader := request(leaderCtx, image)
		waiter := request(t.Context(), image)
		cancelCtx, cancel := context.WithCancel(t.Context())
		canceled := request(cancelCtx, image)
		cancel()
		require.ErrorIs(t, <-canceled, context.Canceled)
		require.EqualValues(t, 3, validations.Load())
		require.ErrorIs(t, <-request(cancelCtx, image), context.Canceled)
		require.EqualValues(t, 1, cache.calls.Load())

		bad := image
		bad.Validate = func(context.Context) error { return sandbox.ErrInvalidInput }
		require.ErrorIs(t, <-request(t.Context(), bad), sandbox.ErrInvalidInput)
		other := image
		other.Platform.Architecture = "amd64"
		different := request(t.Context(), other)
		require.EqualValues(t, 2, cache.calls.Load())
		cancelLeader()
		require.ErrorIs(t, <-leader, context.Canceled)
		synctest.Wait()
		joined := request(t.Context(), image)
		changed := image
		var invalidated atomic.Bool
		changed.Validate = func(context.Context) error {
			if invalidated.Load() {
				return sandbox.ErrImageNotFound
			}
			return nil
		}
		stale := request(t.Context(), changed)
		manifestErr := errors.New("unreadable manifest")
		configErr := errors.New("unreadable config")
		changed = image
		changed.Content = damagedImage{Image: empty.Image, manifestErr: manifestErr}
		unreadableManifest := request(t.Context(), changed)
		changed.Content = damagedImage{Image: empty.Image, configErr: configErr}
		unreadableConfig := request(t.Context(), changed)
		changed.Content = damagedImage{Image: empty.Image}
		wrongConfig := request(t.Context(), changed)
		invalidated.Store(true)
		close(cache.release)
		require.NoError(t, <-waiter)
		require.NoError(t, <-joined)
		require.ErrorIs(t, <-stale, sandbox.ErrImageNotFound)
		require.ErrorIs(t, <-unreadableManifest, manifestErr)
		require.ErrorIs(t, <-unreadableConfig, configErr)
		require.ErrorContains(t, <-wrongConfig, "source identity mismatch")
		require.NoError(t, <-different)
		require.EqualValues(t, 3, cache.calls.Load())
		// A later request must see a new verification failure, not a cached ID.
		cache.err = errors.New("damaged export")
		require.ErrorIs(t, <-request(t.Context(), image), cache.err)
		require.EqualValues(t, 4, cache.calls.Load())
	})
}
