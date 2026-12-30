package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"opensbx/internal/sandbox"
	"opensbx/models"

	"github.com/gin-gonic/gin"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"
)

type snapshotApp struct {
	sandbox.Application
	sandbox.Snapshots
	calls chan sandbox.CreateOptions
	item  sandbox.Snapshot
}

func (a snapshotApp) ListSnapshots(context.Context) ([]sandbox.Snapshot, error) {
	return []sandbox.Snapshot{a.item}, nil
}

func (a snapshotApp) Inspect(_ context.Context, id sandbox.SandboxID) (sandbox.Detail, error) {
	return sandbox.Detail{Summary: sandbox.Summary{ID: id}, SnapshotPolicy: sandbox.SnapshotPolicy{OnStop: true, KeepLast: 2, Expiration: time.Hour},
		SnapshotStatus: "failed", SnapshotTrigger: "ttl", LastSnapshotID: a.item.ID, SnapshotError: "capture failed",
		ParentSnapshotID: a.item.ParentSnapshotID}, nil
}

func (a snapshotApp) SnapshotTree(context.Context) ([]sandbox.SnapshotNode, error) {
	return []sandbox.SnapshotNode{{Snapshot: a.item, MissingParent: true}}, nil
}

func (a snapshotApp) PruneSnapshots(_ context.Context, dryRun bool) (sandbox.PruneReport, error) {
	report := sandbox.PruneReport{DryRun: dryRun, BudgetBytes: 1024, UsedBytes: 456, ReclaimableBytes: 456,
		Candidates: []sandbox.PruneItem{{ID: a.item.ID, SandboxID: a.item.SandboxID, Reason: "expired", Size: 456}}}
	if !dryRun {
		report.Deferred = []sandbox.SnapshotID{a.item.ID}
	}
	return report, nil
}

func TestSnapshotRetentionContracts(t *testing.T) {
	app := snapshotApp{item: sandbox.Snapshot{ID: "snap-1", SandboxID: "source", ParentSnapshotID: "gone", Trigger: "ttl", SourceGeneration: 3}}
	r := testRoutes(app)
	session := newMCPTestSession(t, app)
	call := func(tool string, args any) string {
		result, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: tool, Arguments: args})
		return mcpSuccess(t, result, err)
	}
	res := r.request("GET", "/snapshots?view=tree", "")
	require.Equal(t, 200, res.Code)
	require.JSONEq(t, res.Body.String(), call("snapshot_tree", map[string]any{}))
	require.Contains(t, res.Body.String(), `"parent_snapshot_id":"gone"`)
	require.Contains(t, res.Body.String(), `"missing_parent":true`)
	res = r.request("GET", "/sandboxes/source", "")
	require.Equal(t, 200, res.Code)
	require.JSONEq(t, res.Body.String(), call("sandbox_get", map[string]string{"id": "source"}))
	var detail models.SandboxDetail
	require.NoError(t, json.Unmarshal(res.Body.Bytes(), &detail))
	require.Equal(t, &models.SnapshotPolicy{OnStop: true, KeepLast: 2, ExpirationSeconds: 3600}, detail.SnapshotPolicy)
	require.Equal(t, "failed", detail.SnapshotStatus)
	require.Equal(t, "ttl", detail.SnapshotTrigger)
	require.Equal(t, "capture failed", detail.SnapshotError)
	require.Equal(t, "snap-1", detail.LastSnapshotID)
	require.Equal(t, "gone", detail.ParentSnapshotID)
	require.Equal(t, 400, r.request("GET", "/snapshots?view=bad", "").Code)
	require.Equal(t, 400, r.request("POST", "/snapshots/prune?dry_run=true", `{"confirm":true}`).Code)
	for _, body := range []string{"", `{}`, `{"confirm":false}`, `{"dry_run":true,"confirm":true}`, `{"confirm":false,"confirm":true}`, `{"dry_run":null,"confirm":true}`} {
		require.Equal(t, 400, r.request("POST", "/snapshots/prune", body).Code, body)
	}
	for _, arg := range []string{"dry_run", "confirm"} {
		res = r.request("POST", "/snapshots/prune", `{"`+arg+`":true}`)
		require.Equal(t, 200, res.Code)
		require.JSONEq(t, res.Body.String(), call("snapshot_prune", map[string]any{arg: true}))
		var report models.PruneReport
		require.NoError(t, json.Unmarshal(res.Body.Bytes(), &report))
		require.Equal(t, arg == "dry_run", report.DryRun)
		require.EqualValues(t, 456, report.ReclaimableBytes)
		require.Equal(t, "expired", report.Candidates[0].Reason)
	}
}

func (a snapshotApp) GetSnapshot(_ context.Context, ref string) (sandbox.Snapshot, error) {
	if ref == string(a.item.ID) || ref == a.item.Name {
		return a.item, nil
	}
	return sandbox.Snapshot{}, errors.Join(sandbox.ErrSnapshotNotFound, errors.New("secret storage path"))
}

func (a snapshotApp) DeleteSnapshot(ctx context.Context, ref string) error {
	_, err := a.GetSnapshot(ctx, ref)
	return err
}

func (a snapshotApp) RestoreSnapshot(_ context.Context, ref string, opts sandbox.CreateOptions) (sandbox.Created, error) {
	if ref == "taken" {
		return sandbox.Created{}, errors.Join(sandbox.ErrConflict, errors.New("secret storage path"))
	}
	a.calls <- opts
	return sandbox.Created{Action: "created", ID: sandbox.SandboxID("restored-" + ref), Name: opts.Name, Tags: opts.Tags, Image: "sha256:1", State: "running"}, nil
}

func (a snapshotApp) Clone(_ context.Context, id sandbox.SandboxID, opts sandbox.CreateOptions) (sandbox.Created, error) {
	a.calls <- opts
	return sandbox.Created{Action: "created", ID: "clone-" + id, Name: opts.Name, Tags: opts.Tags, Image: "sha256:1", State: "running"}, nil
}

func (snapshotApp) CreateSnapshot(_ context.Context, _ sandbox.SandboxID, name string) (sandbox.Snapshot, error) {
	err := map[string]error{
		"busy": sandbox.ErrSnapshotBusy, "conflict": sandbox.ErrSnapshotConflict, "missing": sandbox.ErrNotFound,
		"large": sandbox.ErrSnapshotTooLarge,
	}[name]
	return sandbox.Snapshot{}, errors.Join(err, errors.New("secret staging path"))
}

func TestSnapshotContracts(t *testing.T) {
	app := snapshotApp{calls: make(chan sandbox.CreateOptions, 8)}
	router := gin.New()
	New(app).RegisterRoutes(router.Group("/v1"))
	post := func(path, body string) *httptest.ResponseRecorder {
		res := httptest.NewRecorder()
		router.ServeHTTP(res, httptest.NewRequest("POST", "/v1/"+path, strings.NewReader(body)))
		return res
	}
	session := newMCPTestSession(t, app)
	for _, bad := range []string{`null`, `{} {}`, `{"image":"unexpected"}`, `{"resources":{"memory":8193}}`, `{"ports":["bad"]}`,
		`{"name":"sbx-reserved"}`, `{"tags":{"k":"1","k":"2"}}`, `{"tags":{"bad key":"value"}}`} {
		require.Equal(t, 400, post("snapshots/source/restore", bad).Code)
		require.Equal(t, 400, post("sandboxes/source/clone", bad).Code)
	}
	require.Empty(t, app.calls)
	require.Equal(t, 400, post("snapshots/source/restore", `{"confirm":true,"snapshot_policy":{"on_stop":true,"unknown":3}}`).Code)
	require.Equal(t, 400, post("snapshots/source/restore", `{}`).Code)
	unconfirmed, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: "snapshot_restore", Arguments: map[string]any{"id": "source"}})
	checkMCPError(t, unconfirmed, err, "BAD_REQUEST")
	for _, policy := range []string{`null`, `{}`, `{"on_stop":false}`, `{"on_stop":true,"on_stop":true}`, `{"on_stop":true,"keep_last":0}`, `{"on_stop":true,"expiration_seconds":9223372037}`} {
		require.Equal(t, 400, post("snapshots/source/restore", `{"confirm":true,"snapshot_policy":`+policy+`}`).Code)
	}
	require.Empty(t, app.calls)
	conflict := post("snapshots/taken/restore", `{"confirm":true,"name":"taken"}`)
	requireAPIError(t, conflict, 409, "CONFLICT")
	require.NotContains(t, conflict.Body.String(), "secret")
	const overrides = `{"name":"copy","tags":{"project":"app"},"timeout":45,"resources":{"cpus":2,"memory":256},"security":{"network":"none"},"env":["A=1"],"snapshot_policy":{"on_stop":true,"keep_last":2,"expiration_seconds":60}}`
	for _, tc := range []struct{ path, tool, want string }{
		{"sandboxes/source/clone", "sandbox_clone", "clone-source"},
		{"snapshots/source/restore", "snapshot_restore", "restored-source"},
	} {
		body := overrides
		if tc.tool == "snapshot_restore" {
			body = `{"confirm":true,` + overrides[1:]
		}
		res := post(tc.path, body)
		require.Equal(t, 201, res.Code)
		var args map[string]any
		require.NoError(t, json.Unmarshal([]byte(body), &args))
		args["id"] = "source"
		result, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: tc.tool, Arguments: args})
		require.JSONEq(t, res.Body.String(), mcpSuccess(t, result, err))
		var created models.CreateSandboxResponse
		require.NoError(t, json.Unmarshal(res.Body.Bytes(), &created))
		require.Equal(t, tc.want, created.ID)
		require.Equal(t, "created", created.Action)
		require.Equal(t, "copy", created.Name)
		require.Equal(t, map[string]string{"project": "app"}, created.Tags)
		require.Len(t, app.calls, 2)
		opts := <-app.calls
		require.Equal(t, opts, <-app.calls)
		require.Equal(t, created.Name, opts.Name)
		require.Equal(t, created.Tags, opts.Tags)
		require.Equal(t, 45*time.Second, opts.Timeout)
		require.Equal(t, "none", opts.Security.Network)
		require.Equal(t, sandbox.SnapshotPolicy{OnStop: true, KeepLast: 2, Expiration: time.Minute}, opts.SnapshotPolicy)
		require.Equal(t, sandbox.ResourceLimits{CPUs: 2, MemoryMB: 256}, opts.Resources)
		require.Equal(t, []string{"A=1"}, opts.Env)
	}
	for _, tc := range []struct {
		name, code string
		status     int
	}{
		{"busy", "BUSY", 503}, {"conflict", "CONFLICT", 409}, {"missing", "NOT_FOUND", 404}, {"other", "INTERNAL_ERROR", 500},
		{"large", "REQUEST_TOO_LARGE", 413},
	} {
		res := post("sandboxes/source/snapshots", `{"name":"`+tc.name+`"}`)
		require.Equal(t, tc.status, res.Code)
		require.NotContains(t, res.Body.String(), "secret")
		result, err := session.CallTool(t.Context(), &mcp.CallToolParams{
			Name: "snapshot_create", Arguments: map[string]string{"sandbox_id": "source", "name": tc.name},
		})
		checkMCPError(t, result, err, tc.code)
	}
}

func TestSnapshotMetadataAcrossTransports(t *testing.T) {
	app := snapshotApp{item: sandbox.Snapshot{
		ID: "snap-1", Name: "base", SandboxID: "sb", Size: 512, Runtime: "docker",
		Platform: sandbox.Platform{OS: "linux", Architecture: "arm64", Variant: "v8"},
		Security: sandbox.SecurityPolicy{Profile: "restricted", PIDs: 32, StorageMiB: 64},
	}}
	r := testRoutes(app)
	session := newMCPTestSession(t, app)
	call := func(name string, args map[string]string) string {
		t.Helper()
		res, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: name, Arguments: args})
		return mcpSuccess(t, res, err)
	}
	w := r.request("GET", "/snapshots/base", "")
	require.Equal(t, 200, w.Code)
	var item models.Snapshot
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &item))
	require.Equal(t, "snap-1", item.ID)
	require.Equal(t, "linux/arm64/v8", item.Platform)
	require.Equal(t, "restricted", item.Security.Profile)
	require.Equal(t, new(int64(32)), item.Resources.PIDs)
	require.Equal(t, new(int64(64)), item.Resources.StorageMiB)
	id := map[string]string{"id": "snap-1"}
	want := w.Body.String()
	require.JSONEq(t, want, call("snapshot_get", id))
	const uri = "opensbx://snapshots/snap-1"
	resource, err := session.ReadResource(t.Context(), &mcp.ReadResourceParams{URI: uri})
	require.NoError(t, err)
	require.Len(t, resource.Contents, 1)
	require.Equal(t, uri, resource.Contents[0].URI)
	require.JSONEq(t, want, resource.Contents[0].Text)
	w = r.request("GET", "/snapshots", "")
	require.Equal(t, 200, w.Code)
	require.JSONEq(t, `[`+want+`]`, w.Body.String())
	require.JSONEq(t, `{"snapshots":[`+want+`]}`, call("snapshot_list", map[string]string{}))
	w = r.request("DELETE", "/snapshots/base", "")
	require.Equal(t, 204, w.Code)
	require.Empty(t, w.Body.Bytes())
	require.JSONEq(t, `{"status":"deleted"}`, call("snapshot_delete", id))

	for _, ref := range []string{"missing", ".."} {
		_, err := session.ReadResource(t.Context(), &mcp.ReadResourceParams{URI: "opensbx://snapshots/" + ref})
		require.Error(t, err)
		require.NotContains(t, err.Error(), "secret")
	}
	for _, method := range []string{"GET", "DELETE"} {
		w = r.request(method, "/snapshots/missing", "")
		requireAPIError(t, w, 404, "NOT_FOUND")
		require.JSONEq(t, `{"code":"NOT_FOUND","message":"snapshot not found"}`, w.Body.String())
	}
}

func TestSnapshotRoutesWithoutSupport(t *testing.T) {
	r := testRoutes(&mcpDockerStub{})
	report := r.request("POST", "/snapshots/prune", `{"dry_run":true}`)
	require.Contains(t, report.Body.String(), sandbox.ErrUnsupported.Error())
	for _, tc := range []struct{ method, path string }{
		{"GET", "/snapshots?view=tree"},
		{"GET", "/snapshots"}, {"GET", "/snapshots/id"}, {"DELETE", "/snapshots/id"},
		{"POST", "/sandboxes/sb/snapshots"}, {"POST", "/snapshots/id/restore"},
	} {
		w := r.request(tc.method, tc.path, "")
		requireAPIError(t, w, 400, "BAD_REQUEST")
		require.Contains(t, w.Body.String(), sandbox.ErrUnsupported.Error())
	}
}
