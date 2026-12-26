package service

import (
	"context"
	"fmt"

	"opensbx/internal/egress"
	"opensbx/internal/sandbox"
)

const restrictedPIDs = 128

func resolveSecurity(o sandbox.SecurityOptions, minimum string, ports int, caps sandbox.SecurityCapabilities) (sandbox.SecurityPolicy, error) {
	var p sandbox.SecurityPolicy
	invalid := func(reason string) (sandbox.SecurityPolicy, error) {
		return sandbox.SecurityPolicy{}, fmt.Errorf("%w: %s", sandbox.ErrInvalidInput, reason)
	}
	p.Version = 1
	p.Profile = o.Profile
	if p.Profile == "" {
		p.Profile = "compatible"
		if minimum == "restricted" {
			p.Profile = minimum
		}
	}
	if p.Profile != "compatible" && p.Profile != "restricted" {
		return invalid("profile must be compatible or restricted")
	}
	restricted := p.Profile == "restricted"
	if minimum == "restricted" && !restricted {
		return invalid("server requires the restricted profile")
	}
	p.Network = o.Network
	if p.Network == "" {
		p.Network = "default"
		if restricted {
			p.Network = "none"
		}
	}
	if p.Network != "default" && !p.Isolated() {
		return invalid("network must be default, none or allowlist")
	}
	if p.Isolated() && ports != 0 {
		return invalid("network " + p.Network + " cannot publish ports")
	}
	rules, err := egress.Normalize(p.Network, o.Rules)
	if err != nil {
		return invalid(err.Error())
	}
	p.Egress = rules
	enabled := func(value *bool) bool {
		if value == nil {
			return restricted
		}
		return *value
	}
	p.ReadOnly = enabled(o.ReadOnly)
	p.DropAllCapabilities = enabled(o.DropAllCapabilities)
	p.NoNewPrivileges = enabled(o.NoNewPrivileges)
	if p.ReadOnly {
		// Keep command identity handshakes and scratch writes off the root.
		p.TmpMiB = 64
	}
	if restricted {
		if p.Network != "none" || !p.ReadOnly || !p.DropAllCapabilities || !p.NoNewPrivileges {
			return invalid("cannot relax the restricted profile")
		}
		p.PIDs = restrictedPIDs
	}
	if o.PIDs != nil {
		if *o.PIDs < 1 || *o.PIDs > 1<<31-1 || restricted && *o.PIDs > restrictedPIDs {
			return invalid("pids must be positive and within the profile limit")
		}
		p.PIDs = *o.PIDs
	}
	if o.StorageMiB != nil {
		if *o.StorageMiB <= 0 || *o.StorageMiB > (1<<63-1)>>20 || p.ReadOnly {
			return invalid("storage_mib requires a positive writable-layer size and a writable root")
		}
		p.StorageMiB = *o.StorageMiB
	}
	for _, check := range []struct {
		required, supported bool
		name                string
	}{
		{p.Network == "none", caps.NetworkNone, "isolated networking"},
		{p.Network == "allowlist", caps.NetworkNone && caps.NetworkAllowlist, "allowlist networking"},
		{p.ReadOnly, caps.ReadOnly, "read-only root"},
		{p.DropAllCapabilities, caps.DropAllCapabilities, "drop all capabilities"},
		{p.NoNewPrivileges, caps.NoNewPrivileges, "no-new-privileges"},
		{p.PIDs > 0, caps.PIDs, "process limit"},
		{p.StorageMiB > 0, caps.Storage, "writable-layer quota"},
		{p.TmpMiB > 0, caps.BoundedTmp, "bounded /tmp"},
	} {
		if check.required && !check.supported {
			return sandbox.SecurityPolicy{}, fmt.Errorf("%w: %s", sandbox.ErrUnsupported, check.name)
		}
	}
	return p, nil
}

// RequireProfile runs once after recovery and before serving. A stricter
// daemon must not expose weaker existing resources through exec or the proxy.
func (s *Service) RequireProfile(ctx context.Context, minimum string) error {
	if minimum != "compatible" && minimum != "restricted" {
		return fmt.Errorf("%w: unknown minimum profile", sandbox.ErrInvalidInput)
	}
	if _, err := resolveSecurity(sandbox.SecurityOptions{}, minimum, 0, s.caps.Security); err != nil {
		return err
	}
	rows, err := s.repo.WithContext(ctx).FindAll()
	if err != nil {
		return err
	}
	for _, row := range rows {
		if err := validateStoredPolicy(row.Security, minimum, len(row.Ports), s.caps.Security); err != nil {
			return fmt.Errorf("existing sandbox %s does not meet the minimum profile or has invalid security settings: %w", row.ID, err)
		}
	}
	s.minimum = minimum
	return nil
}

// Reuse creation rules for both profiles. A persisted policy is already
// resolved, so applying defaults must reproduce every field exactly.
func validateStoredPolicy(p *sandbox.SecurityPolicy, minimum string, ports int, caps sandbox.SecurityCapabilities) error {
	if p == nil {
		return fmt.Errorf("missing security policy")
	}
	resolved, err := resolveSecurity(policyOptions(*p), minimum, ports, caps)
	if err != nil {
		return err
	}
	if resolved != *p {
		return fmt.Errorf("inconsistent resolved security policy")
	}
	return nil
}

func policyOptions(p sandbox.SecurityPolicy) sandbox.SecurityOptions {
	options := sandbox.SecurityOptions{
		Profile: p.Profile, Network: p.Network, Rules: p.Egress.Rules(), ReadOnly: &p.ReadOnly,
		DropAllCapabilities: &p.DropAllCapabilities, NoNewPrivileges: &p.NoNewPrivileges,
	}
	if p.PIDs != 0 {
		options.PIDs = &p.PIDs
	}
	if p.StorageMiB != 0 {
		options.StorageMiB = &p.StorageMiB
	}
	return options
}
