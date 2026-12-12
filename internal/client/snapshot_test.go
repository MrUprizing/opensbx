package client

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	"opensbx/models"
)

func TestSnapshotRequestsRejectUnsafePathSegments(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected request: %s %s", r.Method, r.RequestURI)
	}))
	defer srv.Close()
	c := localClient(t, srv, "")
	ctx := t.Context()
	for _, ref := range []string{"", ".", "..", "/x", "a/b", "a%2fb", "a?b", "a#b", "x\n", "-name", "_name", "é", strings.Repeat("a", 65)} {
		_, err := c.CreateSnapshot(ctx, ref, models.CreateSnapshotRequest{})
		require.Error(t, err, "%q", ref)
		_, err = c.CloneSandbox(ctx, ref, models.RestoreRequest{})
		require.Error(t, err, "%q", ref)
		_, err = c.InspectSnapshot(ctx, ref)
		require.Error(t, err, "%q", ref)
		require.Error(t, c.DeleteSnapshot(ctx, ref), "%q", ref)
		_, err = c.RestoreSnapshot(ctx, ref, models.RestoreRequest{})
		require.Error(t, err, "%q", ref)
	}
}

func TestRestoreNeverRetriesOrFallsBack(t *testing.T) {
	for _, tc := range []struct {
		status int
		reply  string
		want   string
	}{
		{http.StatusNotFound, `{"message":"not found"}`, "404"},
		{http.StatusCreated, `{"id":".."}`, "outcome is uncertain"},
		{http.StatusCreated, `{"id":`, "outcome is uncertain"},
	} {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			calls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(tc.status)
			_, _ = io.WriteString(w, tc.reply)
		}))
		c := localClient(t, srv, "")
		_, err := c.RestoreSnapshot(t.Context(), "base", models.RestoreRequest{})
		srv.Close()
		require.ErrorContains(t, err, tc.want)
		require.Equal(t, int32(1), calls.Load())
	}
}
