package egress

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"opensbx/internal/sandbox"
)

func testProxy(t *testing.T) *proxy {
	p, err := newProxy(newPolicy(sandbox.RuleSet{AllowDomains: "ok.example", AllowCIDRs: "2606:4700::/32"}))
	require.NoError(t, err)
	p.lookup = func(context.Context, string, string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("1.1.1.1")}, nil
	}
	p.interfaces = func() ([]net.Addr, error) { return nil, nil }
	p.dial = func(context.Context, string, string) (net.Conn, error) {
		t.Error("unexpected dial")
		return nil, errDenied
	}
	return p
}

func openStream(t *testing.T, p *proxy) net.Conn {
	a, b := net.Pipe()
	done := make(chan struct{})
	go func() { defer close(done); p.serve(t.Context(), a) }()
	t.Cleanup(func() { b.Close(); <-done })
	require.NoError(t, b.SetDeadline(time.Now().Add(5*time.Second)))
	return b
}

func request(t *testing.T, c net.Conn, request string) string {
	t.Helper()
	_, err := io.WriteString(c, request)
	require.NoError(t, err)
	body, err := io.ReadAll(c)
	require.NoError(t, err)
	return string(body)
}

func TestHTTPProxy(t *testing.T) {
	p := testProxy(t)
	require.Empty(t, request(t, openStream(t, p), "invalid\r\n\r\n"))
	for _, line := range []string{"GET http://other.example/", "GET http://ok.example:22/", "CONNECT other.example:443", "CONNECT ok.example:22", "TRACE http://ok.example/"} {
		require.Contains(t, request(t, openStream(t, p), line+" HTTP/1.1\r\nHost: ok.example\r\n\r\n"), "403 Forbidden")
	}
	for _, raw := range []string{"invalid\r\n\r\n", "GET http://a:b@ok.example/ HTTP/1.1\r\n\r\n", "GET / HTTP/1.1\r\nUpgrade: websocket\r\n\r\n", "PUT / HTTP/1.1\r\nContent-Length: 70000000\r\n\r\n"} {
		_, err := readRequest(strings.NewReader(raw))
		require.Error(t, err)
	}
	p.dial = func(_ context.Context, _, addr string) (net.Conn, error) {
		if addr != "1.1.1.1:80" {
			return nil, errors.New("down")
		}
		a, b := net.Pipe()
		go func() {
			defer b.Close()
			r, err := http.ReadRequest(bufio.NewReader(b))
			if !assert.NoError(t, err) {
				return
			}
			assert.Equal(t, "ok.example", r.Host)
			assert.Equal(t, "/pkg", r.RequestURI)
			assert.Empty(t, r.Header.Get("Proxy-Authorization"))
			if r.Method == "POST" {
				assert.Empty(t, r.TransferEncoding)
				_, _ = io.WriteString(b, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: test\r\n\r\n")
				return
			}
			if r.Method == "PUT" {
				data, err := io.ReadAll(r.Body)
				assert.NoError(t, err)
				assert.Equal(t, "payload", string(data))
			}
			_, _ = io.WriteString(b, "HTTP/1.1 302 Found\r\nLocation: http://other.example/\r\nContent-Length: 0\r\n\r\n")
		}()
		return a, nil
	}
	require.Contains(t, request(t, openStream(t, p), "GET http://ok.example/pkg HTTP/1.1\r\nHost: ok.example\r\nProxy-Authorization: secret\r\n\r\n"), "302 Found")
	require.Empty(t, request(t, openStream(t, p), "POST http://ok.example/pkg HTTP/1.1\r\nHost: ok.example\r\nContent-Length: 0\r\n\r\n"))
	require.Contains(t, request(t, openStream(t, p), "PUT http://ok.example/pkg HTTP/1.1\r\nHost: ok.example\r\nContent-Length: 7\r\n\r\npayload"), "302 Found")
	require.Contains(t, request(t, openStream(t, p), "GET http://[2606:4700::1]/ HTTP/1.1\r\nHost: [2606:4700::1]\r\n\r\n"), "502 Bad Gateway")
}

const tunnelRequest = "CONNECT ok.example:443 HTTP/1.1\r\nHost: ok.example:443\r\n\r\n"

func tunnel(t *testing.T, p *proxy) net.Conn {
	t.Helper()
	c := openStream(t, p)
	_, err := io.WriteString(c, tunnelRequest)
	require.NoError(t, err)
	res, err := http.ReadResponse(bufio.NewReader(c), &http.Request{Method: "CONNECT"})
	require.NoError(t, err)
	require.Equal(t, 200, res.StatusCode)
	return c
}

func TestTunnelRejectsInvalidClients(t *testing.T) {
	p := testProxy(t)
	closed := openStream(t, p)
	_, err := io.WriteString(closed, tunnelRequest)
	require.NoError(t, err)
	closed.Close()
	c := tunnel(t, p)
	c.Close()
	pool := x509.NewCertPool()
	require.True(t, pool.AppendCertsFromPEM(p.root))
	client := tls.Client(tunnel(t, p), &tls.Config{RootCAs: pool, ServerName: "ok.example"})
	require.NoError(t, client.Handshake())
	require.Empty(t, request(t, client, "invalid\r\n\r\n"))
	// Verify the expected certificate independently of the SNI value.
	other := tls.Client(tunnel(t, p), &tls.Config{ServerName: "other.example", InsecureSkipVerify: true,
		VerifyConnection: func(s tls.ConnectionState) error {
			_, err := s.PeerCertificates[0].Verify(x509.VerifyOptions{Roots: pool, DNSName: "ok.example"})
			return err
		}})
	require.NoError(t, other.Handshake())
	_, err = other.Read(make([]byte, 1))
	require.ErrorIs(t, err, io.EOF)
}

func TestTunnelFailsClosedOnIssuerMismatch(t *testing.T) {
	p := testProxy(t)
	p.ca.PublicKey = &testProxy(t).key.PublicKey
	require.Empty(t, request(t, openStream(t, p), tunnelRequest))
}

func TestHTTPSAuthorityBoundToTunnel(t *testing.T) {
	p := testProxy(t)
	pool := x509.NewCertPool()
	require.True(t, pool.AppendCertsFromPEM(p.root))
	for _, host := range []string{"another.example", "ok.example:8443", "ok.example"} {
		client := tls.Client(tunnel(t, p), &tls.Config{RootCAs: pool, ServerName: "ok.example"})
		require.NoError(t, client.Handshake())
		// Even a valid authority cannot reach a rebound private address.
		p.lookup = func(context.Context, string, string) ([]netip.Addr, error) {
			return []netip.Addr{netip.MustParseAddr("10.0.0.1")}, nil
		}
		got := request(t, client, "GET / HTTP/1.1\r\nHost: "+host+"\r\n\r\n")
		require.Contains(t, got, "403 Forbidden")
		client.Close()
	}
	leaf, err := p.certificate("1.1.1.1")
	require.NoError(t, err)
	cert, err := x509.ParseCertificate(leaf.Certificate[0])
	require.NoError(t, err)
	require.NoError(t, cert.VerifyHostname("1.1.1.1"))
}

func FuzzProxyRequest(f *testing.F) {
	f.Add("CONNECT ok.example:443 HTTP/1.1\r\nHost: ok.example\r\n\r\n")
	f.Add("GET http://ok.example/test HTTP/1.1\r\n\r\n")
	f.Fuzz(func(t *testing.T, raw string) {
		if req, err := readRequest(strings.NewReader(raw)); err == nil {
			require.Nil(t, req.URL.User)
			require.LessOrEqual(t, req.ContentLength, int64(64<<20))
		}
	})
}
