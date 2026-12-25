package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"opensbx/internal/testsupport"
	"strings"
	"testing"

	"opensbx/internal/applecontainer"
	"opensbx/internal/database"
	"opensbx/internal/runtimeio"
	"opensbx/internal/service"
	"opensbx/models"

	"github.com/gin-gonic/gin"
	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"
)

func TestMCPCommandListLimitSchema(t *testing.T) {
	session := newMCPTestSession(t, &mcpDockerStub{})
	list, err := session.ListTools(t.Context(), nil)
	require.NoError(t, err)
	var schema jsonschema.Schema
	for _, tool := range list.Tools {
		if tool.Name == "command_list" {
			data, err := json.Marshal(tool.InputSchema)
			require.NoError(t, err)
			require.NoError(t, json.Unmarshal(data, &schema))
			break
		}
	}
	require.Equal(t, []string{"id"}, schema.Required)
	require.Contains(t, schema.Properties, "limit")
	require.Equal(t, new(1.0), schema.Properties["limit"].Minimum)
	require.Equal(t, new(200.0), schema.Properties["limit"].Maximum)

	for _, limit := range []int{1, 200, 0, 201} {
		result, err := session.CallTool(t.Context(), &mcp.CallToolParams{
			Name: "command_list", Arguments: map[string]any{"id": "sb-1", "limit": limit},
		})
		if limit == 1 || limit == 200 {
			mcpSuccess(t, result, err)
			continue
		}
		var rpc *jsonrpc.Error
		require.ErrorAs(t, err, &rpc)
		require.EqualValues(t, jsonrpc.CodeInvalidParams, rpc.Code)
	}
}

func TestCommandHistoryPagesAcrossRESTAndMCP(t *testing.T) {
	db := database.New(":memory:")
	pool, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { _ = pool.Close() })
	repo := database.NewRepository(db)
	const native = "opensbx-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	require.NoError(t, repo.CreateOwnership(database.Sandbox{RuntimeKind: "container", AttemptToken: native, Security: testsupport.CompatiblePolicy(), ID: "public", NativeID: native}))
	// Insert tied timestamps in reverse order, with a second sandbox interleaved.
	for i := 53; i >= 0; i-- {
		require.NoError(t, repo.SaveCommand(database.Command{
			ID: fmt.Sprintf("cmd_%02d", i), StartedAt: int64(i / 3), SandboxID: "public", Name: "echo",
		}))
	}
	require.NoError(t, repo.SaveCommand(database.Command{ID: "cmd_01a", SandboxID: "other"}))
	backend := applecontainer.New(repo, &appleContractRunner{t: t}, nil)
	app := &service.Service{Runtime: runtimeio.New(backend, backend, repo)}
	router := gin.New()
	New(app).RegisterRoutes(router.Group("/v1"))
	session := newMCPTestSession(t, app)
	get := func(id, query string, status int) models.CommandListResponse {
		t.Helper()
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/v1/sandboxes/"+id+"/cmd"+query, nil))
		require.Equal(t, status, w.Code, w.Body.String())
		var result models.CommandListResponse
		if status == http.StatusOK {
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &result))
			require.NotContains(t, w.Body.String(), native)
			if result.NextCursor == "" {
				require.NotContains(t, w.Body.String(), "next_cursor")
			}
		} else {
			require.Contains(t, w.Body.String(), `"code":"BAD_REQUEST"`)
		}
		return result
	}

	all := get("public", "?limit=200", 200)
	require.Len(t, all.Commands, 54)
	require.Empty(t, all.NextCursor)
	for i, cmd := range all.Commands {
		require.Equal(t, fmt.Sprintf("cmd_%02d", i), cmd.ID)
		require.Equal(t, "public", cmd.SandboxID)
		require.True(t, cmd.Unobserved)
	}
	first := get("public", "?limit=2", 200)
	require.Equal(t, all.Commands[:2], first.Commands)
	require.NotEmpty(t, first.NextCursor)
	result, err := session.CallTool(t.Context(), &mcp.CallToolParams{
		Name: "command_list", Arguments: map[string]any{"id": "public", "cursor": first.NextCursor},
	})
	require.NoError(t, err)
	require.False(t, result.IsError)
	var middle models.CommandListResponse
	require.NoError(t, json.Unmarshal([]byte(result.Content[0].(*mcp.TextContent).Text), &middle))
	require.Equal(t, all.Commands[2:52], middle.Commands)
	require.NotEmpty(t, middle.NextCursor)
	last := get("public", "?limit=2&cursor="+middle.NextCursor, 200)
	require.Equal(t, all.Commands[52:], last.Commands)
	require.Empty(t, last.NextCursor)
	defaultPage := get("public", "", 200)
	require.Equal(t, all.Commands[:50], defaultPage.Commands)
	require.NotEmpty(t, defaultPage.NextCursor)
	require.Equal(t, all.Commands[50:], get("public", "?cursor="+defaultPage.NextCursor, 200).Commands)

	for _, q := range []string{"limit=0", "limit=-1", "limit=201", "limit=1.5", "limit=", "limit=2&limit=3",
		"cursor=", "cursor=a&cursor=b", "cursor=%ZZ", "cursor=v1.bad", "cursor=v1." + strings.Repeat("x", 2048)} {
		get("public", "?"+q, 400)
	}
	get("other", "?cursor="+first.NextCursor, 400)
	result, err = session.CallTool(t.Context(), &mcp.CallToolParams{
		Name: "command_list", Arguments: map[string]any{"id": "other", "cursor": first.NextCursor},
	})
	checkMCPError(t, result, err, "BAD_REQUEST")
}
