package egress

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"opensbx/internal/sandbox"
)

func TestNormalize(t *testing.T) {
	input := sandbox.NetworkRules{AllowDomains: []string{"B.example.", "a.example", "a.example"}, AllowCIDRs: []string{"2606:4700:0000::/32"}, BlockPrivateNetworks: new(true)}
	got, err := Normalize("allowlist", input)
	require.NoError(t, err)
	require.Equal(t, sandbox.RuleSet{AllowDomains: "a.example,b.example", AllowCIDRs: "2606:4700::/32"}, got)
	require.Equal(t, "B.example.", input.AllowDomains[0])
	_, err = Normalize("none", input)
	require.Error(t, err)
	_, err = Normalize("default", sandbox.NetworkRules{})
	require.NoError(t, err)
	for _, invalid := range []sandbox.NetworkRules{
		{}, {DenyDomains: []string{"a.example"}}, {AllowDomains: make([]string, 129)},
		{AllowDomains: input.AllowDomains, BlockPrivateNetworks: new(false)},
		{AllowCIDRs: []string{"::ffff:8.8.8.8/128"}}, {AllowCIDRs: []string{"8.8.8.8/24"}},
		{AllowCIDRs: []string{"8.8.8.8"}}, {AllowCIDRs: []string{"0.0.0.0/0"}, DenyDomains: []string{"*"}},
	} {
		_, err := Normalize("allowlist", invalid)
		require.Error(t, err)
	}
	for _, name := range []string{"localhost", "*.example", "x..test", "wrong.local", "foo.internal", "a.localhost", "a.onion", "a.arpa", "a.example:443", "a.123", "é.example", "a-.example", "-a.example", "1.1.1.1", "a,b.example", strings.Repeat("x", 64) + ".com"} {
		_, err := domain(name)
		require.Error(t, err, name)
	}
}

func TestConnectionPolicy(t *testing.T) {
	p := newPolicy(sandbox.RuleSet{AllowDomains: "packages.example,bad.example", DenyDomains: "bad.example", AllowCIDRs: "0.0.0.0/0,::/0", DenyCIDRs: "8.8.8.0/24"})
	_, lan, err := net.ParseCIDR("9.9.9.1/24")
	require.NoError(t, err)
	p.interfaces = func() ([]net.Addr, error) { return []net.Addr{lan}, nil }
	public := netip.MustParseAddr("1.1.1.1")
	ips := []netip.Addr{public}
	calls := 0
	p.lookup = func(_ context.Context, network, host string) ([]netip.Addr, error) {
		require.Equal(t, "packages.example.", host)
		calls++
		return ips, nil
	}
	var dials []string
	p.dial = func(_ context.Context, network, addr string) (net.Conn, error) {
		dials = append(dials, addr)
		if addr == "1.1.1.1:443" {
			return nil, errors.New("down")
		}
		a, b := net.Pipe()
		b.Close()
		return a, nil
	}
	for _, addr := range []string{"bad.example", "other.example", "localhost", "127.0.0.1", "169.254.169.254", "100.100.100.200", "168.63.129.16", "10.0.0.1", "192.168.0.2", "::1", "::ffff:127.0.0.1", "fd00::1", "fe80::1%en0", "64:ff9b::a00:1", "8.8.8.8", "9.9.9.2"} {
		_, err := p.resolve(t.Context(), addr)
		require.ErrorIs(t, err, errDenied, addr)
	}
	require.Zero(t, calls)
	require.Empty(t, dials)
	const addr = "packages.example"
	approved, err := p.resolve(t.Context(), addr)
	require.NoError(t, err)
	_, err = p.dialApproved(t.Context(), "tcp", "443", approved)
	require.ErrorContains(t, err, "failed")
	ips = append(ips, netip.MustParseAddr("2606:4700:4700::1111"))
	approved, err = p.resolve(t.Context(), addr)
	require.NoError(t, err)
	c, err := p.dialApproved(t.Context(), "tcp", "443", approved)
	require.NoError(t, err)
	c.Close()
	require.Equal(t, []string{"1.1.1.1:443", "1.1.1.1:443", "[2606:4700:4700::1111]:443"}, dials)
	for _, ip := range []string{"8.8.8.8", "9.9.9.3", "::ffff:192.168.1.1", "169.254.169.254", "fd00::2"} {
		ips = []netip.Addr{public, netip.MustParseAddr(ip)}
		_, err = p.resolve(t.Context(), addr)
		require.ErrorIs(t, err, errDenied)
	}
	require.Len(t, dials, 3)
	require.Equal(t, 7, calls)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = p.dialApproved(ctx, "tcp", "443", approved)
	require.ErrorIs(t, err, context.Canceled)
	require.Len(t, dials, 3)
	ips = nil
	_, err = p.resolve(t.Context(), addr)
	require.ErrorIs(t, err, errDenied)
	p.interfaces = func() ([]net.Addr, error) { return nil, errors.New("no interfaces") }
	_, err = p.resolve(t.Context(), "1.1.1.1")
	require.ErrorIs(t, err, errDenied)
}

func FuzzRuleRoundTrip(f *testing.F) {
	f.Add("Packages.Example.", "2606:4700::/32")
	f.Add("127.0.0.1", "0.0.0.0/0")
	f.Fuzz(func(t *testing.T, name, cidr string) {
		v, err := Normalize("allowlist", sandbox.NetworkRules{AllowDomains: []string{name}, DenyCIDRs: []string{cidr}})
		if err != nil {
			return
		}
		next, err := Normalize("allowlist", v.Rules())
		require.NoError(t, err)
		require.Equal(t, v, next)
		require.Len(t, v.Rules().AllowDomains, 1)
	})
}
