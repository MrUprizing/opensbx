package service

import (
	"archive/tar"
	"context"
	"io"
	"testing"
	"time"

	"opensbx/internal/sandbox"

	"github.com/stretchr/testify/require"
)

type snapshotRuntime struct {
	sandbox.Runtime
	creates []sandbox.RunOptions
}

func (r *snapshotRuntime) Create(ctx context.Context, opts sandbox.RunOptions) (sandbox.Provisioned, error) {
	r.creates = append(r.creates, opts)
	return r.Runtime.Create(ctx, opts)
}

func (*snapshotRuntime) ExportRootFS(_ context.Context, _ sandbox.SandboxID, dst io.Writer) (sandbox.ResourceLimits, error) {
	tw := tar.NewWriter(dst)
	if err := tw.WriteHeader(&tar.Header{Name: "work/", Typeflag: tar.TypeDir, Mode: 0755}); err != nil {
		return sandbox.ResourceLimits{}, err
	}
	return sandbox.ResourceLimits{CPUs: 2, MemoryMB: 768}, tw.Close()
}

func TestSnapshotPolicyAdmissionAndOwnership(t *testing.T) {
	ctx := t.Context()
	s, engine := warmFixture(t, false, false)
	opts := sandbox.CreateOptions{Name: "project", Image: warmRef, SnapshotPolicy: sandbox.SnapshotPolicy{OnStop: true}}
	_, err := s.Create(ctx, opts)
	require.ErrorIs(t, err, sandbox.ErrUnsupported)
	s.caps.Snapshots = true
	require.NoError(t, s.OpenSnapshots(ctx, t.TempDir(), 10<<30))
	report, err := s.PruneSnapshots(ctx, true)
	require.NoError(t, err)
	require.True(t, report.DryRun)
	require.EqualValues(t, 10<<30, report.BudgetBytes)
	_, err = s.provision(ctx, opts, provisionRequest{ephemeral: true})
	require.ErrorIs(t, err, sandbox.ErrInvalidInput)
	for _, invalid := range []sandbox.SnapshotPolicy{{KeepLast: 1}, {OnStop: true, KeepLast: -1}, {OnStop: true, Expiration: time.Millisecond}} {
		_, err := s.Create(ctx, sandbox.CreateOptions{SnapshotPolicy: invalid})
		require.ErrorIs(t, err, sandbox.ErrInvalidInput)
	}
	require.Empty(t, engine.calls)
	created, err := s.Create(ctx, opts)
	require.NoError(t, err)
	row, err := s.repo.FindByID(string(created.ID))
	require.NoError(t, err)
	require.Equal(t, sandbox.SnapshotPolicy{OnStop: true, KeepLast: 3, Expiration: 168 * time.Hour}, row.SnapshotPolicy)
	opts.SnapshotPolicy.KeepLast = 1
	_, err = s.Ensure(ctx, opts, false)
	require.ErrorContains(t, err, "snapshot policy differs")
}

func TestSnapshotServiceUnavailableUntilOpenSucceeds(t *testing.T) {
	ctx := t.Context()
	s := &Service{}
	require.ErrorIs(t, s.OpenSnapshots(ctx, t.TempDir(), 10<<30), sandbox.ErrUnsupported)
	s, _, _, _, _, _, _ = openPreparedService(t, sandbox.Capabilities{Snapshots: true})
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	require.ErrorIs(t, s.OpenSnapshots(canceled, t.TempDir(), 10<<30), context.Canceled)
	_, err := s.PruneSnapshots(ctx, true)
	require.ErrorIs(t, err, sandbox.ErrUnsupported)
	_, err = s.ListSnapshots(ctx)
	require.ErrorIs(t, err, sandbox.ErrUnsupported)
	_, err = s.SnapshotTree(ctx)
	require.ErrorIs(t, err, sandbox.ErrUnsupported)
	_, err = s.GetSnapshot(ctx, "base")
	require.ErrorIs(t, err, sandbox.ErrUnsupported)
	require.ErrorIs(t, s.DeleteSnapshot(ctx, "base"), sandbox.ErrUnsupported)
	_, err = s.CreateSnapshot(ctx, "source", "base")
	require.ErrorIs(t, err, sandbox.ErrUnsupported)
	_, err = s.RestoreSnapshot(ctx, "base", sandbox.CreateOptions{})
	require.ErrorIs(t, err, sandbox.ErrUnsupported)
	_, err = s.Clone(ctx, "source", sandbox.CreateOptions{})
	require.ErrorIs(t, err, sandbox.ErrUnsupported)
}

func TestFirecrackerProvisioningLimitsAndCapabilities(t *testing.T) {
	ctx := t.Context()
	s, engine, cache, _, _, _, _ := openPreparedService(t, sandbox.Capabilities{Runtime: "firecracker", Pause: true, Snapshots: true})
	require.NoError(t, s.OpenSnapshots(ctx, t.TempDir(), 10<<30))
	caps, _ := s.DoctorCapabilities()
	require.True(t, caps.Pause && caps.Snapshots)
	require.False(t, caps.FractionalCPU)
	_, err := s.Create(ctx, sandbox.CreateOptions{Image: warmRef, Resources: sandbox.ResourceLimits{CPUs: 1.5}})
	require.ErrorIs(t, err, sandbox.ErrUnsupported)
	small := sandbox.ResourceLimits{MemoryMB: 127}
	_, err = s.Create(ctx, sandbox.CreateOptions{Image: warmRef, Resources: small})
	require.ErrorIs(t, err, sandbox.ErrInvalidInput)
	require.ErrorContains(t, err, "128 MiB")
	restore := s.restore(ctx, false, sandbox.CreateOptions{})
	_, err = restore(sandbox.Snapshot{Resources: small, Security: sandbox.SecurityPolicy{Version: 1, Profile: "compatible", Network: "default"}}, sandbox.Image{}, "")
	require.ErrorIs(t, err, sandbox.ErrInvalidInput)
	require.ErrorContains(t, err, "128 MiB")
	require.Zero(t, cache.materializations)
	require.Empty(t, engine.calls)
	created, err := s.Create(ctx, sandbox.CreateOptions{Image: warmRef, Resources: sandbox.ResourceLimits{CPUs: 1, MemoryMB: 128}})
	require.NoError(t, err)
	require.NoError(t, s.Pause(ctx, created.ID))
	require.NoError(t, s.Resume(ctx, created.ID))
}

func TestRestoreAndCloneUsePinnedContentAndSourcePolicy(t *testing.T) {
	s, _ := warmFixture(t, false, false)
	ctx := t.Context()
	s.caps.Snapshots = true
	r := &snapshotRuntime{Runtime: s.Runtime}
	s.Runtime = r
	require.NoError(t, s.OpenSnapshots(ctx, t.TempDir(), 10<<30))
	source, err := s.Create(ctx, sandbox.CreateOptions{Image: warmRef, Security: sandbox.SecurityOptions{Network: "none"}})
	require.NoError(t, err)
	owner, err := s.repo.FindByID(string(source.ID))
	require.NoError(t, err)
	require.NotEmpty(t, owner.ImageManifest)
	snap, err := s.CreateSnapshot(ctx, source.ID, "base")
	require.NoError(t, err)
	require.NoError(t, s.RemoveImage(ctx, warmRef, false))
	got, err := s.GetSnapshot(ctx, "base")
	require.NoError(t, err)
	require.Equal(t, snap, got)

	for _, opts := range []sandbox.CreateOptions{
		{Security: sandbox.SecurityOptions{Network: "default"}},
		{Ports: []sandbox.Port{{Number: 80, Protocol: "tcp"}}},
	} {
		_, err := s.RestoreSnapshot(ctx, "base", opts)
		require.ErrorIs(t, err, sandbox.ErrInvalidInput)
	}
	require.Len(t, r.creates, 1)
	restored, err := s.RestoreSnapshot(ctx, "base", sandbox.CreateOptions{Name: "restored", Tags: map[string]string{"from": "base"}})
	require.NoError(t, err)
	require.Equal(t, "restored", restored.Name)
	clone, err := s.Clone(ctx, restored.ID, sandbox.CreateOptions{Name: "copy", Resources: sandbox.ResourceLimits{CPUs: 3}})
	require.NoError(t, err)
	require.Equal(t, "copy", clone.Name)
	require.Empty(t, clone.Tags)
	require.Len(t, r.creates, 3)
	require.Equal(t, snap.Resources, r.creates[1].Resources)
	require.Equal(t, sandbox.ResourceLimits{CPUs: 3, MemoryMB: 768}, r.creates[2].Resources)
	for id, ref := range map[sandbox.SandboxID]string{
		restored.ID: "snapshot:" + string(snap.ID),
		clone.ID:    "clone:" + string(restored.ID),
	} {
		row, err := s.repo.FindByID(string(id))
		require.NoError(t, err)
		require.Equal(t, ref, row.ImageRef)
		require.Equal(t, snap.ID, row.ParentSnapshotID)
		if id == clone.ID {
			require.Equal(t, restored.ID, row.ClonedFrom)
		}
		require.Equal(t, owner.ImageManifest, row.BaseManifest)
		require.Equal(t, snap.Digest, row.ImageManifest)
		require.Equal(t, owner.Security, row.Security)
		require.False(t, row.Warm || row.Ephemeral)
	}
	list, err := s.ListSnapshots(ctx)
	require.NoError(t, err)
	require.Equal(t, []sandbox.Snapshot{snap}, list)
	require.NoError(t, s.DeleteSnapshot(ctx, string(snap.ID)))
	child, err := s.CreateSnapshot(ctx, clone.ID, "base")
	require.NoError(t, err)
	require.Equal(t, restored.ID, child.ClonedFrom)
	tree, err := s.SnapshotTree(ctx)
	require.NoError(t, err)
	require.Equal(t, []sandbox.SnapshotNode{{Snapshot: child, MissingParent: true}}, tree)
	require.Equal(t, snap.ID, child.ParentSnapshotID)
	require.NoError(t, s.DeleteSnapshot(ctx, string(child.ID)))
	_, err = s.GetSnapshot(ctx, "base")
	require.ErrorIs(t, err, sandbox.ErrSnapshotNotFound)
}

func TestSnapshotTreeKeepsSiblingOrderAndRejectsCycles(t *testing.T) {
	a := sandbox.Snapshot{ID: "a"}
	b := sandbox.Snapshot{ID: "b", ParentSnapshotID: "a"}
	c := sandbox.Snapshot{ID: "c", ParentSnapshotID: "a"}
	d := sandbox.Snapshot{ID: "d", ParentSnapshotID: "b"}
	items := []sandbox.Snapshot{d, c, b, a}
	tree, err := snapshotTree(items)
	require.NoError(t, err)
	require.Equal(t, []sandbox.SnapshotNode{{Snapshot: a}, {Snapshot: b, Depth: 1}, {Snapshot: d, Depth: 2}, {Snapshot: c, Depth: 1}}, tree)
	items[3].ParentSnapshotID = "d"
	_, err = snapshotTree(items)
	require.ErrorContains(t, err, "ancestry")
}

func TestSnapshotSecurityOverridesCannotRelaxSource(t *testing.T) {
	caps := sandbox.SecurityCapabilities{NetworkNone: true, DropAllCapabilities: true, NoNewPrivileges: true,
		PIDs: true, Storage: true, ReadOnly: true, BoundedTmp: true}
	base := sandbox.SecurityPolicy{Version: 1, Profile: "compatible", Network: "none", PIDs: 20,
		StorageMiB: 32, DropAllCapabilities: true, NoNewPrivileges: true}
	for _, opts := range []sandbox.SecurityOptions{
		{Network: "default"}, {PIDs: new(int64(21))}, {StorageMiB: new(int64(33))},
		{DropAllCapabilities: new(false)}, {NoNewPrivileges: new(false)},
	} {
		p, err := resolveSecurity(inheritSecurity(opts, base), "", 0, caps)
		require.NoError(t, err)
		require.False(t, preservesSecurity(p, base))
	}
	p, err := resolveSecurity(inheritSecurity(sandbox.SecurityOptions{}, base), "", 0, caps)
	require.NoError(t, err)
	require.Equal(t, base, p)
	p, err = resolveSecurity(inheritSecurity(sandbox.SecurityOptions{Profile: "restricted"}, base), "restricted", 0, caps)
	require.NoError(t, err)
	require.True(t, preservesSecurity(p, base))
	require.EqualValues(t, 20, p.PIDs)
	require.True(t, p.ReadOnly)
	_, err = resolveSecurity(inheritSecurity(sandbox.SecurityOptions{}, base), "restricted", 0, caps)
	require.ErrorIs(t, err, sandbox.ErrInvalidInput)
}
