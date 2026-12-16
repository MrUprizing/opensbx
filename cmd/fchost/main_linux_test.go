package main

import (
	"context"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
	"opensbx/internal/firecracker/host"
	"opensbx/internal/firecracker/probe"
)

func TestHostRejectsExtraArgumentsBeforePrivilegedSetup(t *testing.T) {
	if os.Args[0] == "opensbx-fchost" {
		main()
		return
	}
	cmd := exec.CommandContext(t.Context(), "/proc/self/exe", "-test.run=^TestHostRejectsExtraArgumentsBeforePrivilegedSetup$", "--", "launch", "extra")
	cmd.Args[0] = "opensbx-fchost"
	out, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	require.ErrorAs(t, err, &exit)
	require.Equal(t, 1, exit.ExitCode())
	require.Equal(t, "expected privileged launcher operation\n", string(out))
}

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

func TestPublishWaitsForOwnedSocketAndRejectsUnexpectedObjects(t *testing.T) {
	dir := t.TempDir()
	path := dir + "/socket"
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		done := make(chan error, 1)
		go func() { done <- publish(ctx, path, os.Geteuid(), os.Geteuid()) }()
		synctest.Wait()
		require.Empty(t, done)
		listener, err := unix.Socket(unix.AF_UNIX, unix.SOCK_STREAM, 0)
		require.NoError(t, err)
		defer unix.Close(listener)
		require.NoError(t, unix.Bind(listener, &unix.SockaddrUnix{Name: path}))
		require.NoError(t, unix.Listen(listener, 1))
		require.NoError(t, <-done)
	})

	require.NoError(t, os.Remove(path))
	require.NoError(t, os.WriteFile(path, nil, 0600))
	require.ErrorContains(t, publish(context.Background(), path, os.Geteuid(), os.Geteuid()), "unexpected VMM socket")
	require.ErrorIs(t, publish(t.Context(), path+"/socket", 0, 0), unix.ENOTDIR)
}

func TestPublishReturnsContextErrorWhenSocketDoesNotAppear(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := publish(ctx, t.TempDir()+"/missing", 0, 0)
	require.ErrorIs(t, err, context.Canceled)
	require.ErrorContains(t, err, "waiting for")
}

func TestInstallAssetLinksOrCopiesAndPropagatesErrors(t *testing.T) {
	dir := t.TempDir()
	src := dir + "/source"
	dst := dir + "/linked"
	require.NoError(t, os.WriteFile(src, []byte("asset"), 0600))
	require.NoError(t, installAsset(src, dst))
	require.True(t, os.SameFile(statFile(t, src), statFile(t, dst)))
	require.Error(t, installAsset(src, dst))
	require.Error(t, installAsset(dir+"/absent", dir+"/other"))

	require.ErrorIs(t, copyAsset(dir+"/absent", dst), os.ErrNotExist)
	require.ErrorIs(t, copyAsset(src, dst), os.ErrExist)
	require.Equal(t, "asset", mustReadFile(t, dst))
	// procfs cannot be hard-linked into a temporary directory.
	copied := dir + "/copied"
	require.NoError(t, installAsset("/proc/self/cmdline", copied))
	require.Equal(t, mustReadFile(t, "/proc/self/cmdline"), mustReadFile(t, copied))
}

func TestWaitNotBusyRetriesAndHonorsCancellation(t *testing.T) {
	attempts := 0
	require.NoError(t, waitNotBusy(context.Background(), func() error {
		attempts++
		if attempts < 3 {
			return unix.EBUSY
		}
		return nil
	}))
	require.Equal(t, 3, attempts)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := waitNotBusy(ctx, func() error { return unix.EBUSY })
	require.ErrorIs(t, err, context.Canceled)
	require.ErrorIs(t, err, unix.EBUSY)
	require.ErrorIs(t, waitNotBusy(context.Background(), func() error { return unix.EPERM }), unix.EPERM)
}

func TestLaunchRejectsInvalidDiskBeforeTouchingHostResources(t *testing.T) {
	file, err := os.CreateTemp(t.TempDir(), "disk")
	require.NoError(t, err)
	defer file.Close()
	req := host.Request{ID: strings.Repeat("a", 32), Token: strings.Repeat("b", 32)}
	_, err = (jails{}).launch(context.Background(), req, os.Geteuid(), false, file)
	require.ErrorContains(t, err, "expected private disk")
}

func statFile(t *testing.T, path string) os.FileInfo {
	t.Helper()
	info, err := os.Stat(path)
	require.NoError(t, err)
	return info
}

func mustReadFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	return string(data)
}
