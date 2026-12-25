package client

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"opensbx/internal/localauth"
	"opensbx/models"
)

func TestCreateWorkspaceStreamsConfigThenArchive(t *testing.T) {
	c, err := New("", "secret")
	require.NoError(t, err)
	defer c.Close()
	transport := c.workspaceHTTP.Transport.(*http.Transport)
	require.Equal(t, 30*time.Minute, transport.ResponseHeaderTimeout)
	require.True(t, transport.DisableKeepAlives)
	require.Nil(t, transport.Proxy)

	req := models.CreateWorkspaceRequest{
		CreateSandboxRequest: models.CreateSandboxRequest{SandboxOptions: models.SandboxOptions{Image: "node:22"}},
		Destination:          "/src", Commit: strings.Repeat("a", 40),
	}
	payload := strings.Repeat("\x00\xff\r\ndata", 200000)
	archive := strings.NewReader(payload)
	c.workspaceHTTP.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		defer r.Body.Close()
		require.Equal(t, len(payload), archive.Len(), "archive read before dispatch")
		require.Nil(t, r.GetBody)
		deadline, ok := r.Context().Deadline()
		require.True(t, ok)
		require.WithinDuration(t, time.Now().Add(30*time.Minute), deadline, time.Second)
		require.Equal(t, "POST /v1/sandboxes/workspace", r.Method+" "+r.URL.RequestURI())
		require.Equal(t, "Bearer secret", r.Header.Get("Authorization"))
		reader, err := r.MultipartReader()
		require.NoError(t, err)
		config, err := reader.NextPart()
		require.NoError(t, err)
		require.Equal(t, "config", config.FormName())
		require.Equal(t, "application/json", config.Header.Get("Content-Type"))
		var got models.CreateWorkspaceRequest
		require.NoError(t, json.NewDecoder(config).Decode(&got))
		require.Equal(t, req, got)
		part, err := reader.NextPart()
		require.NoError(t, err)
		require.Equal(t, "workspace", part.FormName())
		require.Equal(t, "application/x-tar", part.Header.Get("Content-Type"))
		data, err := io.ReadAll(part)
		require.NoError(t, err)
		require.Equal(t, payload, string(data))
		_, err = reader.NextPart()
		require.ErrorIs(t, err, io.EOF)
		return &http.Response{
			StatusCode: http.StatusCreated,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"action":"created","sandbox":{"id":"sbx-1"},"commit":"` + req.Commit + `"}`)),
		}, nil
	})
	result, err := c.CreateWorkspace(t.Context(), req, archive)
	require.NoError(t, err)
	require.Equal(t, "sbx-1", result.ID)
	require.Equal(t, req.Commit, result.Commit)
}

func TestCreateWorkspaceRechecksAutomaticCredentials(t *testing.T) {
	dir := t.TempDir()
	key, err := localauth.EnsureKey(dir)
	require.NoError(t, err)
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		assert.Equal(t, "Bearer "+key, r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"action":"created","sandbox":{"id":"sbx-1"}}`)
	}))
	defer server.Close()
	addr := server.Listener.Addr().String()
	release, err := localauth.Bind(dir, netip.MustParseAddrPort(addr))
	require.NoError(t, err)
	c, err := NewLocal(addr, "", dir)
	require.NoError(t, err)
	defer c.Close()
	_, err = c.CreateWorkspace(t.Context(), models.CreateWorkspaceRequest{}, strings.NewReader("tar"))
	release()
	require.NoError(t, err)
	_, err = c.CreateWorkspace(t.Context(), models.CreateWorkspaceRequest{}, strings.NewReader("tar"))
	require.ErrorContains(t, err, "no longer active")
	require.Equal(t, int32(1), calls.Load())
}

func TestCreateWorkspaceRejectsInvalidInputBeforeDispatch(t *testing.T) {
	c := servingClient(t, func(_ http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected request: %s", r.RequestURI)
	})
	req := models.CreateWorkspaceRequest{}
	_, err := c.CreateWorkspace(t.Context(), req, nil)
	require.ErrorContains(t, err, "archive is required")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = c.CreateWorkspace(ctx, req, strings.NewReader("tar"))
	require.ErrorIs(t, err, context.Canceled)
	req.Destination = strings.Repeat("a", models.MaxRequestBytes)
	_, err = c.CreateWorkspace(t.Context(), req, strings.NewReader("tar"))
	require.ErrorContains(t, err, "exceeds 1 MiB")
}

func TestCreateWorkspacePropagatesArchiveReadError(t *testing.T) {
	c, err := New("", "")
	require.NoError(t, err)
	defer c.Close()
	c.workspaceHTTP.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		defer r.Body.Close()
		_, err := io.Copy(io.Discard, r.Body)
		return nil, err
	})
	readErr := errors.New("failed reading archive")
	_, err = c.CreateWorkspace(t.Context(), models.CreateWorkspaceRequest{}, iotest.ErrReader(readErr))
	require.ErrorIs(t, err, readErr)
}

func TestCreateWorkspaceDoesNotRetryOrFollowRedirects(t *testing.T) {
	for _, tc := range []struct {
		status     int
		body, want string
	}{
		{302, "", "HTTP 302"},
		{503, `{"message":"secret\u001b[2J"}`, `HTTP 503: [redacted]\x1b[2J`},
		{201, `{"action":"created"}`, "outcome is uncertain"},
		{201, `{"sandbox":{"id":"sbx-1"},"action":"created"} {}`, "outcome is uncertain"},
	} {
		var calls atomic.Int32
		c := servingClient(t, func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Location", "/retry")
			w.WriteHeader(tc.status)
			_, _ = io.WriteString(w, tc.body)
		})
		result, err := c.CreateWorkspace(t.Context(), models.CreateWorkspaceRequest{}, strings.NewReader("tar"))
		require.ErrorContains(t, err, tc.want)
		require.Empty(t, result)
		require.Equal(t, int32(1), calls.Load())
	}
}
