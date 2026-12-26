package egress

import (
	"context"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"sync"
	"time"
)

// Each attachment owns its own idle list. Lease one transport exclusively
// until the response body is closed, including on cancellation or eviction.
type upstreams struct {
	mu     sync.Mutex
	idle   []*upstream
	closed bool
}

type upstream struct {
	host, scheme string
	ips          []netip.Addr
	transport    *http.Transport
}

type dialContextKey struct{}

func (p *proxy) acquire(host, scheme string, ips []netip.Addr, reuse bool) *upstream {
	if reuse {
		p.mu.Lock()
		for i := len(p.idle) - 1; i >= 0; i-- {
			u := p.idle[i]
			// DNS order may rotate. Every possible dial of the leased
			// transport must still belong to this request's checked set.
			if u.host == host && u.scheme == scheme && len(u.ips) == len(ips) &&
				!slices.ContainsFunc(u.ips, func(ip netip.Addr) bool { return !slices.Contains(ips, ip) }) {
				p.idle = slices.Delete(p.idle, i, i+1)
				p.mu.Unlock()
				return u
			}
		}
		p.mu.Unlock()
	}
	port := "80"
	if scheme == "https" {
		port = "443"
	}
	u := &upstream{host: host, scheme: scheme, ips: slices.Clone(ips)}
	u.transport = &http.Transport{
		DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
			// net/http detaches dial cancellation. Keep the originating
			// stream's deadline and revocation even across transport reuse.
			dialCtx, ok := ctx.Value(dialContextKey{}).(context.Context)
			if !ok || address != net.JoinHostPort(host, port) {
				return nil, errDenied
			}
			return p.dialApproved(dialCtx, network, port, u.ips)
		},
		DisableKeepAlives: !reuse, DisableCompression: true,
		MaxIdleConns: 1, IdleConnTimeout: 30 * time.Second,
		TLSHandshakeTimeout: 10 * time.Second, ResponseHeaderTimeout: 30 * time.Second, MaxResponseHeaderBytes: 64 << 10,
	}
	return u
}

func (s *upstreams) release(u *upstream) {
	s.mu.Lock()
	if s.closed || u.transport.DisableKeepAlives {
		s.mu.Unlock()
		u.transport.CloseIdleConnections()
		return
	}
	var evicted *upstream
	if len(s.idle) == 16 {
		evicted = s.idle[0]
		s.idle = slices.Delete(s.idle, 0, 1)
	}
	s.idle = append(s.idle, u)
	s.mu.Unlock()
	if evicted != nil {
		evicted.transport.CloseIdleConnections()
	}
}

func (s *upstreams) closeIdle() {
	s.mu.Lock()
	s.closed = true
	idle := s.idle
	s.idle = nil
	s.mu.Unlock()
	for _, u := range idle {
		u.transport.CloseIdleConnections()
	}
}
