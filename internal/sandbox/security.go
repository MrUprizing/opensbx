package sandbox

import "strings"

// NetworkRules are caller-supplied exact names and address prefixes.
type NetworkRules struct {
	AllowDomains, DenyDomains, AllowCIDRs, DenyCIDRs []string
	BlockPrivateNetworks                             *bool
}

func (r NetworkRules) Empty() bool {
	return r.AllowDomains == nil && r.DenyDomains == nil && r.AllowCIDRs == nil && r.DenyCIDRs == nil && r.BlockPrivateNetworks == nil
}

// RuleSet is immutable and comparable, including in WarmImage keys. The
// canonical domain and prefix grammars never contain a comma.
type RuleSet struct {
	AllowDomains, DenyDomains, AllowCIDRs, DenyCIDRs string
}

func (r RuleSet) Rules() NetworkRules {
	list := func(s string) []string {
		if s == "" {
			return nil
		}
		return strings.Split(s, ",")
	}
	return NetworkRules{AllowDomains: list(r.AllowDomains), DenyDomains: list(r.DenyDomains),
		AllowCIDRs: list(r.AllowCIDRs), DenyCIDRs: list(r.DenyCIDRs)}
}

// SecurityOptions preserves the difference between omission and an explicit
// attempt to relax a profile. Limits are expressed in tasks and whole MiB.
type SecurityOptions struct {
	Rules                                          NetworkRules
	Profile, Network                               string
	ReadOnly, DropAllCapabilities, NoNewPrivileges *bool
	PIDs, StorageMiB                               *int64
}

type SecurityCapabilities struct {
	NetworkAllowlist                                            bool
	NetworkNone, ReadOnly, DropAllCapabilities, NoNewPrivileges bool
	PIDs, Storage, BoundedTmp                                   bool
}

// SecurityPolicy is the resolved, immutable creation policy.
type SecurityPolicy struct {
	Egress                                         RuleSet
	Version                                        int
	Profile, Network                               string
	ReadOnly, DropAllCapabilities, NoNewPrivileges bool
	PIDs, StorageMiB, TmpMiB                       int64
}

func (p SecurityPolicy) Constrained() bool {
	return p.Isolated() || p.ReadOnly || p.DropAllCapabilities || p.NoNewPrivileges ||
		p.PIDs != 0 || p.StorageMiB != 0 || p.TmpMiB != 0
}

func (p SecurityPolicy) Isolated() bool { return p.Network == "none" || p.Network == "allowlist" }
