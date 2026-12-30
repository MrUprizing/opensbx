package firecracker

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
	"opensbx/internal/database"
	"opensbx/internal/firecracker/host"
	"opensbx/internal/sandbox"
)

// Only the integration suite requires a real ext4 formatter and KVM.
func volumeFixture(t *testing.T, c *Client, size int64) database.Volume {
	t.Helper()
	bin := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(bin, "mke2fs"), []byte(`#!/bin/sh
for disk do :; done
printf '\123\357' | /bin/dd of="$disk" bs=1 seek=1080 conv=notrunc
`), 0700))
	t.Setenv("PATH", bin)
	v := database.Volume{ID: "vol-" + randomID(), Token: randomID(), Runtime: kind, Name: "cache", SizeMiB: size}
	require.NoError(t, c.repo.ReserveVolume(&v))
	var err error
	v.CapacityMiB, err = c.CreateVolumeData(t.Context(), v.Ref(), nil)
	require.NoError(t, err)
	require.NoError(t, c.repo.PublishVolume(v))
	return v
}

func TestVolumeDataAuthenticatesOwnerAndRejectsReplacement(t *testing.T) {
	c, _ := testClient(t)
	ctx := t.Context()
	caps, err := c.Capabilities(ctx)
	require.NoError(t, err)
	require.Equal(t, sandbox.VolumeCapabilities{Enabled: true, Quota: true, Versions: true}, caps.Volumes)
	ref := volumeFixture(t, c, 0).Ref()
	require.EqualValues(t, 1024, ref.CapacityMiB)
	require.NoError(t, c.VerifyVolumeData(ctx, ref))
	path := c.volumePath(ref)
	foreign := ref
	foreign.Token = randomID()
	require.Error(t, c.VerifyVolumeData(ctx, foreign))
	require.Error(t, c.RemoveVolumeData(ctx, foreign))
	_, err = c.CreateVolumeData(ctx, foreign, nil)
	require.ErrorIs(t, err, os.ErrExist)
	require.NoError(t, c.VerifyVolumeData(ctx, ref))
	require.NoError(t, os.Link(path, path+".link"))
	require.Error(t, c.RemoveVolumeData(ctx, ref))
	require.NoError(t, os.Remove(path+".link"))
	require.NoError(t, os.Rename(path, path+".original"))
	require.NoError(t, os.Symlink(path+".original", path))
	require.Error(t, c.RemoveVolumeData(ctx, ref))
	require.NoError(t, os.Remove(path))
	require.NoError(t, os.Rename(path+".original", path))
	require.NoError(t, os.Truncate(path, 4096))
	require.Error(t, c.VerifyVolumeData(ctx, ref))
	ref.CapacityMiB = 0 // rollback before the service published the capacity
	require.NoError(t, c.RemoveVolumeData(ctx, ref))
	require.NoFileExists(t, path)
	require.NoError(t, os.WriteFile(c.volumeStage(ref), nil, 0600))
	require.Error(t, c.RemoveVolumeData(ctx, ref))
	require.FileExists(t, c.volumeStage(ref))
	require.NoError(t, unix.Setxattr(c.volumeStage(ref), volumeOwner, []byte(volumeProof(ref)), unix.XATTR_CREATE))
	require.NoError(t, c.RemoveVolumeData(ctx, ref))
	require.NoFileExists(t, c.volumeStage(ref))
	require.NoError(t, c.RemoveVolumeData(ctx, ref))
	ref.SizeMiB = host.MaxVolumeMiB + 1
	_, err = c.CreateVolumeData(ctx, ref, nil)
	require.ErrorIs(t, err, sandbox.ErrInvalidInput)
	ref.ID = "../../other"
	_, err = c.CreateVolumeData(ctx, ref, nil)
	require.ErrorIs(t, err, sandbox.ErrInvalidInput)
	require.ErrorIs(t, c.RemoveVolumeData(ctx, ref), sandbox.ErrInvalidInput)
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	_, err = c.CreateVolumeData(canceled, ref, nil)
	require.ErrorIs(t, err, context.Canceled)
	require.ErrorIs(t, c.VerifyVolumeData(canceled, ref), context.Canceled)
	require.ErrorIs(t, c.RemoveVolumeData(canceled, ref), context.Canceled)
}

func TestVolumeDirectoryAndCorruptDiskAreRejectedSafely(t *testing.T) {
	c, _ := testClient(t)
	ctx := t.Context()
	volume := volumeFixture(t, c, 1)
	ref := volume.Ref()

	require.NoError(t, os.Chmod(c.volumeDir(), 0755))
	require.ErrorContains(t, c.VerifyVolumeData(ctx, ref), "unsafe Firecracker volume directory")
	require.NoError(t, os.Chmod(c.volumeDir(), 0700))

	file, err := os.OpenFile(c.volumePath(ref), os.O_WRONLY, 0)
	require.NoError(t, err)
	_, err = file.WriteAt([]byte{0, 0}, 1024+56)
	require.NoError(t, err)
	require.NoError(t, file.Close())
	require.ErrorContains(t, c.VerifyVolumeData(ctx, ref), "invalid Firecracker ext4 volume")
	// Removal authenticates ownership independently from guest-controlled ext4.
	require.NoError(t, c.RemoveVolumeData(ctx, ref))
	require.NoFileExists(t, c.volumePath(ref))
}

func TestCreateVolumeDataRemovesStageAfterFormatterFailure(t *testing.T) {
	c, _ := testClient(t)
	bin := t.TempDir()
	formatter := filepath.Join(bin, "mke2fs")
	require.NoError(t, os.WriteFile(formatter, []byte("#!/bin/sh\nexit 19\n"), 0700))
	t.Setenv("PATH", bin)
	ref := sandbox.VolumeRef{ID: "vol-" + randomID(), Token: randomID(), SizeMiB: 1}

	_, err := c.CreateVolumeData(t.Context(), ref, nil)
	require.ErrorContains(t, err, "format Firecracker volume")
	require.NoFileExists(t, c.volumePath(ref))
	require.NoFileExists(t, c.volumeStage(ref))
}

func TestVolumeAttachmentRecoveryAndIndependentReaders(t *testing.T) {
	c, machine := testClient(t)
	ctx := t.Context()
	parent := volumeFixture(t, c, 8)
	ref := parent.Ref()
	require.EqualValues(t, 8, ref.CapacityMiB)
	request := testRequest()
	request.Mounts = []sandbox.ResolvedMount{{Mount: sandbox.Mount{Volume: parent.Name, Destination: "/root/.npm"}, Ref: ref}}
	writer := createTestSandbox(t, c, request)
	path := c.volumePath(ref)
	write := func(value string) {
		f, err := os.OpenFile(path, os.O_WRONLY, 0)
		require.NoError(t, err)
		defer f.Close()
		_, err = f.WriteAt([]byte(value), 4096)
		require.NoError(t, err)
	}
	write("old")
	require.NoError(t, os.Chmod(path, 0660)) // simulate the VMM ACL mask
	_, err := c.CreateVolumeData(ctx, sandbox.VolumeRef{ID: "vol-" + randomID(), Token: randomID()}, &ref)
	require.ErrorIs(t, err, sandbox.ErrConflict)
	require.NoError(t, c.Stop(ctx, writer.ID))
	info, err := os.Stat(path)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0600), info.Mode().Perm())
	version := database.Volume{ID: "vol-" + randomID(), Token: randomID(), Runtime: kind, ParentID: parent.ID, Name: "v1"}
	require.NoError(t, c.repo.ReserveVolume(&version))
	version.CapacityMiB, err = c.CreateVolumeData(ctx, version.Ref(), &ref)
	require.NoError(t, err)
	require.Equal(t, ref.CapacityMiB, version.CapacityMiB)
	require.NoError(t, c.repo.PublishVolume(version))
	_, err = c.Start(ctx, writer.ID)
	require.NoError(t, err)
	write("new")
	require.NoError(t, c.Remove(ctx, writer.ID))
	require.NoError(t, c.VerifyVolumeData(ctx, ref))

	mount := sandbox.ResolvedMount{Mount: sandbox.Mount{Volume: parent.Name, Version: version.Name, Destination: "/opt/data", ReadOnly: true}, Ref: version.Ref()}
	reader := func() string {
		r := testRequest()
		r.Mounts = []sandbox.ResolvedMount{mount}
		return createTestSandbox(t, c, r).ID
	}
	first, second := reader(), reader()
	_, err = c.Restart(ctx, first)
	require.NoError(t, err)
	paths := []string{c.volumePath(version.Ref()), c.readerDisk(first, version.Ref()), c.readerDisk(second, version.Ref())}
	var files []os.FileInfo
	for _, p := range paths {
		f, err := os.Open(p)
		require.NoError(t, err)
		var buf [3]byte
		_, err = f.ReadAt(buf[:], 4096)
		require.NoError(t, err)
		require.Equal(t, "old", string(buf[:]))
		stat, err := f.Stat()
		require.NoError(t, err)
		require.NoError(t, f.Close())
		for _, prev := range files {
			require.False(t, os.SameFile(prev, stat))
		}
		files = append(files, stat)
	}
	require.Equal(t, os.FileMode(0400), files[0].Mode().Perm())
	require.NoError(t, c.Stop(ctx, first))
	require.NoFileExists(t, paths[1])
	require.FileExists(t, paths[2])
	require.NoError(t, c.Remove(ctx, first))
	require.NoError(t, c.Remove(ctx, second))
	request = testRequest()
	request.Security.ReadOnly = true
	request.Mounts = []sandbox.ResolvedMount{mount}
	c.prepareReadOnly = func(_ context.Context, disk string, targets []sandbox.Mount) error {
		require.Equal(t, []sandbox.Mount{mount.Mount}, targets)
		require.Equal(t, "rootfs.ext4", filepath.Base(disk))
		return os.ErrPermission
	}
	_, err = c.Create(ctx, request)
	require.ErrorIs(t, err, os.ErrPermission)
	require.Empty(t, machine.tokens)
	users, err := c.repo.VolumeUsers(version.ID, false)
	require.NoError(t, err)
	require.Empty(t, users)

	machine.bootError = errors.New("guest initialization failed")
	request = testRequest()
	request.Mounts = []sandbox.ResolvedMount{mount}
	_, err = c.Create(ctx, request)
	require.ErrorIs(t, err, machine.bootError)
	users, err = c.repo.VolumeUsers(version.ID, false)
	require.NoError(t, err)
	require.Empty(t, users)
	require.NoError(t, c.VerifyVolumeData(ctx, version.Ref()))
	require.NoError(t, c.RemoveVolumeData(ctx, version.Ref()))
	require.NoError(t, c.VerifyVolumeData(ctx, ref))
}

func TestAttachVolumeRejectsUnexpectedAccessModeAndExistingReader(t *testing.T) {
	c, _ := testClient(t)
	ctx := t.Context()
	volume := volumeFixture(t, c, 1)
	ref := volume.Ref()
	mount := sandbox.ResolvedMount{
		Mount: sandbox.Mount{Volume: volume.Name, Destination: "/cache"},
		Ref:   ref,
	}

	// A writable attachment requires the detached, owner-only mode.
	require.NoError(t, os.Chmod(c.volumePath(ref), 0660))
	_, err := c.attachVolume(ctx, randomID(), mount)
	require.ErrorContains(t, err, "unexpected Firecracker volume access mode")
	require.NoError(t, os.Chmod(c.volumePath(ref), 0600))

	mount.ReadOnly = true
	require.NoError(t, os.Chmod(c.volumePath(ref), 0400))
	id := randomID()
	require.NoError(t, os.MkdirAll(c.path(id), 0700))
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	_, err = c.attachVolume(canceled, id, mount)
	require.ErrorIs(t, err, context.Canceled)
	require.NoError(t, c.revokeVolume(id, mount))
	require.NoError(t, os.Remove(c.readerDisk(id, ref)))
	require.NoError(t, c.VerifyVolumeData(ctx, ref))
	require.NoError(t, os.WriteFile(c.readerDisk(id, ref), []byte("already exists"), 0600))
	_, err = c.attachVolume(ctx, id, mount)
	require.ErrorIs(t, err, os.ErrExist)
	require.FileExists(t, c.readerDisk(id, ref))
}

func TestCreateVolumeVersionRequiresDetachedValidSource(t *testing.T) {
	c, _ := testClient(t)
	ctx := t.Context()
	source := volumeFixture(t, c, 2)
	src := source.Ref()
	dst := sandbox.VolumeRef{ID: src.ID, Token: randomID()}
	_, err := c.CreateVolumeData(ctx, dst, &src)
	require.ErrorIs(t, err, sandbox.ErrInvalidInput, "a version cannot share its source ID")

	dst.ID = "vol-" + randomID()
	dst.SizeMiB = 3
	_, err = c.CreateVolumeData(ctx, dst, &src)
	require.ErrorIs(t, err, sandbox.ErrInvalidInput, "a version cannot change source capacity")

	require.NoError(t, os.Chmod(c.volumePath(source.Ref()), 0660))
	dst.SizeMiB = 0
	_, err = c.CreateVolumeData(ctx, dst, &src)
	require.ErrorIs(t, err, sandbox.ErrConflict, "an attached source cannot be copied")
	require.NoError(t, os.Remove(c.volumePath(src)))
	_, err = c.CreateVolumeData(ctx, dst, &src)
	require.ErrorIs(t, err, os.ErrNotExist)
	require.NoFileExists(t, c.volumeStage(dst))
	require.NoFileExists(t, c.volumePath(dst))
}

func TestVolumeLaunchRechecksIntentAndIdentity(t *testing.T) {
	c, machine := testClient(t)
	ctx := t.Context()
	v := volumeFixture(t, c, 2)
	req := testRequest()
	req.Mounts = []sandbox.ResolvedMount{{
		Mount: sandbox.Mount{Volume: v.Name, Destination: "/cache"}, Ref: v.Ref(),
	}}
	req.Warm = true
	_, err := c.Create(ctx, req)
	require.ErrorIs(t, err, sandbox.ErrInvalidInput)
	req.Warm = false
	req.Mounts[0].Destination = "/proc"
	_, err = c.Create(ctx, req)
	require.ErrorIs(t, err, sandbox.ErrInvalidInput)
	req.Mounts[0].Destination = "/cache"
	id := createTestSandbox(t, c, req).ID
	owner := machine.tokens[id]
	machine.tokens[id] = randomID()
	require.ErrorContains(t, c.RenewExpiration(ctx, id, 60), "foreign VMM")
	machine.tokens[id] = owner
	_, err = machine.db.Exec(`CREATE TRIGGER reject_renewal BEFORE UPDATE ON sandboxes BEGIN SELECT RAISE(ABORT, 'renewal failed'); END`)
	require.NoError(t, err)
	require.ErrorContains(t, c.RenewExpiration(ctx, id, 60), "renewal failed")
	_, err = machine.db.Exec("DROP TRIGGER reject_renewal")
	require.NoError(t, err)
	users, err := c.repo.VolumeUsers(v.ID, false)
	require.NoError(t, err)
	require.Equal(t, []string{req.PublicID}, users)
	require.NoError(t, c.Stop(ctx, id))
	_, err = machine.db.Exec("UPDATE volume_attachments SET destination='/changed'")
	require.NoError(t, err)
	_, err = c.Start(ctx, id)
	require.ErrorContains(t, err, "volume attachments")
	require.Equal(t, 1, machine.starts)
	require.NoError(t, c.Recover(ctx))
	_, err = machine.db.Exec("UPDATE volume_attachments SET destination='/cache'")
	require.NoError(t, err)
	require.NoError(t, os.Remove(c.volumePath(v.Ref())))
	_, err = c.Start(ctx, id)
	require.ErrorIs(t, err, os.ErrNotExist)
	require.Equal(t, 1, machine.starts)
	require.NoError(t, c.Recover(ctx))
	require.NoError(t, c.Remove(ctx, id))
}

func TestUnreadableAttachmentsBlockLaunchAndRecovery(t *testing.T) {
	c, machine := testClient(t)
	ctx := t.Context()
	v := volumeFixture(t, c, 1)
	req := testRequest()
	req.Mounts = []sandbox.ResolvedMount{{
		Mount: sandbox.Mount{Volume: v.Name, Destination: "/cache"}, Ref: v.Ref(),
	}}
	id := createTestSandbox(t, c, req).ID
	op, err := c.repo.BeginOperation(kind, id, "stop", nil)
	require.NoError(t, err)
	_, err = machine.db.Exec("UPDATE volumes SET ready = 0")
	require.NoError(t, err)
	require.ErrorContains(t, c.launch(ctx, req.PublicID, &instance{}, nil, true), "inconsistent volume attachment")
	require.Equal(t, 1, machine.starts)
	require.ErrorContains(t, c.reconcile(ctx, *op), "inconsistent volume attachment")
	require.Contains(t, machine.tokens, id)
	_, err = machine.db.Exec("UPDATE volumes SET ready = 1")
	require.NoError(t, err)
	require.NoError(t, c.Recover(ctx))
	require.Empty(t, machine.tokens)
	require.NoError(t, c.Remove(ctx, id))
}

func TestClosedVolumeDescriptorsCannotBeVerifiedOrRevoked(t *testing.T) {
	disk, err := os.CreateTemp(t.TempDir(), "volume")
	require.NoError(t, err)
	require.NoError(t, disk.Close())
	require.ErrorIs(t, checkExt4(disk, 1), os.ErrClosed)
	require.ErrorIs(t, revokeFileAccess(disk), unix.EBADF)
}

func TestVolumePreparationFailureNeverPublishesDirtyCopies(t *testing.T) {
	c, machine := testClient(t)
	ctx := t.Context()
	v := volumeFixture(t, c, 2)
	src := v.Ref()
	f, err := os.OpenFile(c.volumePath(src), os.O_WRONLY, 0)
	require.NoError(t, err)
	_, err = f.WriteAt([]byte{4}, 1024+96)
	require.NoError(t, err)
	require.NoError(t, f.Close())
	version := database.Volume{ID: "vol-" + randomID(), Token: randomID(), Runtime: kind, ParentID: v.ID, Name: "stable"}
	rejected := errors.New("converter unavailable")
	c.prepareReadOnly = func(_ context.Context, disk string, mounts []sandbox.Mount) error {
		require.Equal(t, c.volumeStage(version.Ref()), disk)
		require.Empty(t, mounts)
		return rejected
	}
	_, err = c.CreateVolumeData(ctx, version.Ref(), &src)
	require.ErrorIs(t, err, rejected)
	require.NoFileExists(t, c.volumeStage(version.Ref()))
	require.NoFileExists(t, c.volumePath(version.Ref()))
	require.NoError(t, c.VerifyVolumeData(ctx, src))
	ctx, cancel := context.WithCancel(ctx)
	c.prepareReadOnly = func(context.Context, string, []sandbox.Mount) error { cancel(); return nil }
	_, err = c.CreateVolumeData(ctx, version.Ref(), &src)
	require.ErrorIs(t, err, context.Canceled)
	require.NoFileExists(t, c.volumePath(version.Ref()))
	require.Empty(t, machine.tokens)
}

func TestVolumeStorageFailuresPreserveExistingFiles(t *testing.T) {
	c, _ := testClient(t)
	ctx := t.Context()
	ref := sandbox.VolumeRef{ID: "vol-" + randomID(), Token: randomID(), SizeMiB: 1}
	require.NoError(t, c.RemoveVolumeData(ctx, ref))
	require.NoError(t, os.WriteFile(c.volumeDir(), nil, 0600))
	_, err := c.CreateVolumeData(ctx, ref, nil)
	require.Error(t, err)
	require.NoError(t, os.Remove(c.volumeDir()))
	require.NoError(t, os.Mkdir(c.volumeDir(), 0755))
	require.NoError(t, os.Chmod(c.volumeDir(), 0755))
	_, err = c.CreateVolumeData(ctx, ref, nil)
	require.ErrorContains(t, err, "unsafe")
	require.NoError(t, os.Chmod(c.volumeDir(), 0700))
	require.NoError(t, os.WriteFile(c.volumeStage(ref), []byte("existing"), 0600))
	_, err = c.CreateVolumeData(ctx, ref, nil)
	require.ErrorIs(t, err, os.ErrExist)
	require.FileExists(t, c.volumeStage(ref))
	require.NoError(t, os.Remove(c.volumeStage(ref)))
	bin := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(bin, "mke2fs"), []byte("#!/bin/sh\nexit 0\n"), 0700))
	t.Setenv("PATH", bin)
	_, err = c.CreateVolumeData(ctx, ref, nil)
	require.ErrorContains(t, err, "invalid Firecracker ext4")
	require.NoFileExists(t, c.volumeStage(ref))
	require.NoFileExists(t, c.volumePath(ref))
}
