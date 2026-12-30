package service

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	"opensbx/internal/database"
	"opensbx/internal/sandbox"
)

type testVolumes struct {
	data                 map[string]string
	createErr, removeErr error
	verifyErr            error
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
	if d.verifyErr != nil {
		return d.verifyErr
	}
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

func TestVolumeCreateErrorsRemainRecoverable(t *testing.T) {
	s, _ := warmFixture(t, false, false)
	ctx := t.Context()
	driver := &testVolumes{data: map[string]string{}}
	s.caps.Volumes = sandbox.VolumeCapabilities{Enabled: true, Quota: true, Versions: true}
	require.NoError(t, s.RecoverVolumes(ctx, driver))

	verifyErr := errors.New("volume verification unavailable")
	driver.verifyErr = verifyErr
	_, err := s.CreateVolume(ctx, "", "verify-failed", 0)
	require.ErrorIs(t, err, verifyErr)
	require.Empty(t, driver.data, "failed verification should compensate native storage")

	driver.verifyErr = nil
	v, err := s.CreateVolume(ctx, "", "published", 0)
	require.NoError(t, err)
	stored, err := s.repo.FindVolume(s.caps.Runtime, "", v.ID)
	require.NoError(t, err)
	require.NoError(t, s.repo.UnpublishVolume(stored))

	// A stale identity must not remove a differently-tokened native object.
	stale := stored
	stale.Token = "00000000000000000000000000000000"
	require.NoError(t, s.repo.ForgetVolume(stale))
	_, err = s.GetVolume(ctx, "", v.ID)
	require.ErrorIs(t, err, sandbox.ErrVolumeNotFound)
	require.Contains(t, driver.data, v.ID, "the original native data is not deleted by stale metadata")
	require.NoError(t, s.RecoverVolumes(ctx, driver))
	require.Empty(t, driver.data, "stale cleanup must leave the real intent recoverable")
}

func TestVolumeMountResolutionBeforeProvisioning(t *testing.T) {
	s, engine := warmFixture(t, false, false)
	ctx := t.Context()
	d := &testVolumes{data: map[string]string{}}
	s.caps.Volumes = sandbox.VolumeCapabilities{Enabled: true, Versions: true}
	require.NoError(t, s.RecoverVolumes(ctx, d))
	mounts := []sandbox.Mount{{Volume: "cache", Destination: "/z"}, {Volume: "data", Destination: "/a"}}
	opts := sandbox.CreateOptions{Image: warmRef, Mounts: mounts}
	_, err := s.Create(ctx, opts)
	require.ErrorIs(t, err, sandbox.ErrVolumeNotFound)
	_, err = s.resolveMounts(ctx, mounts, sandbox.SecurityPolicy{}, provisionRequest{reserve: true})
	require.ErrorIs(t, err, sandbox.ErrUnsupported)
	_, err = s.resolveMounts(ctx, mounts, sandbox.SecurityPolicy{ReadOnly: true}, provisionRequest{})
	require.ErrorIs(t, err, sandbox.ErrInvalidInput)
	for _, m := range mounts {
		_, err = s.CreateVolume(ctx, "", m.Volume, 0)
		require.NoError(t, err)
	}
	_, err = s.resolveMounts(ctx, mounts, sandbox.SecurityPolicy{StorageMiB: 128}, provisionRequest{})
	require.ErrorIs(t, err, sandbox.ErrInvalidInput)
	d.verifyErr = errors.New("storage unavailable")
	_, err = s.Create(ctx, opts)
	require.ErrorIs(t, err, d.verifyErr)
	_, err = s.GetVolume(ctx, "", "cache")
	require.ErrorIs(t, err, d.verifyErr)
	d.verifyErr = nil
	opts.Name = "worker"
	created, err := s.Ensure(ctx, opts, false)
	require.NoError(t, err)
	opts.Mounts = []sandbox.Mount{mounts[1], mounts[0]}
	reused, err := s.Ensure(ctx, opts, false)
	require.NoError(t, err)
	require.Equal(t, created.ID, reused.ID)
	engine.inspectErr = errors.New("writer unavailable")
	_, err = s.CreateVolume(ctx, "data", "stable", 0)
	require.ErrorIs(t, err, engine.inspectErr)
	require.Len(t, d.data, 2)
}

func TestVolumePublicationFailureAndMissingMetadata(t *testing.T) {
	s, _, _, repo, _, _, path := openPersistentService(t, sandbox.Capabilities{Runtime: "fake", Volumes: sandbox.VolumeCapabilities{Enabled: true, Versions: true}})
	admin := database.New(path)
	cleanupServiceTestDB(t, admin)
	ctx := t.Context()
	d := &testVolumes{data: map[string]string{}}
	require.NoError(t, s.RecoverVolumes(ctx, d))
	_, err := s.CreateVolume(ctx, "missing", "version", 0)
	require.ErrorIs(t, err, sandbox.ErrVolumeNotFound)
	require.ErrorIs(t, s.DeleteVolume(ctx, "missing", "version"), sandbox.ErrVolumeNotFound)
	require.NoError(t, admin.Exec(`CREATE TRIGGER fail_publish BEFORE UPDATE ON volumes BEGIN SELECT RAISE(ABORT,'publish failed'); END`).Error)
	_, err = s.CreateVolume(ctx, "", "cache", 0)
	require.ErrorContains(t, err, "publish failed")
	require.Len(t, d.data, 1)
	require.NoError(t, s.RecoverVolumes(ctx, d))
	require.Empty(t, d.data)
	require.NoError(t, admin.Exec("DROP TRIGGER fail_publish").Error)
	v, err := s.CreateVolume(ctx, "", "cache", 0)
	require.NoError(t, err)
	stored, err := repo.FindVolume("fake", "", v.ID)
	require.NoError(t, err)
	opts := sandbox.CreateOptions{Image: warmRef, Name: "fixture", Mounts: []sandbox.Mount{{Volume: v.Name, Destination: "/cache"}}}
	created, err := s.Ensure(ctx, opts, false)
	require.NoError(t, err)
	require.NoError(t, admin.Exec("DROP TABLE volume_attachments").Error)
	_, err = s.Ensure(ctx, opts, false)
	require.ErrorContains(t, err, "volume_attachments")
	_, err = s.Inspect(ctx, created.ID)
	require.ErrorContains(t, err, "volume_attachments")
	_, err = s.ListVolumes(ctx, "")
	require.ErrorContains(t, err, "volume_attachments")
	require.ErrorContains(t, s.checkWriterStopped(ctx, stored), "volume_attachments")
	require.ErrorContains(t, s.DeleteVolume(ctx, "", "cache"), "volume_attachments")
	require.Len(t, d.data, 1)
	require.NoError(t, admin.Exec("DROP TABLE volumes").Error)
	_, err = s.ListVolumes(ctx, "")
	require.ErrorContains(t, err, "volumes")
	require.ErrorContains(t, s.RecoverVolumes(ctx, d), "volumes")
	require.Len(t, d.data, 1)
}

func TestVolumeRecoveryRejectsMalformedIntent(t *testing.T) {
	s, _ := warmFixture(t, false, false)
	s.caps.Volumes.Enabled = true
	require.NoError(t, s.repo.ReserveVolume(&database.Volume{Runtime: s.caps.Runtime, ID: "invalid", Name: "cache"}))
	d := &testVolumes{data: map[string]string{"invalid": "preserve"}}
	require.ErrorContains(t, s.RecoverVolumes(t.Context(), d), "invalid stored volume identity")
	require.Contains(t, d.data, "invalid")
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
