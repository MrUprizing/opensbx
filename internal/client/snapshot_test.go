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
	_, err := c.CreateSnapshot(ctx, "sb-1", models.CreateSnapshotRequest{Name: "a/b"})
	require.ErrorContains(t, err, "snapshot name")
}

func TestSnapshotRequests(t *testing.T) {
	c := servingClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		const snapshot = `{"id":"snap-1","name":"base","sandbox_id":"sb-1"}`
		switch r.Method + " " + r.URL.Path {
		case "POST /v1/sandboxes/sb-1/snapshots":
			body, err := io.ReadAll(r.Body)
			if err != nil || string(body) != `{"name":"base"}` {
				t.Errorf("create body = %s, err = %v", body, err)
			}
			_, _ = io.WriteString(w, snapshot)
		case "GET /v1/snapshots":
			_, _ = io.WriteString(w, "["+snapshot+"]")
		case "GET /v1/snapshots/base":
			_, _ = io.WriteString(w, snapshot)
		case "POST /v1/sandboxes/sb-1/clone":
			_, _ = io.WriteString(w, `{"action":"created","sandbox":{"id":"sb-2"}}`)
		case "DELETE /v1/snapshots/snap-1":
			_, _ = io.WriteString(w, `{}`)
		default:
			http.NotFound(w, r)
		}
	})
	ctx := t.Context()
	created, err := c.CreateSnapshot(ctx, "sb-1", models.CreateSnapshotRequest{Name: "base"})
	require.NoError(t, err)
	require.Equal(t, "snap-1", created.ID)
	items, err := c.ListSnapshots(ctx)
	require.NoError(t, err)
	require.Equal(t, []models.Snapshot{created}, items)
	item, err := c.InspectSnapshot(ctx, "base")
	require.NoError(t, err)
	require.Equal(t, created, item)
	clone, err := c.CloneSandbox(ctx, item.SandboxID, models.RestoreRequest{})
	require.NoError(t, err)
	require.Equal(t, "sb-2", clone.ID)
	require.NoError(t, c.DeleteSnapshot(ctx, item.ID))
}

func TestSnapshotRejectsInvalidResponseIDs(t *testing.T) {
	c := servingClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/v1/snapshots" {
			_, _ = io.WriteString(w, `[{"id":"valid"},{"id":"../bad"}]`)
			return
		}
		_, _ = io.WriteString(w, `{"id":".."}`)
	})
	ctx := t.Context()
	_, err := c.CreateSnapshot(ctx, "sb-1", models.CreateSnapshotRequest{})
	require.ErrorContains(t, err, "outcome is uncertain")
	_, err = c.InspectSnapshot(ctx, "base")
	require.ErrorContains(t, err, "invalid snapshot ID")
	items, err := c.ListSnapshots(ctx)
	require.ErrorContains(t, err, "invalid snapshot ID")
	require.Nil(t, items)

	c = servingClient(t, http.NotFound)
	_, err = c.ListSnapshots(ctx)
	require.ErrorContains(t, err, "HTTP 404")
}

func TestRestoreNeverRetriesOrFallsBack(t *testing.T) {
	for _, tc := range []struct {
		status int
		reply  string
		want   string
	}{
		{http.StatusNotFound, `{"message":"not found"}`, "404"},
		{http.StatusCreated, `{"action":"created","sandbox":{"id":".."}}`, "outcome is uncertain"},
		{http.StatusCreated, `{"action":`, "outcome is uncertain"},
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
