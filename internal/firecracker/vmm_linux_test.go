package firecracker

import (
	"context"
	"io"
	"net"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestControlSocketNeverReplaysOrRedirectsMutation(t *testing.T) {
	path := t.TempDir() + "/api.sock"
	listener, err := net.Listen("unix", path)
	require.NoError(t, err)
	var requests atomic.Int32
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		switch r.URL.Path {
		case "/vm":
			http.Redirect(w, r, "/unexpected", http.StatusTemporaryRedirect)
		case "/lost":
			conn, _, err := w.(http.Hijacker).Hijack()
			if err == nil {
				_ = conn.Close()
			}
		case "/":
			_, _ = io.WriteString(w, `{"state":"Paused"}`)
		default:
			t.Error("unexpected request", r.URL.Path)
		}
	})}
	go server.Serve(listener)
	defer server.Close()
	ctx := t.Context()
	require.ErrorContains(t, api(ctx, path, "PATCH", "/vm", `{"state":"Paused"}`, nil), "307")
	require.Error(t, api(ctx, path, "PATCH", "/lost", `{}`, nil))
	var info struct{ State string }
	require.NoError(t, api(ctx, path, "GET", "/", "", &info))
	require.Equal(t, "Paused", info.State)
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	require.ErrorIs(t, api(canceled, path, "GET", "/", "", nil), context.Canceled)
	require.EqualValues(t, 3, requests.Load())
}
