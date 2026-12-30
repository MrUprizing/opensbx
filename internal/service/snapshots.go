package service

import (
	"context"
	"errors"
	"fmt"
	"time"

	"opensbx/internal/sandbox"
	"opensbx/internal/snapshots"
)

var _ sandbox.Snapshots = (*Service)(nil)

func (s *Service) resolveSnapshotPolicy(p *sandbox.SnapshotPolicy, req provisionRequest) error {
	if *p == (sandbox.SnapshotPolicy{}) {
		return nil
	}
	if !p.OnStop || p.KeepLast < 0 || p.Expiration < 0 || p.Expiration%time.Second != 0 || req.reserve || req.ephemeral {
		return fmt.Errorf("%w: snapshot retention requires snapshot-on-stop on a persistent sandbox and positive limits in whole seconds", sandbox.ErrInvalidInput)
	}
	if s.snaps == nil || !s.caps.Snapshots {
		return sandbox.ErrUnsupported
	}
	if p.KeepLast == 0 {
		p.KeepLast = 3
	}
	if p.Expiration == 0 {
		p.Expiration = 7 * 24 * time.Hour
	}
	return nil
}

func (s *Service) OpenSnapshots(ctx context.Context, dir string, budgetBytes int64) error {
	exporter, ok := s.Runtime.(sandbox.RootFSExporter)
	if !ok {
		return sandbox.ErrUnsupported
	}
	store, err := snapshots.Open(ctx, dir, s.repo, s.images, s.caps, exporter, budgetBytes)
	if err != nil {
		return err
	}
	s.snaps = store
	s.caps.Snapshots = s.caps.Runtime == "container" || s.caps.Snapshots
	return nil
}

func (s *Service) PruneSnapshots(ctx context.Context, dryRun bool) (sandbox.PruneReport, error) {
	if s.snaps == nil {
		return sandbox.PruneReport{}, sandbox.ErrUnsupported
	}
	return s.snaps.Prune(ctx, dryRun)
}

// StartSnapshots runs after runtime recovery and minimum-profile validation.
func (s *Service) StartSnapshots(parent context.Context) func() {
	if !s.caps.Snapshots {
		return func() {}
	}
	ctx, cancel := context.WithCancel(parent)
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.snaps.Run(ctx)
	}()
	return func() {
		cancel()
		<-done
	}
}

func (s *Service) ListSnapshots(ctx context.Context) ([]sandbox.Snapshot, error) {
	if s.snaps == nil {
		return nil, sandbox.ErrUnsupported
	}
	return s.snaps.List(ctx)
}

func (s *Service) SnapshotTree(ctx context.Context) ([]sandbox.SnapshotNode, error) {
	items, err := s.ListSnapshots(ctx)
	if err != nil {
		return nil, err
	}
	return snapshotTree(items)
}

// Use an iterative preorder so a long chain of restores cannot exhaust the
// stack or force clients to parse arbitrarily nested JSON. List is newest first.
func snapshotTree(items []sandbox.Snapshot) ([]sandbox.SnapshotNode, error) {
	known := make(map[sandbox.SnapshotID]bool, len(items))
	for _, item := range items {
		known[item.ID] = true
	}
	children := make(map[sandbox.SnapshotID][]sandbox.Snapshot)
	var stack []sandbox.SnapshotNode
	for _, item := range items {
		parent := item.ParentSnapshotID
		if parent != "" && known[parent] {
			children[parent] = append(children[parent], item)
		} else {
			stack = append(stack, sandbox.SnapshotNode{Snapshot: item, MissingParent: parent != ""})
		}
	}
	tree := make([]sandbox.SnapshotNode, 0, len(items))
	for len(stack) > 0 {
		i := len(stack) - 1
		node := stack[i]
		stack = stack[:i]
		tree = append(tree, node)
		for _, child := range children[node.Snapshot.ID] {
			stack = append(stack, sandbox.SnapshotNode{Snapshot: child, Depth: node.Depth + 1})
		}
	}
	if len(tree) != len(items) {
		return nil, errors.New("invalid snapshot ancestry")
	}
	return tree, nil
}

func (s *Service) GetSnapshot(ctx context.Context, ref string) (sandbox.Snapshot, error) {
	if s.snaps == nil {
		return sandbox.Snapshot{}, sandbox.ErrUnsupported
	}
	return s.snaps.Get(ctx, ref)
}

func (s *Service) DeleteSnapshot(ctx context.Context, ref string) error {
	if s.snaps == nil {
		return sandbox.ErrUnsupported
	}
	return s.snaps.Delete(ctx, ref)
}

func (s *Service) CreateSnapshot(ctx context.Context, id sandbox.SandboxID, name string) (sandbox.Snapshot, error) {
	if s.snaps == nil || !s.caps.Snapshots {
		return sandbox.Snapshot{}, sandbox.ErrUnsupported
	}
	ctx, cancel := context.WithTimeout(ctx, 4*time.Minute)
	defer cancel()
	snap, _, err := s.snaps.Capture(ctx, id, name, nil)
	return snap, err
}

func (s *Service) RestoreSnapshot(ctx context.Context, ref string, opts sandbox.CreateOptions) (sandbox.Created, error) {
	if s.snaps == nil || !s.caps.Snapshots {
		return sandbox.Created{}, sandbox.ErrUnsupported
	}
	ctx, cancel := context.WithTimeout(ctx, 4*time.Minute)
	defer cancel()
	return s.snaps.Restore(ctx, ref, s.restore(ctx, false, opts))
}

func (s *Service) Clone(ctx context.Context, id sandbox.SandboxID, opts sandbox.CreateOptions) (sandbox.Created, error) {
	if s.snaps == nil || !s.caps.Snapshots {
		return sandbox.Created{}, sandbox.ErrUnsupported
	}
	ctx, cancel := context.WithTimeout(ctx, 4*time.Minute)
	defer cancel()
	_, created, err := s.snaps.Capture(ctx, id, "", s.restore(ctx, true, opts))
	return created, err
}

func (s *Service) restore(ctx context.Context, clone bool, opts sandbox.CreateOptions) snapshots.Restore {
	return func(snap sandbox.Snapshot, image sandbox.Image, base string) (sandbox.Created, error) {
		req := provisionRequest{pinned: &image, base: base}
		if !clone {
			opts.Image = "snapshot:" + string(snap.ID)
			req.parent = snap.ID
		} else {
			opts.Image = "clone:" + string(snap.SandboxID)
			req.clonedFrom = snap.SandboxID
			req.parent = snap.ParentSnapshotID
		}
		if opts.Resources.MemoryMB == 0 {
			opts.Resources.MemoryMB = snap.Resources.MemoryMB
		}
		if opts.Resources.CPUs == 0 {
			opts.Resources.CPUs = snap.Resources.CPUs
		}
		opts.Security = inheritSecurity(opts.Security, snap.Security)
		p, err := resolveSecurity(opts.Security, s.minimum, len(opts.Ports), s.caps.Security)
		if err != nil {
			return sandbox.Created{}, err
		}
		if !preservesSecurity(p, snap.Security) {
			return sandbox.Created{}, fmt.Errorf("%w: cannot weaken snapshot security", sandbox.ErrInvalidInput)
		}
		return s.provision(ctx, opts, req)
	}
}

func inheritSecurity(o sandbox.SecurityOptions, base sandbox.SecurityPolicy) sandbox.SecurityOptions {
	if o.Profile == "" {
		o.Profile = base.Profile
	}
	if o.Profile != "restricted" {
		if o.Network == "" {
			o.Network = base.Network
		}
		if o.ReadOnly == nil {
			o.ReadOnly = &base.ReadOnly
		}
		if o.DropAllCapabilities == nil {
			o.DropAllCapabilities = &base.DropAllCapabilities
		}
		if o.NoNewPrivileges == nil {
			o.NoNewPrivileges = &base.NoNewPrivileges
		}
	}
	if o.PIDs == nil && base.PIDs > 0 && (o.Profile != "restricted" || base.PIDs < restrictedPIDs) {
		o.PIDs = &base.PIDs
	}
	if o.StorageMiB == nil && base.StorageMiB > 0 && o.Profile != "restricted" && (o.ReadOnly == nil || !*o.ReadOnly) {
		o.StorageMiB = &base.StorageMiB
	}
	return o
}

func preservesSecurity(p, base sandbox.SecurityPolicy) bool {
	return base.Version == p.Version && (base.Profile == "compatible" || base.Profile == p.Profile) &&
		(base.Network == "default" || base.Network == p.Network) &&
		(!base.ReadOnly || p.ReadOnly) && (!base.NoNewPrivileges || p.NoNewPrivileges) &&
		(!base.DropAllCapabilities || p.DropAllCapabilities) &&
		(base.PIDs == 0 || p.PIDs > 0 && p.PIDs <= base.PIDs) &&
		(base.StorageMiB == 0 || p.ReadOnly || p.StorageMiB > 0 && p.StorageMiB <= base.StorageMiB)
}
