package api

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"opensbx/internal/sandbox"
	"opensbx/models"

	"github.com/gin-gonic/gin"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"
)

// List is deliberately unimplemented: a filtered request must never fall back
// to unfiltered inventory, even on errors.
type identityApp struct {
	sandbox.Application
	calls  chan identityCall
	result sandbox.Created
	err    error
}

type identityCall struct {
	method string
	opts   sandbox.CreateOptions
	start  bool
	id     sandbox.SandboxID
	tags   map[string]string
}

func (a identityApp) Create(_ context.Context, opts sandbox.CreateOptions) (sandbox.Created, error) {
	a.calls <- identityCall{method: "create", opts: opts}
	return a.result, a.err
}

func (a identityApp) Ensure(_ context.Context, opts sandbox.CreateOptions, start bool) (sandbox.Created, error) {
	a.calls <- identityCall{method: "ensure", opts: opts, start: start}
	return a.result, a.err
}

func (a identityApp) ResolveTarget(_ context.Context, target string) ([]sandbox.Identity, error) {
	if target != a.result.Name {
		return nil, a.err
	}
	return []sandbox.Identity{{ID: a.result.ID, Name: a.result.Name}}, a.err
}

func TestResolveSandboxOnlyReturnsPublicIdentity(t *testing.T) {
	app := identityApp{result: sandbox.Created{ID: "sbx-123", Name: "demo", Image: "local", Tags: map[string]string{"env": "test"}}}
	r := testRoutes(app)
	const path = "/sandboxes/resolve"
	for _, query := range []string{"", "?target=", "?target=a&target=b", "?tag=a&target=b", "?target=%zz"} {
		requireAPIError(t, r.request("GET", path+query, ""), 400, "BAD_REQUEST")
	}
	require.JSONEq(t, `{"sandboxes":[{"id":"sbx-123","name":"demo"}]}`, r.request("GET", path+"?target=demo", "").Body.String())
	require.JSONEq(t, `{"sandboxes":[]}`, r.request("GET", path+"?target=absent", "").Body.String())
	requireAPIError(t, testRoutes(&mcpDockerStub{}).request("GET", path+"?target=demo", ""), 400, "BAD_REQUEST")
	require.Equal(t, 500, testRoutes(identityApp{err: fmt.Errorf("database unavailable")}).request("GET", path+"?target=demo", "").Code)
}

func (a identityApp) ListFiltered(_ context.Context, tags map[string]string) ([]sandbox.Summary, error) {
	a.calls <- identityCall{method: "list", tags: tags}
	return []sandbox.Summary{{ID: "sb", ImageRef: "local:v1", Tags: a.result.Tags}}, a.err
}

func (a identityApp) Inspect(_ context.Context, id sandbox.SandboxID) (sandbox.Detail, error) {
	return sandbox.Detail{Summary: sandbox.Summary{ID: id, Tags: a.result.Tags}}, a.err
}

func (a identityApp) SetTags(_ context.Context, id sandbox.SandboxID, tags map[string]string) error {
	a.calls <- identityCall{method: "set", id: id, tags: tags}
	return a.err
}

func TestCreateAndEnsureAcrossTransports(t *testing.T) {
	const options = `"name":"dev","image":"local:v1","tags":{"team":"red"},"ports":["80"],"env":["X=Y"],"timeout":30,"resources":{"memory":512},"security":{"profile":"compatible"}`
	for _, tc := range []struct {
		method, action, state string
		start                 bool
		status                int
	}{
		{"create", "created", "running", false, 201},
		{"ensure", "created", "running", false, 201},
		{"ensure", "reused", "stopped", false, 200},
		{"ensure", "started", "running", true, 200},
	} {
		t.Run(tc.method+"/"+tc.action, func(t *testing.T) {
			app := identityApp{calls: make(chan identityCall, 2), result: sandbox.Created{
				Action: tc.action, ID: "sb", Name: "dev", Image: "sha256:1", State: tc.state, Tags: map[string]string{"team": "blue"},
			}}
			path, body := "/sandboxes", "{"+options
			if tc.method == "ensure" {
				path += "/ensure"
			}
			if tc.start {
				body += `,"start":true`
			}
			body += "}"
			w := testRoutes(app).request("POST", path, body)
			require.Equal(t, tc.status, w.Code, w.Body.String())
			require.JSONEq(t, fmt.Sprintf(`{"action":%q,"sandbox":{"id":"sb","name":"dev","image":"sha256:1","state":%q,"tags":{"team":"blue"},"ports":[],"url":""}}`, tc.action, tc.state), w.Body.String())
			session := newMCPTestSession(t, app)
			result, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: "sandbox_" + tc.method, Arguments: json.RawMessage(body)})
			require.JSONEq(t, w.Body.String(), mcpSuccess(t, result, err))
			want := identityCall{method: tc.method, start: tc.start, opts: sandbox.CreateOptions{
				Name: "dev", Image: "local:v1", Tags: map[string]string{"team": "red"}, Ports: []sandbox.Port{{Number: 80, Protocol: "tcp"}},
				Env: []string{"X=Y"}, Timeout: 30 * time.Second, Resources: sandbox.ResourceLimits{MemoryMB: 512}, Security: sandbox.SecurityOptions{Profile: "compatible"},
			}}
			require.Len(t, app.calls, 2)
			require.Equal(t, want, <-app.calls)
			require.Equal(t, want, <-app.calls)
		})
	}
}

func TestSandboxTagsAcrossTransports(t *testing.T) {
	tags := map[string]string{"team": "red", "build": "x=y, z"}
	app := identityApp{calls: make(chan identityCall, 4), result: sandbox.Created{Tags: tags}}
	r := testRoutes(app)
	session := newMCPTestSession(t, app)
	call := func(tool string, args any) string {
		t.Helper()
		result, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: tool, Arguments: args})
		return mcpSuccess(t, result, err)
	}
	const path = "/sandboxes?tag=team=red&tag=build%3Dx%3Dy%2C+z"
	w := r.request("GET", path, "")
	require.Equal(t, 200, w.Code)
	require.JSONEq(t, w.Body.String(), call("sandbox_list", models.SandboxTags{Tags: tags}))
	require.NotContains(t, w.Body.String(), "image_ref")
	var list sandboxList
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &list))
	require.Len(t, list.Sandboxes, 1)
	require.Equal(t, tags, list.Sandboxes[0].Tags)
	w = r.request("GET", path+"&display=true", "")
	require.Contains(t, w.Body.String(), `"image_ref":"local:v1"`)
	require.Len(t, app.calls, 3)
	for range 3 {
		require.Equal(t, identityCall{method: "list", tags: tags}, <-app.calls)
	}
	w = r.request("GET", "/sandboxes/sb", "")
	require.JSONEq(t, w.Body.String(), call("sandbox_get", map[string]string{"id": "sb"}))
	var detail models.SandboxDetail
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &detail))
	require.Equal(t, tags, detail.Tags)
	for _, replacement := range []map[string]string{{"owner": "dev"}, {}} {
		body, err := json.Marshal(models.SandboxTags{Tags: replacement})
		require.NoError(t, err)
		w = r.request("PUT", "/sandboxes/sb/tags", string(body))
		require.Equal(t, 200, w.Code)
		require.JSONEq(t, string(body), w.Body.String())
		require.JSONEq(t, string(body), call("sandbox_set_tags", map[string]any{"id": "sb", "tags": replacement}))
		require.Len(t, app.calls, 2)
		for range 2 {
			require.Equal(t, identityCall{method: "set", id: "sb", tags: replacement}, <-app.calls)
		}
	}
}

func TestSandboxIdentityValidationBeforeDispatch(t *testing.T) {
	app := identityApp{calls: make(chan identityCall, 1)}
	r := testRoutes(app)
	for _, query := range []string{"tag", "tag=", "tag=team", "tag=team=a&tag=team=b", "tag=team=a&tag=%zz", "tag=bad+key=value", "tags=foo=bar", "tag=a=%FF", "display=invalid", "display=true&display=false"} {
		requireAPIError(t, r.request("GET", "/sandboxes?"+query, ""), 400, "BAD_REQUEST")
	}
	for _, tc := range []struct{ method, path, body string }{
		{"POST", "/sandboxes", `{"image":"local","start":false}`},
		{"POST", "/sandboxes/ensure", `{"image":"local"}`},
		{"POST", "/sandboxes/ensure", `{"name":"dev"}`},
		{"POST", "/sandboxes/ensure", `{"name":"dev","image":"local","start":null}`},
		{"POST", "/sandboxes/ensure", `{"name":"dev","image":"local","resources":{"memory":9999}}`},
		{"POST", "/sandboxes/ensure", `{"name":"dev","image":"local","ports":["invalid"]}`},
		{"POST", "/sandboxes/ensure", `{"name":"dev","image":"local"} {}`},
		{"PUT", "/sandboxes/sb/tags", `{}`},
		{"PUT", "/sandboxes/sb/tags", "{\"tags\":{\"team\":\"\xff\"}}"},
		{"PUT", "/sandboxes/sb/tags", `{"tags":{},"extra":true}`},
		{"PUT", "/sandboxes/sb/tags", `{"tags":{}} {}`},
	} {
		requireAPIError(t, r.request(tc.method, tc.path, tc.body), 400, "BAD_REQUEST")
	}
	session := newMCPTestSession(t, app)
	for _, field := range []string{`"name":"Bad"`, `"name":""`, `"name":null`, `"name":"sbx-test"`, `"name":"a","name":"b"`,
		`"tags":null`, `"tags":[]`, `"tags":{"bad key":"x"}`, `"tags":{"k":null}`, `"tags":{"k":42}`, `"tags":{"k":"1","\u006b":"2"}`, `"tags":{},"tags":{}`, `"Tags":{}`} {
		body := `{"image":"local",` + field + `}`
		requireAPIError(t, r.request("POST", "/sandboxes", body), 400, "BAD_REQUEST")
		result, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: "sandbox_create", Arguments: json.RawMessage(body)})
		checkMCPError(t, result, err, "BAD_REQUEST")
		requireAPIError(t, r.request("PUT", "/sandboxes/sb/tags", "{"+field+"}"), 400, "BAD_REQUEST")
	}
	for _, tc := range []struct{ tool, args string }{
		{"sandbox_list", `{"tags":{"bad key":"x"}}`},
		{"sandbox_ensure", `{"image":"local","name":"dev","timeout":-1}`},
		{"sandbox_set_tags", `{"id":"","tags":{}}`},
		{"sandbox_set_tags", `{"id":"sb","tags":{"k":"v","k":"secret"}}`},
		{"snapshot_restore", `{"id":"snap","name":"Bad"}`},
		{"sandbox_clone", `{"id":"sb","tags":{"k":"v","k":"secret"}}`},
	} {
		result, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: tc.tool, Arguments: json.RawMessage(tc.args)})
		checkMCPError(t, result, err, "BAD_REQUEST")
	}
	for _, tc := range []struct{ tool, args string }{
		{"sandbox_ensure", `{"image":"local"}`},
		{"sandbox_set_tags", `{"id":"sb"}`},
		{"sandbox_run", `{"image":"local","command":"true","name":"demo"}`},
		{"sandbox_run", `{"image":"local","command":"true","tags":{}}`},
	} {
		_, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: tc.tool, Arguments: json.RawMessage(tc.args)})
		var rpc *jsonrpc.Error
		require.ErrorAs(t, err, &rpc)
		require.EqualValues(t, jsonrpc.CodeInvalidParams, rpc.Code)
	}
	require.Empty(t, app.calls)
}

func TestSandboxIdentityContractsAndAuth(t *testing.T) {
	const create = `{"name":"dev","image":"local"}`
	const set = `{"id":"sb","tags":{}}`
	unsupported := &mcpDockerStub{}
	conflicting := identityApp{calls: make(chan identityCall, 8), err: fmt.Errorf("%w: name in use", sandbox.ErrConflict)}
	secured := gin.New()
	group := secured.Group("/v1", APIKeyAuth("key"))
	New(conflicting).RegisterRoutes(group)
	requireAPIError(t, routes{secured}.request("GET", "/sandboxes/resolve?target=dev", ""), 401, "UNAUTHORIZED")
	group.POST("/mcp", MCPMetadataLogger(), gin.WrapH(NewMCPHandler(conflicting)))
	requireAPIError(t, routes{secured}.request("POST", "/mcp", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"sandbox_ensure","arguments":`+create+`}}`), 401, "UNAUTHORIZED")
	conflictSession := newMCPTestSession(t, conflicting)
	unsupportedSession := newMCPTestSession(t, unsupported)
	for _, tc := range []struct{ method, path, body, tool, args string }{
		{"POST", "/sandboxes/ensure", create, "sandbox_ensure", create},
		{"PUT", "/sandboxes/sb/tags", `{"tags":{}}`, "sandbox_set_tags", set},
		{"GET", "/sandboxes?tag=k=v", "", "sandbox_list", `{"tags":{"k":"v"}}`},
		{"POST", "/sandboxes", create, "sandbox_create", create},
	} {
		requireAPIError(t, routes{secured}.request(tc.method, tc.path, tc.body), 401, "UNAUTHORIZED")
		requireAPIError(t, testRoutes(conflicting).request(tc.method, tc.path, tc.body), 409, "CONFLICT")
		params := &mcp.CallToolParams{Name: tc.tool, Arguments: json.RawMessage(tc.args)}
		result, err := conflictSession.CallTool(t.Context(), params)
		checkMCPError(t, result, err, "CONFLICT")
		if tc.tool != "sandbox_create" {
			w := testRoutes(unsupported).request(tc.method, tc.path, tc.body)
			requireAPIError(t, w, 400, "BAD_REQUEST")
			require.Contains(t, w.Body.String(), sandbox.ErrUnsupported.Error())
			result, err = unsupportedSession.CallTool(t.Context(), params)
			checkMCPError(t, result, err, "UNSUPPORTED")
		}
	}
}
