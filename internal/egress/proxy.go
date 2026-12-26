package egress

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync/atomic"
	"time"
)

// One ephemeral issuer per attachment. Only its public certificate travels
// over the guest stream. Never install this issuer in the host trust store.
type proxy struct {
	policy
	upstreams
	reserved atomic.Bool
	ca       *x509.Certificate
	key      *ecdsa.PrivateKey
	root     []byte
}

func newProxy(p policy) (*proxy, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	ca := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "OpenSBX sandbox egress"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().AddDate(1, 0, 0),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign, MaxPathLenZero: true}
	der, err := x509.CreateCertificate(rand.Reader, ca, ca, &key.PublicKey, key)
	if err != nil {
		return nil, err
	}
	return &proxy{policy: p, ca: ca, key: key, root: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})}, nil
}

func (p *proxy) certificate(host string) (tls.Certificate, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, err
	}
	leaf := &x509.Certificate{NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	if ip, err := netip.ParseAddr(host); err == nil {
		leaf.IPAddresses = []net.IP{ip.AsSlice()}
	} else {
		leaf.DNSNames = []string{host}
	}
	der, err := x509.CreateCertificate(rand.Reader, leaf, p.ca, &key.PublicKey, p.key)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, err
}

const forbidden = "HTTP/1.1 403 Forbidden\r\nConnection: close\r\nContent-Length: 0\r\n\r\n"

// Accept one request per stream. Never forward raw CONNECT bytes: even after a
// permitted handshake the client could send a different Host on a shared CDN.
func (p *proxy) serve(ctx context.Context, conn net.Conn) {
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(15 * time.Second))
	req, err := readRequest(conn)
	if err != nil {
		return
	}
	if req.Method == http.MethodConnect {
		name, port, err := net.SplitHostPort(req.RequestURI)
		host, errHost := p.authorize(name)
		if err != nil || errHost != nil || port != "443" || req.ContentLength != 0 {
			_, _ = io.WriteString(conn, forbidden)
			return
		}
		cert, err := p.certificate(host)
		if err != nil {
			return
		}
		if _, err = io.WriteString(conn, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
			return
		}
		secure := tls.Server(conn, &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{cert}})
		if err = secure.HandshakeContext(ctx); err != nil {
			return
		}
		defer secure.Close()
		conn = secure
		sni := secure.ConnectionState().ServerName
		if sni != "" && !strings.EqualFold(sni, host) {
			return
		}
		req, err = readRequest(conn)
		if err != nil {
			return
		}
		if !sameAuthority(req.Host, host, "443") || req.URL.IsAbs() || !strings.HasPrefix(req.RequestURI, "/") {
			_, _ = io.WriteString(conn, forbidden)
			return
		}
		p.forward(ctx, conn, req, host, "https")
		return
	}
	host, err := p.authorize(req.URL.Hostname())
	if err != nil || req.URL.Scheme != "http" || !sameAuthority(req.URL.Host, host, "80") {
		_, _ = io.WriteString(conn, forbidden)
		return
	}
	p.forward(ctx, conn, req, host, "http")
}

func readRequest(r io.Reader) (*http.Request, error) {
	limit := &io.LimitedReader{R: r, N: 64 << 10}
	req, err := http.ReadRequest(bufio.NewReader(limit))
	if err != nil {
		return nil, err
	}
	if req.ProtoMajor != 1 || req.URL.User != nil || req.URL.Opaque != "" || req.URL.Fragment != "" ||
		req.Header.Get("Upgrade") != "" || req.Header.Get("Expect") != "" || req.ContentLength > 64<<20 {
		return nil, errDenied
	}
	limit.N = 65 << 20
	// Preserve the explicit empty body. Wrapping NoBody would make the
	// transport send an empty chunked upload for a zero-length POST.
	if req.Body != http.NoBody {
		req.Body = http.MaxBytesReader(nil, req.Body, 64<<20)
	}
	return req, nil
}

func sameAuthority(authority, host, port string) bool {
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	return strings.EqualFold(authority, host) || strings.EqualFold(authority, host+":"+port) ||
		strings.EqualFold(authority, host+".") || strings.EqualFold(authority, host+".:"+port)
}

func (p *proxy) forward(ctx context.Context, conn net.Conn, req *http.Request, host, scheme string) {
	if req.Method == http.MethodConnect || req.Method == "TRACE" {
		_, _ = io.WriteString(conn, forbidden)
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	deadline, _ := ctx.Deadline()
	_ = conn.SetDeadline(deadline)
	dialCtx, stop := context.WithTimeout(ctx, 15*time.Second)
	defer stop()
	ips, err := p.resolve(dialCtx, host)
	if err != nil {
		_, _ = io.WriteString(conn, forbidden)
		return
	}
	// A guest still gets one response per stream. Only bodyless reads can
	// reuse an upstream socket; never retry a mutation on a stale connection.
	reuse := (req.Method == "GET" || req.Method == "HEAD") && req.Body == http.NoBody
	up := p.acquire(host, scheme, ips, reuse)
	defer p.release(up)
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	req = req.WithContext(context.WithValue(ctx, dialContextKey{}, dialCtx))
	req.RequestURI = ""
	req.URL.Scheme, req.URL.Host, req.Host = scheme, host, host
	req.Close = !reuse
	req.Trailer = nil
	for _, h := range []string{"Connection", "Proxy-Connection", "Proxy-Authorization", "Proxy-Authenticate", "Keep-Alive", "Te", "Trailer", "Upgrade"} {
		req.Header.Del(h)
	}
	resp, err := up.transport.RoundTrip(req)
	if err != nil {
		if errors.Is(err, errDenied) {
			_, _ = io.WriteString(conn, forbidden)
		} else {
			_, _ = io.WriteString(conn, "HTTP/1.1 502 Bad Gateway\r\nConnection: close\r\nContent-Length: 0\r\n\r\n")
		}
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusSwitchingProtocols {
		return
	}
	resp.Close = true
	resp.Header.Set("Connection", "close")
	_ = resp.Write(conn)
}
