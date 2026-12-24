package api

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"opensbx/internal/sandbox"
	"opensbx/internal/transfer"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"
)

type upload struct {
	id   sandbox.SandboxID
	req  sandbox.ProcessRequest
	data []byte
}

type transferApp struct {
	sandbox.Application
	uploads chan upload
	archive []byte
}

// Simulate losing the temporary file after the upload finishes but before
// the guest session is opened.
type interruptedStage struct{ *bytes.Reader }

func (src interruptedStage) WriteTo(w io.Writer) (int64, error) {
	n, err := src.Reader.WriteTo(w)
	if err != nil {
		return n, err
	}
	return n, w.(*stageWriter).file.Close()
}

func TestUnreadableStageReleasesCapacityWithoutStartingGuest(t *testing.T) {
	app := transferApp{uploads: make(chan upload, 1)}
	f := facade{app: app}
	err := f.transferPush(t.Context(), "sb", "/work/data", "0644", interruptedStage{bytes.NewReader([]byte("test"))})
	require.ErrorIs(t, err, os.ErrClosed)
	require.Empty(t, app.uploads)
	require.Empty(t, uploadSlots)
	require.True(t, stageBytes.TryAcquire(transfer.MaxTransferBytes))
	stageBytes.Release(transfer.MaxTransferBytes)
}

func (a transferApp) Session(_ context.Context, id sandbox.SandboxID, req sandbox.ProcessRequest, s sandbox.Session) (int, error) {
	if s.Input != nil {
		data, err := io.ReadAll(s.Input)
		if err == nil {
			a.uploads <- upload{id, req, data}
		}
		return 0, err
	}
	if id != "sb" || len(req.Args) != 4 || req.Args[3] != "/work/data" {
		return 0, errors.Join(sandbox.ErrNotFound, errors.New("secret path"))
	}
	_, err := s.Out.Write(a.archive)
	return 0, err
}

func (a transferApp) checkUpload(t *testing.T, mode string) []byte {
	t.Helper()
	require.Len(t, a.uploads, 1)
	got := <-a.uploads
	require.Equal(t, sandbox.SandboxID("sb"), got.id)
	require.Equal(t, "/bin/sh", got.req.Command)
	require.Len(t, got.req.Args, 6)
	require.NotContains(t, got.req.Args[1], "/work/data")
	require.Equal(t, []string{"/work/data", strconv.Itoa(len(got.data)), mode}, got.req.Args[3:])
	return got.data
}

func transferArchive(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	require.NoError(t, tw.WriteHeader(&tar.Header{Name: "data", Size: 3, Mode: 04755, Uid: 42}))
	_, err := tw.Write([]byte{0xff, 0, 1})
	require.NoError(t, err)
	require.NoError(t, tw.Close())
	return buf.Bytes()
}

func checkNormalizedArchive(t *testing.T, data []byte) {
	t.Helper()
	tr := tar.NewReader(bytes.NewReader(data))
	header, err := tr.Next()
	require.NoError(t, err)
	require.Equal(t, "data", header.Name)
	require.Zero(t, header.Uid)
	require.Equal(t, int64(0755), header.Mode)
	content, err := io.ReadAll(tr)
	require.NoError(t, err)
	require.Equal(t, []byte{0xff, 0, 1}, content)
	_, err = tr.Next()
	require.ErrorIs(t, err, io.EOF)
}

func TestMCPTransferBinaryAndNormalizedTar(t *testing.T) {
	app := transferApp{uploads: make(chan upload, 1), archive: transferArchive(t)}
	session := newMCPTestSession(t, app)
	push := func(format string, data []byte) {
		t.Helper()
		result, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: "file_push", Arguments: map[string]string{
			"sandbox_id": "sb", "path": "/work/data", "data_base64": base64.StdEncoding.EncodeToString(data), "format": format,
		}})
		require.JSONEq(t, `{"path":"/work/data","status":"written"}`, mcpSuccess(t, result, err))
	}
	binary := []byte{0xff, 0, 1}
	push("binary", binary)
	require.Equal(t, binary, app.checkUpload(t, "0644"))
	push("tar", app.archive)
	checkNormalizedArchive(t, app.checkUpload(t, "tar"))

	result, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: "file_pull", Arguments: map[string]string{
		"sandbox_id": "sb", "path": "/work/data",
	}})
	var pulled struct {
		Path, Format string
		Data         []byte `json:"data_base64"`
	}
	require.NoError(t, json.Unmarshal([]byte(mcpSuccess(t, result, err)), &pulled))
	require.Equal(t, "/work/data", pulled.Path)
	require.Equal(t, "tar", pulled.Format)
	checkNormalizedArchive(t, pulled.Data)
}

func TestMCPTransferFailures(t *testing.T) {
	app := transferApp{uploads: make(chan upload, 1), archive: []byte("secret invalid archive")}
	session := newMCPTestSession(t, app)
	for _, tc := range []struct{ name, id, format, data string }{
		{"missing sandbox", "", "binary", "YQ=="},
		{"unsupported format", "sb", "zip", "YQ=="},
		{"invalid base64", "sb", "binary", "??"},
		{"encoded limit", "sb", "binary", strings.Repeat("A", base64.StdEncoding.EncodedLen(maxMCPTransferBytes)+8)},
		{"decoded limit", "sb", "binary", base64.StdEncoding.EncodeToString(make([]byte, maxMCPTransferBytes+1))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: "file_push", Arguments: map[string]string{
				"sandbox_id": tc.id, "path": "/work/data", "format": tc.format, "data_base64": tc.data,
			}})
			checkMCPError(t, res, err, "BAD_REQUEST")
			require.Empty(t, app.uploads)
		})
	}
	for path, code := range map[string]string{"": "BAD_REQUEST", "/missing": "NOT_FOUND", "/work/data": "INTERNAL_ERROR"} {
		res, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: "file_pull", Arguments: map[string]string{
			"sandbox_id": "sb", "path": path,
		}})
		checkMCPError(t, res, err, code)
	}
}

func TestMCPDownloadPreservesPathAndNormalizesTransportRoot(t *testing.T) {
	rel := strings.Repeat("a/", 63) + "file"
	var data bytes.Buffer
	tw := tar.NewWriter(&data)
	require.NoError(t, tw.WriteHeader(&tar.Header{Name: `x\y/` + rel, Mode: 0600, Size: 1}))
	_, err := tw.Write([]byte{0xff})
	require.NoError(t, err)
	require.NoError(t, tw.Close())
	session := newMCPTestSession(t, directApp{execute: func(_ context.Context, s sandbox.Session) (int, error) {
		_, err := s.Out.Write(data.Bytes())
		return 0, err
	}})
	result, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: "file_pull", Arguments: map[string]string{
		"sandbox_id": "sb", "path": `/work/x\y`,
	}})
	var pulled struct {
		Path string `json:"path"`
		Data []byte `json:"data_base64"`
	}
	require.NoError(t, json.Unmarshal([]byte(mcpSuccess(t, result, err)), &pulled))
	require.Equal(t, `/work/x\y`, pulled.Path)
	tr := tar.NewReader(bytes.NewReader(pulled.Data))
	header, err := tr.Next()
	require.NoError(t, err)
	require.Equal(t, "payload/"+rel, header.Name)
	content, err := io.ReadAll(tr)
	require.NoError(t, err)
	require.Equal(t, []byte{0xff}, content)
}

const transferURL = "/sandboxes/sb/files/transfer?path=/work/data"

func putTransfer(ctx context.Context, r http.Handler, body io.Reader) *httptest.ResponseRecorder {
	req := httptest.NewRequestWithContext(ctx, "PUT", "/v1"+transferURL+"&executable=true", body)
	req.Header.Set("Content-Type", "application/octet-stream")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func TestHTTPTransfer(t *testing.T) {
	app := transferApp{uploads: make(chan upload, 1), archive: transferArchive(t)}
	r := testRoutes(app)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	w := putTransfer(ctx, r, bytes.NewReader(app.archive))
	require.Equal(t, 204, w.Code)
	require.Equal(t, app.archive, app.checkUpload(t, "0755"))
	w = r.request("GET", transferURL, "")
	require.Equal(t, 200, w.Code)
	require.Equal(t, "application/x-tar", w.Header().Get("Content-Type"))
	require.Equal(t, app.archive, w.Body.Bytes())
	require.Equal(t, "complete", w.Result().Trailer.Get("X-OpenSBX-Transfer-Status"))
}

func TestHTTPTransferErrorsBeforeStreaming(t *testing.T) {
	r := testRoutes(&mcpDockerStub{})
	require.Equal(t, 415, r.request("PUT", transferURL, "{}").Code)
	for _, path := range []string{"relative", "/", "/work/../data", "/work/%00", "/work/%FF"} {
		w := r.request("GET", "/sandboxes/sb/files/transfer?path="+path, "")
		requireAPIError(t, w, 400, "BAD_REQUEST")
		require.Empty(t, w.Header().Get("Trailer"))
		require.Contains(t, w.Header().Get("Content-Type"), "application/json")
	}
	requireAPIError(t, r.request("GET", transferURL, ""), 400, "BAD_REQUEST")
	requireAPIError(t, putTransfer(t.Context(), r, strings.NewReader("data")), 400, "BAD_REQUEST")
	requireAPIError(t, putTransfer(t.Context(), r, iotest.ErrReader(&http.MaxBytesError{Limit: transfer.MaxTransferBytes})), 413, "REQUEST_TOO_LARGE")
	ctx, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer cancel()
	requireAPIError(t, putTransfer(ctx, r, strings.NewReader("data")), 408, "TIMEOUT")

	t.Run("staging unavailable", func(t *testing.T) {
		missing := filepath.Join(t.TempDir(), "missing")
		for _, key := range []string{"TMPDIR", "TMP", "TEMP"} {
			t.Setenv(key, missing)
		}
		requireAPIError(t, putTransfer(t.Context(), r, strings.NewReader("data")), 500, "INTERNAL_ERROR")
	})
	t.Run("no free slots", func(t *testing.T) {
		require.Empty(t, uploadSlots)
		for range cap(uploadSlots) {
			uploadSlots <- struct{}{}
			defer func() { <-uploadSlots }()
		}
		requireAPIError(t, putTransfer(t.Context(), r, nil), 503, "BUSY")
	})
}

func TestUploadRejectsInvalidGuestPathBeforeStaging(t *testing.T) {
	app := transferApp{uploads: make(chan upload, 1)}
	body := bytes.NewReader([]byte{0xff, 0})
	req := httptest.NewRequest("PUT", "/v1/sandboxes/sb/files/transfer?path=/work/%FF", body)
	req.Header.Set("Content-Type", "application/octet-stream")
	w := httptest.NewRecorder()
	testRoutes(app).ServeHTTP(w, req)
	require.Equal(t, 2, body.Len())
	require.Empty(t, app.uploads)
	requireAPIError(t, w, 400, "BAD_REQUEST")
}

func TestDownloadRejectsExcessBytesWithoutPartialWrite(t *testing.T) {
	w := httptest.NewRecorder()
	dst := download{dst: w, controller: http.NewResponseController(w), remaining: 3}
	_, err := dst.Write([]byte("ab"))
	require.NoError(t, err)
	n, err := dst.Write([]byte("cd"))
	require.ErrorContains(t, err, "exceeds")
	require.Zero(t, n)
	require.Equal(t, "ab", w.Body.String())
}
