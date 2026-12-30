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
	machine.bootError = errors.New("guest initialization failed")
	request = testRequest()
	request.Mounts = []sandbox.ResolvedMount{mount}
	_, err = c.Create(ctx, request)
	require.ErrorIs(t, err, machine.bootError)
	users, err := c.repo.VolumeUsers(version.ID, false)
	require.NoError(t, err)
	require.Empty(t, users)
	require.NoError(t, c.VerifyVolumeData(ctx, version.Ref()))
	require.NoError(t, c.RemoveVolumeData(ctx, version.Ref()))
	require.NoError(t, c.VerifyVolumeData(ctx, ref))
}
