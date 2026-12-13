package main

import (
	"os"
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
	"opensbx/internal/firecracker/probe"
)

func TestConverterOnlyOpensDeclaredFiles(t *testing.T) {
	if _, err := probe.LandlockABI(); err != nil {
		t.Skip(err)
	}
	dir := t.TempDir()
	input, output, other := dir+"/input", dir+"/output", dir+"/sibling"
	for _, path := range []string{input, output, other} {
		require.NoError(t, os.WriteFile(path, []byte("data"), 0600))
	}
	// The subtest owns a dedicated thread; discard it with its restrictions.
	t.Run("confined", func(t *testing.T) {
		runtime.LockOSThread()
		require.NoError(t, confineConverter(map[string]uint64{
			input:  unix.LANDLOCK_ACCESS_FS_READ_FILE,
			output: unix.LANDLOCK_ACCESS_FS_READ_FILE | unix.LANDLOCK_ACCESS_FS_WRITE_FILE,
		}))
		_, err := os.ReadFile(input)
		require.NoError(t, err)
		f, err := os.OpenFile(output, os.O_RDWR, 0)
		require.NoError(t, err)
		_, err = f.WriteString("done")
		require.NoError(t, err)
		require.NoError(t, f.Close())
		_, err = os.ReadFile(other)
		require.ErrorIs(t, err, os.ErrPermission)
		require.ErrorIs(t, os.Truncate(other, 0), os.ErrPermission)
		require.ErrorIs(t, os.WriteFile(input, nil, 0600), os.ErrPermission)
		require.ErrorIs(t, os.WriteFile(dir+"/new", nil, 0600), os.ErrPermission)
		for _, socket := range [][2]int{
			{unix.AF_INET, unix.SOCK_STREAM},
			{unix.AF_INET, unix.SOCK_DGRAM},
			{unix.AF_INET6, unix.SOCK_DGRAM},
			{unix.AF_UNIX, unix.SOCK_STREAM},
		} {
			fd, err := unix.Socket(socket[0], socket[1], 0)
			if err == nil {
				unix.Close(fd)
			}
			require.ErrorIs(t, err, unix.EPERM)
		}
	})
}

func TestMissingJailRequiresProofOfCleanup(t *testing.T) {
	dir := t.TempDir()
	uid, cg, ns := dir+"/uid", dir+"/cg", dir+"/net"
	check := func() error { return confirmAbsent("owned", uid, cg, ns) }
	require.NoError(t, check())
	for _, path := range []string{cg, ns} {
		require.NoError(t, os.Mkdir(path, 0700))
		require.Error(t, check())
		require.DirExists(t, path)
		require.NoError(t, os.Remove(path))
	}
	require.NoError(t, os.Symlink("owned", uid))
	require.Error(t, check())
	require.NoError(t, os.Remove(uid))
	require.NoError(t, os.Symlink("another-jail", uid))
	require.NoError(t, check())
	target, err := os.Readlink(uid)
	require.NoError(t, err)
	require.Equal(t, "another-jail", target)
}
