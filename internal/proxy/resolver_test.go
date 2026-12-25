package proxy

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestProxyRejectsMalformedHostAndHandlesBrokenUpstream(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		panic(http.ErrAbortHandler)
	}))
	defer backend.Close()
	target, err := url.Parse(backend.URL)
	require.NoError(t, err)
	server := New(func(context.Context, string) (string, error) { return target.Port(), nil })
	for host, want := range map[string]string{
		"demo.localhost:bad": "no subdomain in request",
		"demo.localhost":     "sandbox unavailable",
	} {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil)
		req.Host = host
		w := httptest.NewRecorder()
		server.Handler().ServeHTTP(w, req)
		require.Equal(t, http.StatusBadGateway, w.Code)
		require.Equal(t, want, strings.TrimSpace(w.Body.String()))
	}
}

func TestLiveResolverTracksPortChangesAndStopsRoutingWhenOwnershipEnds(t *testing.T) {
	first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("first-owner")) }))
	defer first.Close()
	second := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("reused-port-owner")) }))
	defer second.Close()
	firstURL, err := url.Parse(first.URL)
	require.NoError(t, err)
	secondURL, err := url.Parse(second.URL)
	require.NoError(t, err)
	port := firstURL.Port()
	var routeErr error
	server := New(func(_ context.Context, name string) (string, error) {
		require.Equal(t, "demo", name)
		return port, routeErr
	})
	request := func() *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodGet, "http://demo.localhost:8080/a/stream", nil)
		server.Handler().ServeHTTP(w, r)
		return w
	}
	if got := request(); got.Code != http.StatusOK || got.Body.String() != "first-owner" {
		t.Fatalf("initial live route status=%d body=%q", got.Code, got.Body.String())
	}
	port = secondURL.Port()
	if got := request(); got.Code != http.StatusOK || got.Body.String() != "reused-port-owner" {
		t.Fatalf("updated live route used stale published port: status=%d body=%q", got.Code, got.Body.String())
	}
	routeErr = errors.New("sandbox stopped")
	if got := request(); got.Code != http.StatusBadGateway {
		t.Fatalf("stopped sandbox routed to reused port: status=%d body=%q", got.Code, got.Body.String())
	}
}

func TestProxyInvalidPortMappingRecoversAfterRepair(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("recovered backend"))
	}))
	t.Cleanup(backend.Close)
	target, err := url.Parse(backend.URL)
	require.NoError(t, err)
	var port string
	s := New(func(context.Context, string) (string, error) { return port, nil })
	request := func() *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "http://demo.localhost/", nil))
		return w
	}
	for _, invalid := range []string{"", "0", "65536", "abc", "80/udp", "80@localhost"} {
		port = invalid
		w := request()
		assert.Equal(t, http.StatusBadGateway, w.Code)
		assert.Contains(t, w.Body.String(), "invalid published port")
	}
	port = target.Port()
	w := request()
	assert.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, "recovered backend", w.Body.String())
}
