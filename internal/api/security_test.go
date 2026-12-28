package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"
	"opensbx/models"
)

func TestRESTAndMCPPreserveExplicitControls(t *testing.T) {
	app := &mcpDockerStub{}
	r := gin.New()
	New(app).RegisterRoutes(r.Group("/v1"))
	body := `{"image":"alpine","security":{"profile":"compatible","network":"none","read_only":false,"drop_all_capabilities":true,"no_new_privileges":true},"resources":{"pids":64,"storage_mib":2048}}`
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest("POST", "/v1/sandboxes/secure", strings.NewReader(body)))
	require.Equal(t, http.StatusNotFound, w.Code)
	require.Empty(t, app.createRequest.Image)
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest("POST", "/v1/sandboxes", strings.NewReader(body)))
	require.Equal(t, http.StatusCreated, w.Code, w.Body.String())
	want := app.createRequest.Security
	require.Equal(t, "none", want.Network)
	require.False(t, *want.ReadOnly)
	require.True(t, *want.DropAllCapabilities && *want.NoNewPrivileges)
	require.Equal(t, int64(64), *want.PIDs)
	require.Equal(t, int64(2048), *want.StorageMiB)
	app.createRequest.Security.Network = ""
	session := newMCPTestSession(t, app)
	res, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: "sandbox_create", Arguments: json.RawMessage(body)})
	require.NoError(t, err)
	require.False(t, res.IsError, "%v", res.Content)
	require.Equal(t, want, app.createRequest.Security)
}

func TestRESTAndMCPRejectRemovedNetworkRulesBeforeDispatch(t *testing.T) {
	app := &mcpDockerStub{}
	r := testRoutes(app)
	session := newMCPTestSession(t, app)
	for _, rules := range []string{
		`"allow_domains":["ok.example"]`, `"deny_domains":["blocked.example"]`,
		`"allow_cidrs":["1.1.1.1/32"]`, `"deny_cidrs":["10.0.0.0/8"]`, `"block_private_networks":true`,
	} {
		body := `{"image":"alpine","security":{` + rules + `}}`
		require.Equal(t, http.StatusBadRequest, r.request("POST", "/sandboxes", body).Code)
		res, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: "sandbox_create", Arguments: json.RawMessage(body)})
		require.True(t, err != nil || res.IsError, body)
		require.Empty(t, app.createRequest.Image)
	}
}

func TestRESTRejectsInvalidOrOversizedBodiesBeforeDispatch(t *testing.T) {
	app := &mcpDockerStub{}
	r := gin.New()
	New(app).RegisterRoutes(r.Group("/v1"))
	valid := `{"image":"alpine","security":{"network":"none"}}`
	atLimit := valid + strings.Repeat(" ", models.MaxRequestBytes-len(valid))
	for _, tc := range []struct {
		body   string
		status int
	}{
		{`{"image":""}`, 400},
		{`{"image":"alpine","security":{"read_ony":true}}`, 400},
		{valid + `{}`, 400},
		{atLimit + " ", 413},
		{atLimit, 201},
	} {
		w := httptest.NewRecorder()
		req := httptest.NewRequest("POST", "/v1/sandboxes", bytes.NewBufferString(tc.body))
		req.ContentLength = -1
		r.ServeHTTP(w, req)
		require.Equal(t, tc.status, w.Code)
		if tc.status != 201 {
			require.Empty(t, app.createRequest.Image)
		}
	}
	req := httptest.NewRequest("PUT", "/v1/sandboxes/id/files?path=/tmp/test", strings.NewReader(atLimit+" "))
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	require.Equal(t, http.StatusRequestEntityTooLarge, w.Code)
	require.Empty(t, app.writePath)
}
