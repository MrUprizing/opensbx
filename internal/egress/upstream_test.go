package egress

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestIdleReuseRequiresFreshApprovalAndSameOrigin(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, r.Method == "POST", r.Close)
		_, _ = io.WriteString(w, r.Host)
	}))
	defer server.Close()
	p := testProxy(t)
	defer p.closeIdle()
	p.rules.AllowDomains = append(p.rules.AllowDomains, "other.example")
	one := netip.MustParseAddr("1.1.1.1")
	two := netip.MustParseAddr("8.8.8.8")
	answers := []netip.Addr{one, two}
	var lookups, checks, dials atomic.Int32
	p.lookup = func(context.Context, string, string) ([]netip.Addr, error) {
		lookups.Add(1)
		return answers, nil
	}
	var local []net.Addr
	p.interfaces = func() ([]net.Addr, error) {
		checks.Add(1)
		return local, nil
	}
	p.dial = func(ctx context.Context, network, address string) (net.Conn, error) {
		dials.Add(1)
		assert.Contains(t, []string{"1.1.1.1:80", "8.8.8.8:80"}, address)
		return (&net.Dialer{}).DialContext(ctx, network, server.Listener.Addr().String())
	}
	get := func(host string) string {
		return request(t, openStream(t, p), "GET http://"+host+"/ HTTP/1.1\r\nHost: "+host+"\r\nConnection: close\r\n\r\n")
	}
	require.Contains(t, get("ok.example"), "ok.example")
	answers = []netip.Addr{two, one}
	require.Contains(t, get("ok.example"), "ok.example")
	require.EqualValues(t, 1, dials.Load())
	answers = append(answers, netip.MustParseAddr("10.1.1.1"))
	require.Equal(t, forbidden, get("ok.example"))
	answers = []netip.Addr{one, two}
	_, lan, err := net.ParseCIDR("1.1.1.0/24")
	require.NoError(t, err)
	local = []net.Addr{lan}
	require.Equal(t, forbidden, get("ok.example"))
	local = nil
	require.EqualValues(t, 4, lookups.Load())
	require.EqualValues(t, 4, checks.Load())
	require.EqualValues(t, 1, dials.Load())
	require.Contains(t, get("other.example"), "other.example")
	answers = []netip.Addr{two}
	require.Contains(t, get("ok.example"), "ok.example")
	require.EqualValues(t, 3, dials.Load())
	require.Contains(t, request(t, openStream(t, p), "POST http://ok.example/ HTTP/1.1\r\nHost: ok.example\r\nContent-Length: 0\r\nIdempotency-Key: x\r\n\r\n"), "ok.example")
	require.EqualValues(t, 4, dials.Load())
	require.Contains(t, get("ok.example"), "ok.example")
	require.EqualValues(t, 4, dials.Load())
}

func TestUpstreamPoolBoundsAndShutdown(t *testing.T) {
	p := testProxy(t)
	ips := []netip.Addr{netip.MustParseAddr("1.1.1.1")}
	leased := make([]*upstream, 20)
	for i := range leased {
		leased[i] = p.acquire("ok.example", "https", ips, true)
	}
	for _, u := range leased {
		p.release(u)
	}
	require.Len(t, p.idle, 16)
	httpOnly := p.acquire("ok.example", "http", ips, true)
	require.Len(t, p.idle, 16)
	_, err := httpOnly.transport.DialContext(t.Context(), "tcp", "ok.example:80")
	require.ErrorIs(t, err, errDenied)
	p.closeIdle()
	p.release(httpOnly)
	require.Empty(t, p.idle)
}
