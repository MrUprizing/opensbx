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
}

func (a snapshotApp) RestoreSnapshot(_ context.Context, ref string, opts sandbox.CreateOptions) (sandbox.Created, error) {
	a.calls <- opts
	return sandbox.Created{ID: sandbox.SandboxID("restored-" + ref)}, nil
}

func (a snapshotApp) Clone(_ context.Context, id sandbox.SandboxID, opts sandbox.CreateOptions) (sandbox.Created, error) {
	a.calls <- opts
	return sandbox.Created{ID: "clone-" + id}, nil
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
	for _, bad := range []string{`null`, `{} {}`, `{"image":"unexpected"}`, `{"resources":{"memory":8193}}`} {
		require.Equal(t, 400, post("snapshots/source/restore", bad).Code)
	}
	require.Empty(t, app.calls)
	const overrides = `{"timeout":45,"resources":{"cpus":2,"memory":256},"security":{"network":"none"},"env":["A=1"]}`
	for _, tc := range []struct{ path, tool, want string }{
		{"sandboxes/source/clone", "sandbox_clone", "clone-source"},
		{"snapshots/source/restore", "snapshot_restore", "restored-source"},
	} {
		res := post(tc.path, overrides)
		require.Equal(t, 201, res.Code)
		var args map[string]any
		require.NoError(t, json.Unmarshal([]byte(overrides), &args))
		args["id"] = "source"
		result, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: tc.tool, Arguments: args})
		require.JSONEq(t, res.Body.String(), mcpSuccess(t, result, err))
		var created models.CreateSandboxResponse
		require.NoError(t, json.Unmarshal(res.Body.Bytes(), &created))
		require.Equal(t, tc.want, created.ID)
		require.Len(t, app.calls, 2)
		opts := <-app.calls
		require.Equal(t, opts, <-app.calls)
		require.Equal(t, 45*time.Second, opts.Timeout)
		require.Equal(t, "none", opts.Security.Network)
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
