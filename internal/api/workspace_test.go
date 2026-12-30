package api

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"
	"opensbx/internal/sandbox"
	"opensbx/internal/transfer"
	"opensbx/models"
)

type workspaceApp struct {
	sandbox.Application
	uploads chan upload
}

func (a workspaceApp) CreateWorkspace(_ context.Context, opts sandbox.CreateOptions, w sandbox.Workspace) (sandbox.Created, error) {
	data, err := io.ReadAll(w.Archive)
	if int64(len(data)) != w.Size || opts.Image != "local" || w.Digest != fmt.Sprintf("sha256:%x", sha256.Sum256(data)) {
		return sandbox.Created{}, sandbox.ErrInvalidInput
	}
	a.uploads <- upload{req: sandbox.ProcessRequest{Cwd: w.Destination}, data: data}
	return sandbox.Created{Action: "created", ID: "sbx-ready", Name: opts.Name, State: "running", Tags: opts.Tags}, err
}

func workspaceBody(t *testing.T, config string, archive []byte, extra bool) *http.Request {
	t.Helper()
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	require.NoError(t, w.WriteField("config", config))
	if archive != nil {
		part, err := w.CreatePart(textproto.MIMEHeader{
			"Content-Disposition": {`form-data; name="workspace"; filename="ignored.tar"`},
			"Content-Type":        {"application/x-tar"},
		})
		require.NoError(t, err)
		_, err = part.Write(archive)
		require.NoError(t, err)
	}
	if extra {
		require.NoError(t, w.WriteField("config", config))
	}
	require.NoError(t, w.Close())
	req := httptest.NewRequest("POST", "/v1/sandboxes/workspace", &buf)
	req.Header.Set("Content-Type", w.FormDataContentType())
	return req
}

func TestWorkspaceRejectsMissingMultipartTerminator(t *testing.T) {
	app := workspaceApp{uploads: make(chan upload, 1)}
	req := workspaceBody(t, `{"image":"local"}`, transferArchive(t), false)
	body, err := io.ReadAll(req.Body)
	require.NoError(t, err)
	req.Body = io.NopCloser(bytes.NewReader(body[:bytes.LastIndex(body, []byte("\r\n--"))]))
	w := httptest.NewRecorder()
	testRoutes(app).ServeHTTP(w, req)
	require.Empty(t, app.uploads)
	require.Equal(t, 400, w.Code, w.Body.String())
}

func TestWorkspaceRESTAndMCPValidateBeforeDispatch(t *testing.T) {
	app := workspaceApp{uploads: make(chan upload, 4)}
	router := testRoutes(app)
	archive := transferArchive(t)
	commit := strings.Repeat("a", 40)
	req := workspaceBody(t, `{"image":"local","name":"project","tags":{"team":"api"},"commit":"`+commit+`"}`, archive, false)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	require.Equal(t, 201, w.Code, w.Body.String())
	var created models.CreateSandboxResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &created))
	require.Equal(t, "project", created.Name)
	require.Equal(t, "api", created.Tags["team"])
	require.Equal(t, commit, created.Commit)
	u := <-app.uploads
	require.Equal(t, "/workspace", u.req.Cwd)
	checkNormalizedArchive(t, u.data)

	var secret bytes.Buffer
	tw := tar.NewWriter(&secret)
	require.NoError(t, tw.WriteHeader(&tar.Header{Name: "app/.env.test"}))
	require.NoError(t, tw.Close())
	var invalidName bytes.Buffer
	tw = tar.NewWriter(&invalidName)
	require.NoError(t, tw.WriteHeader(&tar.Header{Name: "app/\xff", Format: tar.FormatGNU}))
	require.NoError(t, tw.Close())
	const valid = `{"image":"local"}`
	for _, tc := range []struct {
		config string
		data   []byte
		extra  bool
		status int
	}{
		{valid, nil, false, 400},
		{valid, archive, true, 400},
		{valid, archive[:512], false, 400},
		{valid, secret.Bytes(), false, 400},
		{valid, invalidName.Bytes(), false, 400},
		{strings.Repeat(" ", models.MaxRequestBytes) + valid, archive, false, 413},
		{`{"image":"local","destination":"relative"}`, archive, false, 400},
		{`{"image":"local","commit":"nonhex"}`, archive, false, 400},
		{`{"image":"local","tags":{"a":"1","a":"2"}}`, archive, false, 400},
		{`{"image":"local","source":"/host/path"}`, archive, false, 400},
		{`{"image":"local","name":"\ud800"}`, archive, false, 400},
		{`{"image":""}`, archive, false, 400},
	} {
		w = httptest.NewRecorder()
		router.ServeHTTP(w, workspaceBody(t, tc.config, tc.data, tc.extra))
		require.Equal(t, tc.status, w.Code, w.Body.String())
		require.Empty(t, app.uploads)
	}
	require.Equal(t, 415, router.request("POST", "/sandboxes/workspace", valid).Code)
	for _, tc := range []struct {
		body   io.Reader
		status int
	}{
		{strings.NewReader("--broken"), 400},
		{iotest.ErrReader(context.DeadlineExceeded), 408},
		{iotest.ErrReader(&http.MaxBytesError{Limit: 1}), 413},
	} {
		req := workspaceBody(t, valid, archive, false)
		req.Body = io.NopCloser(tc.body)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		require.Equal(t, tc.status, w.Code, w.Body.String())
		require.Empty(t, app.uploads)
	}
	require.True(t, stageBytes.TryAcquire(transfer.MaxTransferBytes))
	w = httptest.NewRecorder()
	router.ServeHTTP(w, workspaceBody(t, valid, archive, false))
	stageBytes.Release(transfer.MaxTransferBytes)
	requireAPIError(t, w, 503, "BUSY")
	require.Empty(t, uploadSlots)
	w = httptest.NewRecorder()
	testRoutes(metadataApp{}).ServeHTTP(w, workspaceBody(t, valid, archive, false))
	requireAPIError(t, w, 400, "BAD_REQUEST")

	session := newMCPTestSession(t, app)
	call := func(image, payload string) (*mcp.CallToolResult, error) {
		return session.CallTool(t.Context(), &mcp.CallToolParams{Name: "sandbox_create_with_workspace", Arguments: map[string]any{
			"image": image, "archive": payload, "name": "project", "destination": "/app", "tags": map[string]string{"team": "api"},
		}})
	}
	result, err := call("local", base64.StdEncoding.EncodeToString(archive))
	require.Contains(t, mcpSuccess(t, result, err), `"project"`)
	u = <-app.uploads
	require.Equal(t, "/app", u.req.Cwd)
	checkNormalizedArchive(t, u.data)
	require.True(t, stageBytes.TryAcquire(transfer.MaxTransferBytes))
	result, err = call("local", base64.StdEncoding.EncodeToString(archive))
	stageBytes.Release(transfer.MaxTransferBytes)
	checkMCPError(t, result, err, "BUSY")
	for _, payload := range []string{"!", base64.StdEncoding.EncodeToString(secret.Bytes()), strings.Repeat("A", base64.StdEncoding.EncodedLen(maxMCPTransferBytes)+4)} {
		result, err = call("local", payload)
		checkMCPError(t, result, err, "BAD_REQUEST")
	}
	result, err = call("", "")
	checkMCPError(t, result, err, "BAD_REQUEST")
	require.Empty(t, app.uploads)
}
