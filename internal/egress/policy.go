// Package egress enforces guest HTTP and HTTPS policy on the host.
package egress

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"strings"
	"time"

	"opensbx/internal/publicnet"
	"opensbx/internal/sandbox"
)

var errDenied = errors.New("egress denied")

func domain(s string) (string, error) {
	s = strings.TrimSuffix(s, ".")
	if len(s) > 253 || !strings.Contains(s, ".") {
		return "", errDenied
	}
	for i := range len(s) {
		if s[i] > 127 {
			return "", errDenied
		}
	}
	s = strings.ToLower(s)
	for _, suffix := range []string{".local", ".localhost", ".internal", ".arpa", ".onion"} {
		if strings.HasSuffix(s, suffix) {
			return "", errDenied
		}
	}
	labels := strings.Split(s, ".")
	for _, label := range labels {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return "", errDenied
		}
		for _, c := range label {
			if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-') {
				return "", errDenied
			}
		}
	}
	if labels[len(labels)-1][0] < 'a' {
		return "", errDenied
	}
	return s, nil
}

func prefix(s string) (string, error) {
	p, err := netip.ParsePrefix(s)
	if err != nil || p.Addr().Is4In6() || p.Masked() != p {
		return "", errDenied
	}
	return p.String(), nil
}

func Normalize(network string, r sandbox.NetworkRules) (sandbox.RuleSet, error) {
	var out sandbox.RuleSet
	if network != "allowlist" {
		if !r.Empty() {
			return out, errors.New("egress rules require network allowlist")
		}
		return out, nil
	}
	if r.BlockPrivateNetworks != nil && !*r.BlockPrivateNetworks {
		return out, errors.New("allowlist requires private network blocking")
	}
	if len(r.AllowDomains)+len(r.AllowCIDRs) == 0 {
		return out, errors.New("allowlist requires an allowed domain or CIDR")
	}
	if len(r.AllowDomains)+len(r.AllowCIDRs)+len(r.DenyDomains)+len(r.DenyCIDRs) > 128 {
		return out, errors.New("at most 128 egress rules are allowed")
	}
	for _, group := range []struct {
		src   []string
		dst   *string
		parse func(string) (string, error)
		name  string
	}{
		{r.AllowDomains, &out.AllowDomains, domain, "allow_domains"},
		{r.DenyDomains, &out.DenyDomains, domain, "deny_domains"},
		{r.AllowCIDRs, &out.AllowCIDRs, prefix, "allow_cidrs"},
		{r.DenyCIDRs, &out.DenyCIDRs, prefix, "deny_cidrs"},
	} {
		v := slices.Clone(group.src)
		for i, s := range v {
			value, err := group.parse(s)
			if err != nil {
				return sandbox.RuleSet{}, fmt.Errorf("invalid %s rule at index %d", group.name, i)
			}
			v[i] = value
		}
		slices.Sort(v)
		*group.dst = strings.Join(slices.Compact(v), ",")
	}
	return out, nil
}

type policy struct {
	rules      sandbox.NetworkRules
	lookup     func(context.Context, string, string) ([]netip.Addr, error)
	interfaces func() ([]net.Addr, error)
	dial       func(context.Context, string, string) (net.Conn, error)
}

func newPolicy(r sandbox.RuleSet) policy {
	return policy{r.Rules(), net.DefaultResolver.LookupNetIP, net.InterfaceAddrs, (&net.Dialer{Timeout: 5 * time.Second}).DialContext}
}

func contains(prefixes []string, ip netip.Addr) bool {
	for _, p := range prefixes {
		if netip.MustParsePrefix(p).Contains(ip) {
			return true
		}
	}
	return false
}

// CIDRs authorize literal destinations only. A name is never resolved unless
// explicitly permitted, including when a broad address range is allowed.
func (p policy) authorize(host string) (string, error) {
	if ip, err := netip.ParseAddr(host); err == nil {
		if !publicnet.Address(ip) || !contains(p.rules.AllowCIDRs, ip.Unmap()) || contains(p.rules.DenyCIDRs, ip.Unmap()) {
			return "", errDenied
		}
		return ip.Unmap().String(), nil
	}
	name, err := domain(host)
	if err != nil || !slices.Contains(p.rules.AllowDomains, name) || slices.Contains(p.rules.DenyDomains, name) {
		return "", errDenied
	}
	return name, nil
}

// Resolve the whole answer before consulting even an idle connection.
func (p policy) resolve(ctx context.Context, host string) ([]netip.Addr, error) {
	host, err := p.authorize(host)
	if err != nil {
		return nil, err
	}
	ip, err := netip.ParseAddr(host)
	ips := []netip.Addr{ip}
	if err != nil {
		ips, err = p.lookup(ctx, "ip", host+".")
		if err != nil || len(ips) == 0 {
			return nil, errDenied
		}
	}
	local, err := p.interfaces()
	if err != nil {
		return nil, errDenied
	}
	for _, ip := range ips {
		if !publicnet.Address(ip) || contains(p.rules.DenyCIDRs, ip.Unmap()) {
			return nil, errDenied
		}
		for _, a := range local {
			if n, ok := a.(*net.IPNet); !ok || n.Contains(ip.Unmap().AsSlice()) {
				return nil, errDenied
			}
		}
	}
	return ips, nil
}

func (p policy) dialApproved(ctx context.Context, network, port string, ips []netip.Addr) (net.Conn, error) {
	for _, ip := range ips {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		conn, err := p.dial(ctx, network, net.JoinHostPort(ip.Unmap().String(), port))
		if err == nil {
			return conn, nil
		}
	}
	return nil, errors.New("egress connection failed")
}
