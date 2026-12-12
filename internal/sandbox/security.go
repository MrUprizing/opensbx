package sandbox

// SecurityOptions preserves the difference between omission and an explicit
// attempt to relax a profile. Limits are expressed in tasks and whole MiB.
type SecurityOptions struct {
	Profile, Network                               string
	ReadOnly, DropAllCapabilities, NoNewPrivileges *bool
	PIDs, StorageMiB                               *int64
}

type SecurityCapabilities struct {
	NetworkNone, ReadOnly, DropAllCapabilities, NoNewPrivileges bool
	PIDs, Storage, BoundedTmp                                   bool
}

// SecurityPolicy is the resolved, immutable creation policy. A nil policy on
// an existing sandbox means that no enforcement record is available.
type SecurityPolicy struct {
	Version                                        int
	Profile, Network                               string
	ReadOnly, DropAllCapabilities, NoNewPrivileges bool
	PIDs, StorageMiB, TmpMiB                       int64
}

func (p SecurityPolicy) Constrained() bool {
	return p.Network == "none" || p.ReadOnly || p.DropAllCapabilities || p.NoNewPrivileges ||
		p.PIDs != 0 || p.StorageMiB != 0 || p.TmpMiB != 0
}
