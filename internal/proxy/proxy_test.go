package proxy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestProxyRequiresResolver(t *testing.T) {
	require.Panics(t, func() { New(nil) })
}

func TestProxy_NoSubdomain(t *testing.T) {
	s := New(func(context.Context, string) (string, error) {
		t.Fatal("unexpected lookup without a sandbox subdomain")
		return "", nil
	})
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "http://localhost:3000/", nil))
	assert.Equal(t, http.StatusBadGateway, w.Code)
}

func TestProxy_SandboxNotFound(t *testing.T) {
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "http://unknown.localhost:3000/", nil)
	s := New(func(ctx context.Context, name string) (string, error) {
		assert.Equal(t, req.Context(), ctx)
		assert.Equal(t, "unknown", name)
		return "", errors.New("not found")
	})
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, req)
	assert.Equal(t, http.StatusBadGateway, w.Code)
	assert.Contains(t, w.Body.String(), `sandbox "unknown": not found`)
}

func TestProxy_EndToEnd(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprintf(w, "%s %s", r.Host, r.RequestURI)
	}))
	defer backend.Close()
	u, err := url.Parse(backend.URL)
	require.NoError(t, err)
	s := New(func(_ context.Context, name string) (string, error) {
		assert.Equal(t, "mi-app", name)
		return u.Port(), nil
	})
	proxySrv := httptest.NewServer(s.Handler())
	defer proxySrv.Close()

	req, err := http.NewRequest(http.MethodGet, proxySrv.URL+"/v1/mcp?stream=1", nil)
	require.NoError(t, err)
	req.Host = "Mi-App.localhost.:3000"
	req.Header.Set("X-Forwarded-Host", "localhost:3000")
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	assert.Equal(t, "Mi-App.localhost.:3000 /v1/mcp?stream=1", string(body))
}

func TestProxy_UpgradeHeaderForwarding(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "websocket", r.Header.Get("Upgrade"))
		assert.Contains(t, r.Header.Get("Connection"), "Upgrade")
		w.WriteHeader(http.StatusOK)
	}))
	defer backend.Close()
	u, err := url.Parse(backend.URL)
	require.NoError(t, err)
	s := New(func(context.Context, string) (string, error) { return u.Port(), nil })
	proxySrv := httptest.NewServer(s.Handler())
	defer proxySrv.Close()

	req, err := http.NewRequest(http.MethodGet, proxySrv.URL+"/_next/webpack-hmr", nil)
	require.NoError(t, err)
	req.Host = "ws-app.localhost:3000"
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "websocket")

	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	assert.Equal(t, http.StatusOK, resp.StatusCode)
}
