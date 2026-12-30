package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"opensbx/internal/sandbox"
	"opensbx/models"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"
)

type diagnosticsApp struct{ capabilitiesApp }

type unavailableDiagnostics struct{ diagnosticsApp }

func (unavailableDiagnostics) RecoverySummary(context.Context) (sandbox.RecoverySummary, error) {
	return sandbox.RecoverySummary{}, errors.New("secret storage error")
}

func (diagnosticsApp) Events(_ context.Context, id sandbox.SandboxID) (sandbox.History, error) {
	if id != "public" {
		return sandbox.History{}, sandbox.ErrNotFound
	}
	return sandbox.History{Events: []sandbox.Event{{ID: 1, Type: "created", Reason: "image", OccurredAt: time.Now()}},
		Sessions: []sandbox.SessionRecord{{ID: 1, StartedAt: time.Now(), MemoryMiB: 512, CPUNS: new(int64(82)), RXBytes: new(int64(0))}},
		Pending:  &sandbox.PendingOperation{Kind: "stop", CreatedAt: time.Now(), RetryCount: 2, LastErrorCode: "timeout"}}, nil
}

func (diagnosticsApp) RecoverySummary(context.Context) (sandbox.RecoverySummary, error) {
	return sandbox.RecoverySummary{Pending: 1, Retrying: 1}, nil
}

func TestEventDiagnosticsTransports(t *testing.T) {
	app := diagnosticsApp{}
	r := testRoutes(app)
	get := func(path string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		return w
	}
	require.Equal(t, 404, get("/v1/sandboxes/other/events").Code)
	require.Contains(t, get("/v1/capabilities").Body.String(), `"retrying":1`)
	require.Contains(t, get("/v1/sandboxes/public/events").Body.String(), `"retry_count":2`)
	session := newMCPTestSession(t, app)
	result, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: "sandbox_events", Arguments: map[string]any{"id": "public"}})
	text := mcpSuccess(t, result, err)
	require.Contains(t, text, "timeout")
	require.Contains(t, text, `"cpu_ns":82`)
	require.Contains(t, text, `"rx_bytes":0`)
	require.NotContains(t, text, `"tx_bytes"`)
	system := newMCPTestSession(t, eventApp{})
	result, err = system.CallTool(t.Context(), &mcp.CallToolParams{Name: "system_events", Arguments: map[string]any{}})
	require.Contains(t, mcpSuccess(t, result, err), `"snapshot_id":"capture"`)
	w := testRoutes(unavailableDiagnostics{}).request("GET", "/capabilities", "")
	require.Equal(t, 503, w.Code)
	require.NotContains(t, w.Body.String(), "secret")
}

func mcpSuccess(t *testing.T, result *mcp.CallToolResult, err error) string {
	t.Helper()
	require.NoError(t, err)
	require.False(t, result.IsError, "%v", result.Content)
	require.Len(t, result.Content, 1)
	require.NotNil(t, result.StructuredContent)
	b, err := json.Marshal(result.StructuredContent)
	require.NoError(t, err)
	text := result.Content[0].(*mcp.TextContent).Text
	require.JSONEq(t, text, string(b))
	return text
}

func checkMCPError(t *testing.T, result *mcp.CallToolResult, err error, code string) {
	t.Helper()
	require.NoError(t, err)
	require.True(t, result.IsError)
	require.Nil(t, result.StructuredContent)
	require.Len(t, result.Content, 1)
	var response ErrorResponse
	text := result.Content[0].(*mcp.TextContent).Text
	require.NoError(t, json.Unmarshal([]byte(text), &response))
	require.Equal(t, code, response.Code)
	require.NotEmpty(t, response.Message)
	require.NotContains(t, text, "secret")
}

func TestMarkdownResourceRejectsMismatchedURI(t *testing.T) {
	read := markdownResource("opensbx://docs/quickstart", "quickstart")
	result, err := read(t.Context(), &mcp.ReadResourceRequest{Params: &mcp.ReadResourceParams{URI: "opensbx://docs/other"}})
	require.Nil(t, result)
	var rpcErr *jsonrpc.Error
	require.ErrorAs(t, err, &rpcErr)
	require.EqualValues(t, -32002, rpcErr.Code)
}

func TestMCPCapabilitiesAndSandboxResources(t *testing.T) {
	ctx := t.Context()
	session := newMCPTestSession(t, capabilitiesApp{})
	result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "system_capabilities"})
	text := mcpSuccess(t, result, err)
	var caps models.CapabilitiesResponse
	require.NoError(t, json.Unmarshal([]byte(text), &caps))
	require.Equal(t, "docker", caps.Runtime)
	require.True(t, caps.Availability.Snapshots)
	require.Equal(t, "compatible", caps.Profile)

	const uri = "opensbx://system/capabilities"
	resource, err := session.ReadResource(ctx, &mcp.ReadResourceParams{URI: uri})
	require.NoError(t, err)
	require.Len(t, resource.Contents, 1)
	require.Equal(t, uri, resource.Contents[0].URI)
	require.Equal(t, "application/json", resource.Contents[0].MIMEType)
	require.JSONEq(t, text, resource.Contents[0].Text)

	session = newMCPTestSession(t, &mcpDockerStub{})
	result, err = session.CallTool(ctx, &mcp.CallToolParams{Name: "system_capabilities"})
	checkMCPError(t, result, err, "UNSUPPORTED")
	_, err = session.ReadResource(ctx, &mcp.ReadResourceParams{URI: uri})
	require.Error(t, err)

	templates, err := session.ListResourceTemplates(ctx, nil)
	require.NoError(t, err)
	var uris []string
	for _, tmpl := range templates.ResourceTemplates {
		uris = append(uris, tmpl.URITemplate)
	}
	require.Contains(t, uris, "opensbx://sandboxes/{id}")
	const prefix = "opensbx://sandboxes/"
	resource, err = session.ReadResource(ctx, &mcp.ReadResourceParams{URI: prefix + "sb-1"})
	require.NoError(t, err)
	require.Len(t, resource.Contents, 1)
	require.Equal(t, "application/json", resource.Contents[0].MIMEType)
	result, err = session.CallTool(ctx, &mcp.CallToolParams{Name: "sandbox_get", Arguments: map[string]string{"id": "sb-1"}})
	require.JSONEq(t, mcpSuccess(t, result, err), resource.Contents[0].Text)
	for _, id := range []string{"", "..", "a/b", "a?b", "a%2fb", "a#b"} {
		_, err := session.ReadResource(ctx, &mcp.ReadResourceParams{URI: prefix + id})
		require.Error(t, err, id)
	}
	failed := newMCPTestSession(t, &mcpDockerStub{fail: true})
	_, err = failed.ReadResource(ctx, &mcp.ReadResourceParams{URI: prefix + "sb-1"})
	require.Error(t, err)
	require.NotContains(t, err.Error(), "docker fixture failure")
}

func TestMCPToolHintsAndPrompts(t *testing.T) {
	session := newMCPTestSession(t, &mcpDockerStub{})
	list, err := session.ListTools(t.Context(), nil)
	require.NoError(t, err)
	tools := map[string]*mcp.Tool{}
	for _, tool := range list.Tools {
		tools[tool.Name] = tool
	}
	for _, name := range []string{"system_capabilities", "command_get", "sandbox_stats", "file_pull", "image_list"} {
		require.Contains(t, tools, name)
		require.True(t, tools[name].Annotations.ReadOnlyHint)
		require.False(t, *tools[name].Annotations.OpenWorldHint)
	}
	for _, name := range []string{"command_run", "sandbox_run", "file_write", "sandbox_delete", "image_pull"} {
		require.Contains(t, tools, name)
		require.False(t, tools[name].Annotations.ReadOnlyHint)
		require.False(t, tools[name].Annotations.IdempotentHint)
		require.True(t, *tools[name].Annotations.DestructiveHint)
	}
	require.True(t, *tools["command_run"].Annotations.OpenWorldHint)
	for name, parts := range map[string][]string{
		"prepare_environment": {"system_capabilities", "sandbox_create", "snapshot_create"},
		"test_in_clone":       {"stopped", "sandbox_clone", "command_run", "never the source"},
		"debug_sandbox":       {"sandbox_stats", "command_logs"},
		"run_untrusted_code":  {"sandbox_run", "restricted", "no secrets", "Never fall back"},
	} {
		prompt, err := session.GetPrompt(t.Context(), &mcp.GetPromptParams{Name: name, Arguments: map[string]string{"goal": "check tests"}})
		require.NoError(t, err)
		require.Len(t, prompt.Messages, 1)
		text := prompt.Messages[0].Content.(*mcp.TextContent).Text
		for _, part := range append(parts, "check tests", "Never retry mutations") {
			require.Contains(t, text, part)
		}
	}
}

type mcpSessionApp struct {
	directApp
	calls atomic.Int32
}

func (a *mcpSessionApp) Session(ctx context.Context, id sandbox.SandboxID, req sandbox.ProcessRequest, streams sandbox.Session) (int, error) {
	a.calls.Add(1)
	if id != "sb-1" || req.Command != "test" || req.Cwd != "/work" || req.Env["A"] != "secret" || len(req.Args) != 1 || req.Args[0] != "one" {
		return 0, errors.New("unexpected session request")
	}
	return a.execute(ctx, streams)
}

func mcpCommandCall() *mcp.CallToolParams {
	return &mcp.CallToolParams{Name: "command_run", Arguments: map[string]any{
		"sandbox_id": "sb-1", "command": "test", "args": []string{"one"}, "cwd": "/work", "env": map[string]string{"A": "secret"},
	}}
}

func TestMCPCommandRunAndProgress(t *testing.T) {
	progress := make(chan *mcp.ProgressNotificationParams, 4)
	app := &mcpSessionApp{}
	app.execute = func(_ context.Context, s sandbox.Session) (int, error) {
		_, _ = io.WriteString(s.Out, "hello")
		_, _ = io.WriteString(s.Err, "warning")
		return 7, nil
	}
	session := newMCPTestSessionWithOptions(t, app, &mcp.ClientOptions{
		ProgressNotificationHandler: func(_ context.Context, req *mcp.ProgressNotificationClientRequest) {
			progress <- req.Params
		},
	})
	call := mcpCommandCall()
	call.Meta = mcp.Meta{"progressToken": "job"}
	result, err := session.CallTool(t.Context(), call)
	require.JSONEq(t, `{"exit_code":7,"stdout":"hello","stderr":"warning"}`, mcpSuccess(t, result, err))
	require.EqualValues(t, 1, app.calls.Load())
	call.Meta = mcp.Meta{"progressToken": map[string]string{"secret": "not a token"}}
	_, err = session.CallTool(t.Context(), call)
	require.Error(t, err)
	require.NotContains(t, err.Error(), "secret")
	require.EqualValues(t, 1, app.calls.Load())
	for _, want := range []float64{0, 1} {
		select {
		case p := <-progress:
			require.Equal(t, "job", p.ProgressToken)
			require.Equal(t, want, p.Progress)
			require.Equal(t, 1.0, p.Total)
			require.NotContains(t, p.Message, "secret")
		case <-time.After(3 * time.Second):
			t.Fatal("missing progress notification")
		}
	}
	result, err = session.CallTool(t.Context(), &mcp.CallToolParams{Name: "sandbox_run", Arguments: map[string]string{"image": "local", "command": "test"}})
	require.JSONEq(t, `{"exit_code":7,"stdout":"hello","stderr":"warning"}`, mcpSuccess(t, result, err))
	require.EqualValues(t, 1, app.calls.Load())
}

func TestMCPCommandRunFailsClosedWithoutRetry(t *testing.T) {
	for _, tc := range []struct {
		name, code string
		run        func(context.Context, sandbox.Session) (int, error)
	}{
		{"combined limit", "OUTPUT_LIMIT", func(ctx context.Context, s sandbox.Session) (int, error) {
			_, _ = s.Out.Write(bytes.Repeat([]byte("x"), maxMCPRunBytes))
			_, _ = io.WriteString(s.Err, "x")
			// A runtime may lose the writer error; the session must still fail.
			return 0, ctx.Err()
		}},
		{"binary", "INVALID_OUTPUT", func(_ context.Context, s sandbox.Session) (int, error) {
			_, _ = s.Err.Write([]byte{0xff})
			return 0, nil
		}},
		{"unconfirmed exit", "INVALID_OUTPUT", func(context.Context, sandbox.Session) (int, error) { return -1, nil }},
		{"backend", "INTERNAL_ERROR", func(_ context.Context, s sandbox.Session) (int, error) {
			_, _ = io.WriteString(s.Out, "partial secret")
			return 0, errors.New("secret backend details")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app := &mcpSessionApp{directApp: directApp{execute: tc.run}}
			session := newMCPTestSession(t, app)
			result, err := session.CallTool(t.Context(), mcpCommandCall())
			checkMCPError(t, result, err, tc.code)
			require.EqualValues(t, 1, app.calls.Load())
		})
	}
}

func TestMCPCommandRunCancellationReachesSession(t *testing.T) {
	started, stopped := make(chan struct{}), make(chan struct{})
	app := &mcpSessionApp{}
	app.execute = func(ctx context.Context, _ sandbox.Session) (int, error) {
		close(started)
		<-ctx.Done()
		close(stopped)
		return 0, ctx.Err()
	}
	session := newMCPTestSession(t, app)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := session.CallTool(ctx, mcpCommandCall())
		done <- err
	}()
	select {
	case <-started:
		cancel()
	case <-ctx.Done():
		t.Fatal("session did not start")
	}
	select {
	case <-stopped:
	case <-time.After(3 * time.Second):
		t.Fatal("session did not observe client cancellation")
	}
	require.Error(t, <-done)
	require.EqualValues(t, 1, app.calls.Load())
}

func TestMCPSafeErrorClassification(t *testing.T) {
	for sentinel, code := range map[error]string{
		sandbox.ErrSnapshotConflict: "CONFLICT", sandbox.ErrSnapshotBusy: "BUSY",
		sandbox.ErrSnapshotNotFound: "NOT_FOUND", sandbox.ErrInvalidInput: "BAD_REQUEST",
		sandbox.ErrImageNotFound: "NOT_FOUND", sandbox.ErrCommandFinished: "CONFLICT",
		sandbox.ErrPathNotFound: "NOT_FOUND", sandbox.ErrNotRunning: "CONFLICT",
		sandbox.ErrUnsupported: "UNSUPPORTED", context.DeadlineExceeded: "TIMEOUT", context.Canceled: "CANCELLED",
	} {
		session := newMCPTestSession(t, &mcpDockerStub{waitError: fmt.Errorf("secret: %w", sentinel)})
		result, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: "command_get", Arguments: map[string]any{
			"sandbox_id": "sb-1", "command_id": "cmd-1", "wait": true,
		}})
		checkMCPError(t, result, err, code)
	}
	session := newMCPTestSession(t, &mcpDockerStub{})
	_, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: "command_run", Arguments: map[string]string{"secret": "secret"}})
	var rpc *jsonrpc.Error
	require.ErrorAs(t, err, &rpc)
	require.EqualValues(t, jsonrpc.CodeInvalidParams, rpc.Code)
	require.NotContains(t, err.Error(), "secret")
}

func TestMCPHealthOverHTTP(t *testing.T) {
	server := httptest.NewServer(NewMCPHandler(&mcpDockerStub{}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "1"}, nil)
	session, err := client.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint: server.URL + "/v1/mcp", HTTPClient: server.Client(), MaxRetries: -1, DisableStandaloneSSE: true,
	}, nil)
	require.NoError(t, err)
	defer session.Close()
	result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "system_health"})
	require.JSONEq(t, `{"status":"healthy"}`, mcpSuccess(t, result, err))
}

func TestMCPMiddlewareRejectsInvalidOrCancelledCallsBeforeDispatch(t *testing.T) {
	calls := 0
	handle := mcpToolMiddleware(func(context.Context, string, mcp.Request) (mcp.Result, error) {
		calls++
		return nil, errors.New("secret backend details")
	})
	_, err := handle(t.Context(), "tools/call", &mcp.CallToolRequest{})
	var rpc *jsonrpc.Error
	require.ErrorAs(t, err, &rpc)
	require.EqualValues(t, jsonrpc.CodeInvalidParams, rpc.Code)

	req := &mcp.CallToolRequest{Params: &mcp.CallToolParamsRaw{Name: "system_health"}}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	result, err := handle(ctx, "tools/call", req)
	require.NoError(t, err)
	checkMCPError(t, result.(*mcp.CallToolResult), err, "CANCELLED")
	require.Zero(t, calls)

	result, err = handle(t.Context(), "tools/call", req)
	require.NoError(t, err)
	checkMCPError(t, result.(*mcp.CallToolResult), err, "INTERNAL_ERROR")
	require.Equal(t, 1, calls)
}

func TestMCPRunRejectsLateOutputAfterCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	app := directApp{execute: func(_ context.Context, s sandbox.Session) (int, error) {
		cancel()
		n, err := io.WriteString(s.Out, "late output")
		require.Zero(t, n)
		require.ErrorIs(t, err, context.Canceled)
		return 0, nil
	}}
	result, err := runMCPCommand(ctx, &facade{app: app}, "sb", models.ExecCommandRequest{Command: "demo"}, nil)
	require.ErrorIs(t, err, context.Canceled)
	require.Empty(t, result.Stdout)
}

func TestMCPResourceEncodingFailureIsSanitized(t *testing.T) {
	item := sandbox.Snapshot{ID: "snap", CreatedAt: time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC)}
	session := newMCPTestSession(t, snapshotApp{item: item})
	_, err := session.ReadResource(t.Context(), &mcp.ReadResourceParams{URI: "opensbx://snapshots/snap"})
	require.ErrorContains(t, err, "cannot encode resource")
	require.NotContains(t, err.Error(), "MarshalJSON")
}
