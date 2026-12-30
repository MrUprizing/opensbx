package client

import (
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	"opensbx/models"
)

func TestVolumeRequestsRejectInvalidInputsLocally(t *testing.T) {
	c := servingClient(t, func(_ http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected request: %s %s", r.Method, r.RequestURI)
	})
	ctx := t.Context()
	for _, ref := range []string{"", ".", "..", "a/b", "a%2fb", "a?b", "a#b", "x\n", "-name", "cache@stable", strings.Repeat("a", 65)} {
		_, err := c.CreateVolume(ctx, models.CreateVolumeRequest{Name: ref})
		require.Error(t, err, ref)
		_, err = c.InspectVolume(ctx, ref)
		require.Error(t, err, ref)
		require.Error(t, c.DeleteVolume(ctx, ref), ref)
		_, err = c.CreateVolumeVersion(ctx, ref, models.CreateVolumeVersionRequest{Name: "stable"})
		require.Error(t, err, ref)
		_, err = c.ListVolumeVersions(ctx, ref)
		require.Error(t, err, ref)
		_, err = c.InspectVolumeVersion(ctx, "cache", ref)
		require.Error(t, err, ref)
		require.Error(t, c.DeleteVolumeVersion(ctx, ref, "stable"), ref)
		require.Error(t, c.DeleteVolumeVersion(ctx, "cache", ref), ref)
	}
	_, err := c.CreateVolumeVersion(ctx, "cache", models.CreateVolumeVersionRequest{Name: "vol-" + strings.Repeat("a", 32)})
	require.ErrorContains(t, err, "reserved")
	for _, size := range []int64{-1, 0, 1 << 43} {
		_, err = c.CreateVolume(ctx, models.CreateVolumeRequest{Name: "cache", SizeMiB: &size})
		require.ErrorContains(t, err, "size")
	}
}

func TestVolumeErrorsDoNotRetryOrPublishInvalidIDs(t *testing.T) {
	var calls atomic.Int32
	c := servingClient(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		switch r.Method + " " + r.URL.Path {
		case "GET /v1/volumes":
			_, _ = io.WriteString(w, `[{"id":"vol-1"},{"id":"../bad"}]`)
		case "DELETE /v1/volumes/cache":
			w.WriteHeader(http.StatusConflict)
			_, _ = io.WriteString(w, `{"message":"attached"}`)
		case "GET /v1/volumes/cache/versions":
			w.WriteHeader(http.StatusNotFound)
		default:
			_, _ = io.WriteString(w, `{"id":".."}`)
		}
	})
	ctx := t.Context()
	_, err := c.CreateVolumeVersion(ctx, "cache", models.CreateVolumeVersionRequest{Name: "stable"})
	require.ErrorContains(t, err, "outcome is uncertain")
	require.Equal(t, int32(1), calls.Load())
	_, err = c.InspectVolume(ctx, "cache")
	require.ErrorContains(t, err, "invalid volume ID")
	items, err := c.ListVolumes(ctx)
	require.ErrorContains(t, err, "invalid volume ID")
	require.Nil(t, items)
	_, err = c.ListVolumeVersions(ctx, "cache")
	require.ErrorContains(t, err, "HTTP 404")
	require.ErrorContains(t, c.DeleteVolume(ctx, "cache"), "HTTP 409: attached")
	require.Equal(t, int32(5), calls.Load())
}
