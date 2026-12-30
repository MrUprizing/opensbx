package service

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	"opensbx/internal/sandbox"
)

type testVolumes struct {
	data                 map[string]string
	createErr, removeErr error
	wrongCapacity        bool
}

func (d *testVolumes) CreateVolumeData(_ context.Context, v sandbox.VolumeRef, src *sandbox.VolumeRef) (int64, error) {
	d.data[v.ID] = v.Token
	if d.wrongCapacity {
		return 0, nil
	}
	if src != nil {
		return src.CapacityMiB, d.createErr
	}
	return v.SizeMiB, d.createErr
}
func (d *testVolumes) VerifyVolumeData(_ context.Context, v sandbox.VolumeRef) error {
	if d.data[v.ID] != v.Token {
		return sandbox.ErrVolumeNotFound
	}
	return nil
}
func (d *testVolumes) RemoveVolumeData(_ context.Context, v sandbox.VolumeRef) error {
	if d.removeErr != nil {
		return d.removeErr
	}
	delete(d.data, v.ID)
	return nil
}

func TestVolumeLifecycle(t *testing.T) {
	s, _ := warmFixture(t, false, false)
	ctx := t.Context()
	driver := &testVolumes{data: map[string]string{}}
	require.NoError(t, s.RecoverVolumes(ctx, nil))
	_, err := s.ListVolumes(ctx, "")
	require.ErrorIs(t, err, sandbox.ErrUnsupported)
	s.caps.Volumes = sandbox.VolumeCapabilities{Enabled: true, Versions: true}
	require.ErrorIs(t, s.RecoverVolumes(ctx, nil), sandbox.ErrUnsupported)
	require.NoError(t, s.RecoverVolumes(ctx, driver))
	_, err = s.CreateVolume(ctx, "", "/home", 0)
	require.ErrorIs(t, err, sandbox.ErrInvalidInput)
	_, err = s.CreateVolume(ctx, "", "cache", 128)
	require.ErrorIs(t, err, sandbox.ErrUnsupported)
	s.caps.Volumes.Quota = true
	v, err := s.CreateVolume(ctx, "", "cache", 128)
	require.NoError(t, err)
	require.EqualValues(t, 128, v.CapacityMiB)
	_, err = s.CreateVolume(ctx, "", "cache", 128)
	require.ErrorIs(t, err, sandbox.ErrConflict)
	opts := sandbox.CreateOptions{Image: warmRef, Name: "builder", Mounts: []sandbox.Mount{{Volume: v.Name, Destination: "/cache"}}}
	writer, err := s.Ensure(ctx, opts, false)
	require.NoError(t, err)
	info, err := s.Inspect(ctx, writer.ID)
	require.NoError(t, err)
	require.Equal(t, opts.Mounts, info.Mounts)
	opts.Mounts[0].Volume = v.ID
	reused, err := s.Ensure(ctx, opts, false)
	require.NoError(t, err)
	require.Equal(t, writer.ID, reused.ID)
	opts.Mounts = nil
	_, err = s.Ensure(ctx, opts, false)
	require.ErrorIs(t, err, sandbox.ErrConflict)
	require.ErrorIs(t, s.DeleteVolume(ctx, "", v.Name), sandbox.ErrConflict)
	_, err = s.CreateVolume(ctx, v.Name, "stable", 0)
	require.ErrorIs(t, err, sandbox.ErrConflict)
	s.Runtime = &ensureRuntime{Runtime: s.Runtime, state: "exited"}
	version, err := s.CreateVolume(ctx, v.Name, "stable", 0)
	require.NoError(t, err)
	require.Equal(t, v.ID, version.ParentID)
	list, err := s.ListVolumes(ctx, v.ID)
	require.NoError(t, err)
	require.Len(t, list, 1)
	require.Equal(t, version.ID, list[0].ID)
	volume, err := s.GetVolume(ctx, "", v.Name)
	require.NoError(t, err)
	require.Equal(t, []string{string(writer.ID)}, volume.Attachments)
	reader := sandbox.Mount{Volume: v.ID, Version: version.ID, ReadOnly: true, Destination: "/ro"}
	resolved, err := s.resolveMounts(ctx, []sandbox.Mount{reader}, sandbox.SecurityPolicy{ReadOnly: true}, provisionRequest{})
	require.NoError(t, err)
	require.Equal(t, version.ID, resolved[0].Ref.ID)
	_, err = s.resolveMounts(ctx, []sandbox.Mount{reader}, sandbox.SecurityPolicy{}, provisionRequest{workspace: &sandbox.Workspace{Destination: "/ro/project"}})
	require.ErrorIs(t, err, sandbox.ErrInvalidInput)
	require.NoError(t, s.DeleteVolume(ctx, v.ID, "stable"))
	require.NoError(t, s.repo.DeleteSandbox(string(writer.ID)))
	require.NoError(t, s.DeleteVolume(ctx, "", v.Name))
	require.Empty(t, driver.data)
}

func TestVolumeRecoveryKeepsPublishedData(t *testing.T) {
	s, _ := warmFixture(t, false, false)
	ctx := t.Context()
	driver := &testVolumes{data: map[string]string{}}
	s.caps.Volumes = sandbox.VolumeCapabilities{Enabled: true, Quota: true, Versions: true}
	require.NoError(t, s.RecoverVolumes(ctx, driver))
	v, err := s.CreateVolume(ctx, "", "saved", 0)
	require.NoError(t, err)
	driver.wrongCapacity = true
	_, err = s.CreateVolume(ctx, "", "wrong", 64)
	require.ErrorIs(t, err, sandbox.ErrUnsupported)
	require.Len(t, driver.data, 1)
	driver.wrongCapacity = false
	driver.createErr = errors.New("lost response")
	driver.removeErr = errors.New("busy")
	_, err = s.CreateVolume(ctx, v.Name, "interrupted", 0)
	require.ErrorIs(t, err, driver.createErr)
	require.ErrorIs(t, err, driver.removeErr)
	require.Len(t, driver.data, 2)
	require.ErrorIs(t, s.RecoverVolumes(ctx, driver), driver.removeErr)
	driver.removeErr = nil
	require.NoError(t, s.RecoverVolumes(ctx, driver))
	require.Len(t, driver.data, 1)
	_, err = s.GetVolume(ctx, "", v.ID)
	require.NoError(t, err)
	_, err = s.GetVolume(ctx, v.ID, "interrupted")
	require.ErrorIs(t, err, sandbox.ErrVolumeNotFound)
}
