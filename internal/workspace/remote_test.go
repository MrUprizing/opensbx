package workspace

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

type remoteFixture func(*http.Request) (*http.Response, error)

func (f remoteFixture) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func fixtureClient(f remoteFixture) *http.Client {
	c := remoteClient()
	c.Transport = f
	return c
}

func fixtureResponse(code int, body string) *http.Response {
	return &http.Response{
		StatusCode: code, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)),
		ContentLength: -1,
	}
}

func TestRemoteDialPinsOnlyPublicAnswers(t *testing.T) {
	first := netip.MustParseAddr("1.1.1.1")
	second := netip.MustParseAddr("2606:4700:4700::1111")
	var calls []string
	var ips []netip.Addr
	d := remoteDialer{
		lookup: func(_ context.Context, network, host string) ([]netip.Addr, error) {
			require.Equal(t, "ip", network)
			require.Equal(t, "source.example.com", host)
			return ips, nil
		},
		dial: func(_ context.Context, network, addr string) (net.Conn, error) {
			require.Equal(t, "tcp", network)
			calls = append(calls, addr)
			if len(calls) == 1 {
				return nil, errors.New("no route")
			}
			conn, peer := net.Pipe()
			peer.Close()
			return conn, nil
		},
	}
	dial := func() (net.Conn, error) {
		return d.dialContext(t.Context(), "tcp", "source.example.com:443")
	}
	_, err := dial()
	require.Error(t, err)
	_, err = d.dialContext(t.Context(), "tcp", "missing-port")
	require.ErrorIs(t, err, errRemoteURL)
	for _, addr := range []string{
		"0.1.2.3", "127.0.0.1", "10.2.3.4", "172.16.0.1", "192.168.1.1", "100.100.100.200",
		"169.254.169.254", "168.63.129.16", "192.0.2.10", "198.18.0.1", "203.0.113.1", "239.0.0.1", "240.0.0.1",
		"::", "::1", "::ffff:127.0.0.1", "fe80::1%en0", "fc00::1", "64:ff9b::7f00:1", "2002:7f00:1::", "2001:db8::1",
	} {
		ips = []netip.Addr{first, netip.MustParseAddr(addr)}
		_, err := dial()
		require.ErrorIs(t, err, errRemoteURL, addr)
	}
	require.Empty(t, calls)
	ips = []netip.Addr{first, second}
	conn, err := dial()
	require.NoError(t, err)
	conn.Close()
	require.Equal(t, []string{"1.1.1.1:443", "[2606:4700:4700::1111]:443"}, calls)
	ips = []netip.Addr{netip.MustParseAddr("::1")}
	_, err = dial()
	require.ErrorIs(t, err, errRemoteURL)
	require.Len(t, calls, 2)
	ips = []netip.Addr{first}
	calls = nil
	_, err = dial()
	require.ErrorContains(t, err, "cannot connect")
}

func TestRemoteHTTPPolicy(t *testing.T) {
	t.Setenv("HTTPS_PROXY", "http://localhost:8080")
	c := remoteClient()
	tr := c.Transport.(*http.Transport)
	require.Nil(t, tr.Proxy)
	require.Nil(t, c.Jar)
	require.True(t, tr.DisableCompression)
	const origin = "https://source.example.com/file?token=SECRET"
	for _, target := range []string{
		"http://example.com", "https://user:pass@example.com", "https://example.com/#token",
		"https://localhost.", "https://app.local", "https://127.0.0.1:1234", "https://[::ffff:10.0.0.1]",
	} {
		var requests int
		c.Transport = remoteFixture(func(r *http.Request) (*http.Response, error) {
			requests++
			require.Equal(t, origin, r.URL.String())
			resp := fixtureResponse(http.StatusFound, "")
			resp.Header.Set("Location", target)
			return resp, nil
		})
		_, err := remoteGet(t.Context(), c, target, 100)
		require.ErrorIs(t, err, errRemoteURL)
		require.Zero(t, requests)
		_, err = remoteGet(t.Context(), c, origin, 100)
		require.Error(t, err)
		require.NotContains(t, err.Error(), "SECRET")
		require.Equal(t, 1, requests)
	}
	c.Transport = remoteFixture(func(r *http.Request) (*http.Response, error) {
		require.Equal(t, http.MethodGet, r.Method)
		for _, key := range []string{"Authorization", "Proxy-Authorization", "Cookie", "Referer"} {
			require.Empty(t, r.Header.Get(key))
		}
		if r.URL.Host == "cdn.example.com" {
			return fixtureResponse(http.StatusOK, "hello"), nil
		}
		resp := fixtureResponse(http.StatusFound, "")
		resp.Header.Set("Location", "https://cdn.example.com/file")
		resp.Header.Set("Set-Cookie", "id=secret; Domain=example.com")
		return resp, nil
	})
	body, err := remoteGet(t.Context(), c, origin, 100)
	require.NoError(t, err)
	body.Close()
}

func TestRemoteDownloadFailures(t *testing.T) {
	const origin = "https://example.com/source"
	var requests int
	client := fixtureClient(func(*http.Request) (*http.Response, error) {
		requests++
		resp := fixtureResponse(http.StatusTemporaryRedirect, "")
		resp.Header.Set("Location", origin)
		return resp, nil
	})
	_, err := remoteGet(t.Context(), client, origin, 10)
	require.Error(t, err)
	require.Equal(t, 4, requests)
	for _, code := range []int{http.StatusUnauthorized, http.StatusOK} {
		client = fixtureClient(func(*http.Request) (*http.Response, error) {
			resp := fixtureResponse(code, "SECRET")
			resp.ContentLength = 11
			return resp, nil
		})
		_, err := remoteGet(t.Context(), client, origin, 10)
		require.Error(t, err)
		require.NotContains(t, err.Error(), "SECRET")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = Git(ctx, "https://github.com/org/repo", "main", io.Discard)
	require.ErrorIs(t, err, context.Canceled)
}
