package workspace

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"
)

const (
	remoteTimeout    = 2 * time.Minute
	maxDownloadBytes = 256 << 20
)

var errRemoteURL = errors.New("workspace source requires a public HTTPS URL without credentials or fragments")

// IsGlobalUnicast includes special-purpose networks, including carrier NAT,
// documentation, benchmarking and IPv6 transition addresses.
var globalIPv6 = netip.MustParsePrefix("2000::/3")
var specialNetworks = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("168.63.129.16/32"), // Azure platform virtual IP
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("192.88.99.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("2001::/23"),
	netip.MustParsePrefix("2001:db8::/32"),
	netip.MustParsePrefix("2002::/16"),
	netip.MustParsePrefix("3fff::/20"),
}

func publicAddress(ip netip.Addr) bool {
	ip = ip.Unmap()
	if !ip.IsGlobalUnicast() || ip.IsPrivate() || ip.Zone() != "" ||
		ip.Is6() && !globalIPv6.Contains(ip) {
		return false
	}
	for _, p := range specialNetworks {
		if p.Contains(ip) {
			return false
		}
	}
	return true
}

func checkRemoteURL(u *url.URL) error {
	host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	if u.Scheme != "https" || u.User != nil || u.Fragment != "" || u.Opaque != "" ||
		host == "" || host == "localhost" || strings.HasSuffix(host, ".localhost") ||
		strings.HasSuffix(host, ".local") || strings.Contains(host, "%") {
		return errRemoteURL
	}
	if ip, err := netip.ParseAddr(host); err == nil && !publicAddress(ip) {
		return errRemoteURL
	}
	return nil
}

type remoteDialer struct {
	lookup func(context.Context, string, string) ([]netip.Addr, error)
	dial   func(context.Context, string, string) (net.Conn, error)
}

func (d remoteDialer) dialContext(ctx context.Context, network, address string) (net.Conn, error) {
	// The HTTP transport can detach a connection attempt from its request.
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, errRemoteURL
	}
	ips, err := d.lookup(ctx, "ip", host)
	if err != nil || len(ips) == 0 {
		return nil, errors.New("cannot resolve workspace host")
	}
	// Reject mixed answers. Dial only validated numeric addresses, leaving the
	// original hostname on the request for TLS certificate verification.
	for _, ip := range ips {
		if !publicAddress(ip) {
			return nil, errRemoteURL
		}
	}
	for _, ip := range ips {
		conn, err := d.dial(ctx, network, net.JoinHostPort(ip.Unmap().String(), port))
		if err == nil {
			return conn, nil
		}
	}
	return nil, errors.New("cannot connect to workspace host")
}

func remoteClient() *http.Client {
	d := remoteDialer{net.DefaultResolver.LookupNetIP, (&net.Dialer{Timeout: 10 * time.Second}).DialContext}
	return &http.Client{
		Transport: &http.Transport{
			DialContext:            d.dialContext,
			DisableCompression:     true,
			DisableKeepAlives:      true,
			MaxResponseHeaderBytes: 64 << 10,
			TLSHandshakeTimeout:    10 * time.Second,
			ResponseHeaderTimeout:  30 * time.Second,
		},
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) > 3 {
				return errors.New("too many workspace redirects")
			}
			req.Header.Del("Referer")
			return checkRemoteURL(req.URL)
		},
	}
}

func remoteGet(ctx context.Context, client *http.Client, raw string, limit int64) (io.ReadCloser, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, raw, nil)
	if err != nil || checkRemoteURL(req.URL) != nil {
		return nil, errRemoteURL
	}
	resp, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		// net/http errors can include the full URL, including query secrets.
		return nil, errors.New("workspace HTTPS request failed")
	}
	if resp.StatusCode != http.StatusOK || resp.ContentLength > limit {
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("workspace download returned HTTP %d", resp.StatusCode)
		}
		return nil, errors.New("workspace download exceeds size limit")
	}
	return resp.Body, nil
}
