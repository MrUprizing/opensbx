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
		_, err = c.RestoreSnapshot(ctx, ref, models.RestoreRequest{Confirm: true})
		require.Error(t, err, "%q", ref)
	}
	_, err := c.CreateSnapshot(ctx, "sb-1", models.CreateSnapshotRequest{Name: "a/b"})
	require.ErrorContains(t, err, "snapshot name")
	_, err = c.RestoreSnapshot(ctx, "base", models.RestoreRequest{})
	require.ErrorContains(t, err, "files may contain secrets")
	for _, req := range []models.PruneRequest{{}, {DryRun: true, Confirm: true}} {
		_, err = c.PruneSnapshots(ctx, req)
		require.ErrorContains(t, err, "confirmation")
	}
}

func TestSnapshotRequests(t *testing.T) {
	c := servingClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		const snapshot = `{"id":"snap-1","name":"base","sandbox_id":"sb-1"}`
		switch r.Method + " " + r.RequestURI {
		case "POST /v1/sandboxes/sb-1/snapshots":
			body, err := io.ReadAll(r.Body)
			if err != nil || string(body) != `{"name":"base"}` {
				t.Errorf("create body = %s, err = %v", body, err)
			}
			_, _ = io.WriteString(w, snapshot)
		case "GET /v1/snapshots":
			_, _ = io.WriteString(w, "["+snapshot+"]")
		case "GET /v1/snapshots?view=tree":
			_, _ = io.WriteString(w, `{"nodes":[{"depth":1,"snapshot":`+snapshot+`}]}`)
		case "POST /v1/snapshots/prune":
			body, err := io.ReadAll(r.Body)
			if err != nil || string(body) != `{"dry_run":true}` {
				t.Errorf("prune body = %s, err = %v", body, err)
			}
			_, _ = io.WriteString(w, `{"dry_run":true,"budget_bytes":1000}`)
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
	tree, err := c.SnapshotTree(ctx)
	require.NoError(t, err)
	require.Equal(t, []models.SnapshotNode{{Depth: 1, Snapshot: created}}, tree.Nodes)
	report, err := c.PruneSnapshots(ctx, models.PruneRequest{DryRun: true})
	require.NoError(t, err)
	require.Equal(t, models.PruneReport{DryRun: true, BudgetBytes: 1000}, report)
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
		if r.URL.Query().Get("view") == "tree" {
			_, _ = io.WriteString(w, `{"nodes":[{"snapshot":{"id":"../bad"}}]}`)
			return
		}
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
	_, err = c.SnapshotTree(ctx)
	require.ErrorContains(t, err, "invalid snapshot ID")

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
		_, err := c.RestoreSnapshot(t.Context(), "base", models.RestoreRequest{Confirm: true})
		srv.Close()
		require.ErrorContains(t, err, tc.want)
		require.Equal(t, int32(1), calls.Load())
	}
}
