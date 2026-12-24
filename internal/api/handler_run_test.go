package api

import (
	"context"
	"io"
	"net/http/httptest"
	"strings"
	"testing"

	"opensbx/internal/sandbox"
	"opensbx/models"

	"github.com/stretchr/testify/require"
)

const validRun = `{"sandbox":{"image":"local"},"exec":{"command":"demo"}}`

func TestRunValidationBeforeStreaming(t *testing.T) {
	r := testRoutes(directApp{})
	for _, body := range []string{
		`{"sandbox":{"image":"local"}}`,
		`{"sandbox":{"image":"local"},"exec":{"command":"demo","unknown":true}}`,
		validRun + ` {}`,
		`{"sandbox":{"image":"local","ports":["bad"]},"exec":{"command":"demo"}}`,
		`{"sandbox":{"image":"local","name":"demo"},"exec":{"command":"demo"}}`,
		`{"sandbox":{"image":"local","tags":{"key":"value"}},"exec":{"command":"demo"}}`,
		`{"sandbox":{"image":"local","name":""},"exec":{"command":"demo"}}`,
		`{"sandbox":{"image":"local","tags":null},"exec":{"command":"demo"}}`,
	} {
		w := r.request("POST", "/runs", body)
		requireAPIError(t, w, 400, "BAD_REQUEST")
		require.Contains(t, w.Header().Get("Content-Type"), "application/json")
	}
	w := testRoutes(&mcpDockerStub{}).request("POST", "/runs", validRun)
	requireAPIError(t, w, 400, "BAD_REQUEST")
	require.Contains(t, w.Body.String(), sandbox.ErrUnsupported.Error())
}

func TestSessionRequiresCommandAndExactlyOneTarget(t *testing.T) {
	f := facade{app: directApp{}}
	for _, tc := range []struct {
		id, command string
		create      *models.SandboxOptions
	}{
		{"sb", "", nil},
		{"", "demo", nil},
		{"sb", "demo", &models.SandboxOptions{Image: "local"}},
		{"", "demo", &models.SandboxOptions{}},
	} {
		_, err := f.executeSession(t.Context(), tc.id, models.ExecCommandRequest{Command: tc.command}, tc.create, sandbox.Session{})
		require.ErrorIs(t, err, sandbox.ErrInvalidInput)
	}
}

func TestRunUnconfirmedExitIsAStreamError(t *testing.T) {
	for _, code := range []int{-1, 256} {
		r := testRoutes(directApp{execute: func(context.Context, sandbox.Session) (int, error) {
			return code, nil
		}})
		w := r.request("POST", "/runs", validRun)
		require.Equal(t, 200, w.Code)
		require.Equal(t, "application/x-ndjson", w.Header().Get("Content-Type"))
		require.JSONEq(t, `{"type":"error","error":"unconfirmed guest exit status"}`, w.Body.String())
	}
}

type disconnectedWriter struct{ *httptest.ResponseRecorder }

func (disconnectedWriter) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }

func TestRunWriteFailureCancelsSession(t *testing.T) {
	var cause error
	r := testRoutes(directApp{execute: func(ctx context.Context, s sandbox.Session) (int, error) {
		n, err := io.WriteString(s.Out, "data")
		require.Zero(t, n)
		require.ErrorIs(t, err, io.ErrClosedPipe)
		cause = context.Cause(ctx)
		return 0, ctx.Err()
	}})
	req := httptest.NewRequest("POST", "/v1/runs", strings.NewReader(validRun))
	r.ServeHTTP(disconnectedWriter{httptest.NewRecorder()}, req)
	require.ErrorIs(t, cause, io.ErrClosedPipe)
}
