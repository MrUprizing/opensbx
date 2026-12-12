//go:build e2e

package e2e_test

import (
	"context"
	"io"
	"log"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/registry"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/stretchr/testify/require"
)

// CI exercises the packaged daemon against a real loopback registry. Keep
// Docker Hub's varying CDN redirects out of both lifecycle runs; mandatory
// Docker integration separately exercises the production Hub transport.
func (h *harness) imageSource(t *testing.T) (ref, lookup string) {
	t.Helper()
	if os.Getenv("OPENSBX_E2E_LOCAL_REGISTRY") != "1" {
		return workload, workload
	}

	// Native manifests from the node:25-alpine index. Only fetch these fixed
	// public fixtures, anonymously; never proxy URLs supplied by the daemon.
	digest := map[string]string{
		"linux/amd64": "sha256:4139d71ec06d1d705b0d86fdea4fc4084c95029100bcfdfa8bab80b3328fa4ee",
		"linux/arm64": "sha256:818761312e481165909adaaec0a09e23076e2fed626000c8e286f1d9470e4551",
	}[h.platform]
	require.NotEmpty(t, digest, "no pinned workload for %s", h.platform)
	source, err := name.NewDigest("index.docker.io/library/node@" + digest)
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	image, err := remote.Image(source, remote.WithContext(ctx))
	if err != nil {
		t.Fatal("could not fetch pinned public Node fixture")
	}
	actual, err := image.Digest()
	require.NoError(t, err)
	require.Equal(t, digest, actual.String())

	server := httptest.NewServer(registry.New(registry.Logger(log.New(io.Discard, "", 0))))
	t.Cleanup(server.Close)
	target, err := name.NewTag(strings.TrimPrefix(server.URL, "http://") + "/" + workload)
	require.NoError(t, err)
	if err := remote.Write(target, image, remote.WithContext(ctx)); err != nil {
		t.Fatal("could not seed loopback registry with pinned Node fixture")
	}
	// The REST inspection endpoint takes one path segment, so use the digest.
	return target.Name(), digest
}
