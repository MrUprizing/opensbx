package fcnet

import (
	"context"
	"errors"
	"net"
	"os"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func isolatedState(t *testing.T) networkState {
	t.Helper()
	s := localState()
	s.root = t.TempDir() + "/state"
	s.euid = func() int { return 0 }
	s.lstat = func(path string) (os.FileInfo, error) {
		info, err := os.Lstat(path)
		if err == nil {
			// Model the helper's ownership without requiring a privileged test process.
			info.Sys().(*syscall.Stat_t).Uid = 0
		}
		return info, err
	}
	s.mount = func(string, string, string, uintptr, string) error {
		return errors.New("unexpected mount")
	}
	s.unmount = func(string, int) error { return errors.New("unexpected unmount") }
	return s
}

func TestReleaseInterruptedSetup(t *testing.T) {
	release := isolatedState(t).release
	dir := t.TempDir()
	if err := os.WriteFile(dir+"/net-4-123", nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := unix.Mkfifo(dir+"/exit", 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/proc/self/ns/net", dir+"/net-4-456"); err != nil {
		t.Fatal(err)
	}
	if err := release(t.Context(), dir); err == nil {
		t.Fatal("accepted an unowned namespace link")
	}
	if err := os.Remove(dir + "/net-4-456"); err != nil {
		t.Fatal(err)
	}
	if err := release(t.Context(), dir); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("state was not removed")
	}
}

func TestPrivateDirRejectsUnsafeFixtures(t *testing.T) {
	privateDir := localState().privateDir
	dir := t.TempDir()
	require.NoError(t, os.Chmod(dir, 0750))
	if err := privateDir(dir); err == nil {
		t.Fatal("accepted a directory without private root-owned permissions")
	}
	unsafe := dir + "/unsafe"
	if err := os.Mkdir(unsafe, 0755); err != nil {
		t.Fatal(err)
	}
	if err := privateDir(unsafe); err == nil {
		t.Fatal("accepted a directory with permissive mode")
	}
	if err := privateDir(unsafe + "/missing"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing directory: %v", err)
	}
}

func TestReleaseAcceptsInterruptedSocketAndEmptyNamespaceTarget(t *testing.T) {
	release := isolatedState(t).release
	dir := t.TempDir()
	listener, err := net.Listen("unix", dir+"/api")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	if err := os.WriteFile(dir+"/net-4-123", nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := release(t.Context(), dir); err != nil {
		t.Fatal(err)
	}
	listener.Close()
}

func TestReleaseRejectsUnexpectedAndMalformedState(t *testing.T) {
	release := isolatedState(t).release
	for _, fixture := range []func(string) error{
		func(path string) error { return os.WriteFile(path+"/unexpected", nil, 0600) },
		func(path string) error { return os.WriteFile(path+"/net-4-123", []byte("not empty"), 0600) },
		func(path string) error { return os.WriteFile(path+"/net-4-123", nil, 0644) },
	} {
		dir := t.TempDir()
		if err := fixture(dir); err != nil {
			t.Fatal(err)
		}
		if err := release(t.Context(), dir); err == nil {
			t.Fatal("accepted malformed state fixture")
		}
	}
}

func TestExitFIFORetainsShutdownHandleUntilReaderExits(t *testing.T) {
	release := isolatedState(t).release
	dir := t.TempDir()
	path := dir + "/exit"
	if err := unix.Mkfifo(path, 0600); err != nil {
		t.Fatal(err)
	}
	reader, err := unix.Open(path, unix.O_RDONLY|unix.O_NONBLOCK, 0)
	if err != nil {
		t.Fatal(err)
	}
	poll := []unix.PollFd{{Fd: int32(reader), Events: unix.POLLHUP}}
	if n, err := unix.Poll(poll, 0); n != 0 || err != nil {
		t.Fatalf("unexpected initial hangup: %v %v", n, err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
	defer cancel()
	if err := release(ctx, dir); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("lost live process handle: %v", err)
	}
	if n, err := unix.Poll(poll, 0); n != 1 || err != nil || poll[0].Revents&unix.POLLHUP == 0 {
		t.Fatalf("missing hangup: %v %v", n, err)
	}
	unix.Close(reader)
	if err := release(t.Context(), dir); err != nil {
		t.Fatal(err)
	}
}

func TestAcquireSerializesCreationAndRemoval(t *testing.T) {
	s := isolatedState(t)
	dir, err := s.acquire(testID, true)
	require.NoError(t, err)
	defer dir.Close()
	_, err = s.acquire(testID, true)
	require.ErrorIs(t, err, os.ErrExist)
	_, err = s.acquire(testID, false)
	require.ErrorIs(t, err, unix.EWOULDBLOCK)
	require.DirExists(t, dir.Name())
	// The parent lock must not serialize the lifetimes of unrelated guests.
	other, err := s.acquire("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", true)
	require.NoError(t, err)
	require.NoError(t, other.Close())
	require.NoError(t, dir.Close())
	reopened, err := s.acquire(testID, false)
	require.NoError(t, err)
	require.NoError(t, reopened.Close())
}

func TestAcquireRejectsUnsafeStateAndRollsBack(t *testing.T) {
	s := isolatedState(t)
	s.euid = func() int { return 1000 }
	_, err := s.acquire(testID, true)
	require.ErrorContains(t, err, "requires root")
	require.NoDirExists(t, s.root)
	s.euid = func() int { return 0 }
	s.root += "/missing"
	_, err = s.acquire(testID, true)
	require.ErrorIs(t, err, os.ErrNotExist)

	for _, target := range []string{"parent", "guest"} {
		t.Run(target, func(t *testing.T) {
			s := isolatedState(t)
			guest := s.root + "/" + testID
			path := s.root
			if target == "guest" {
				path = guest
			}
			s.openFile = func(name string, flags int, mode os.FileMode) (*os.File, error) {
				if name == path {
					return nil, unix.EACCES
				}
				return os.OpenFile(name, flags, mode)
			}
			_, err := s.acquire(testID, true)
			require.ErrorIs(t, err, unix.EACCES)
			require.NoDirExists(t, guest)
			s.openFile = os.OpenFile
			_, err = s.acquire(testID, false)
			require.ErrorIs(t, err, os.ErrNotExist)
			s.flock = func(fd, op int) error {
				if (op&unix.LOCK_NB != 0) == (target == "guest") {
					return unix.ENOLCK
				}
				return unix.Flock(fd, op)
			}
			_, err = s.acquire(testID, true)
			require.ErrorIs(t, err, unix.ENOLCK)
			require.NoDirExists(t, guest)
		})
	}
}

func TestAcquireRevalidatesOwnershipAndExistence(t *testing.T) {
	s := isolatedState(t)
	path := s.root + "/" + testID
	lstat := s.lstat
	s.lstat = func(name string) (os.FileInfo, error) {
		info, err := lstat(name)
		if err == nil && name == path {
			info.Sys().(*syscall.Stat_t).Uid = 1000
		}
		return info, err
	}
	_, err := s.acquire(testID, true)
	require.ErrorContains(t, err, "unsafe")
	require.NoDirExists(t, path)
	s.lstat = lstat
	require.NoError(t, os.Mkdir(path, 0700))
	s.flock = func(fd, op int) error {
		if op&unix.LOCK_NB != 0 {
			require.NoError(t, os.Remove(path))
		}
		return unix.Flock(fd, op)
	}
	_, err = s.acquire(testID, false)
	require.ErrorIs(t, err, os.ErrNotExist)
}

func TestPinRecordsIdentityAndReleaseRetriesDetach(t *testing.T) {
	s := isolatedState(t)
	dir := t.TempDir()
	source := dir + "/source"
	_, err := s.pin(dir, source)
	require.ErrorIs(t, err, os.ErrNotExist)
	require.NoError(t, os.WriteFile(source, nil, 0600))
	info, err := os.Stat(source)
	require.NoError(t, err)
	target := dir + "/" + namespaceName(info)
	s.mount = func(src, dst, typ string, flags uintptr, data string) error {
		require.Equal(t, source, src)
		require.Equal(t, target, dst)
		require.Equal(t, uintptr(unix.MS_BIND), flags)
		require.Empty(t, typ)
		require.Empty(t, data)
		// A hard link gives the simulated mount the recorded device and inode.
		require.NoError(t, os.Remove(dst))
		return os.Link(src, dst)
	}
	path, err := s.pin(dir, source)
	require.NoError(t, err)
	require.Equal(t, target, path)
	_, err = s.pin(dir, source)
	require.ErrorIs(t, err, os.ErrExist)
	require.NoError(t, os.Remove(source))
	s.statfs = func(_ string, fs *unix.Statfs_t) error {
		fs.Type = unix.NSFS_MAGIC
		return nil
	}
	wrong := dir + "/net-0-0"
	require.NoError(t, os.Rename(target, wrong))
	require.ErrorContains(t, s.release(t.Context(), dir), "namespace ownership")
	require.NoError(t, os.Rename(wrong, target))
	s.unmount = func(path string, flags int) error {
		require.Equal(t, target, path)
		require.Equal(t, unix.MNT_DETACH|unix.UMOUNT_NOFOLLOW, flags)
		return unix.EBUSY
	}
	require.ErrorIs(t, s.release(t.Context(), dir), unix.EBUSY)
	require.FileExists(t, target)
	s.unmount = func(string, int) error { return nil }
	require.NoError(t, s.release(t.Context(), dir))
	require.NoDirExists(t, dir)
}

func TestPinStopsBeforeMountOnCloseFailure(t *testing.T) {
	s := isolatedState(t)
	dir := t.TempDir()
	s.openFile = func(path string, flags int, mode os.FileMode) (*os.File, error) {
		f, err := os.OpenFile(path, flags, mode)
		require.NoError(t, err)
		return f, f.Close()
	}
	_, err := s.pin(dir, dir)
	require.ErrorIs(t, err, os.ErrClosed)
	require.NoError(t, s.release(t.Context(), dir))
}

func TestReleaseFilesystemFailures(t *testing.T) {
	s := isolatedState(t)
	dir := t.TempDir()
	path := dir + "/net-4-123"
	require.ErrorIs(t, s.release(t.Context(), path), os.ErrNotExist)
	require.ErrorIs(t, stopSlirp(t.Context(), dir+"/exit"), os.ErrNotExist)
	require.NoError(t, os.WriteFile(path, nil, 0600))
	s.readDir = func(dir string) ([]os.DirEntry, error) {
		entries, err := os.ReadDir(dir)
		require.NoError(t, os.Remove(path))
		return entries, err
	}
	require.ErrorIs(t, s.release(t.Context(), dir), os.ErrNotExist)
	s.readDir = os.ReadDir
	require.NoError(t, os.WriteFile(path, nil, 0600))
	s.statfs = func(string, *unix.Statfs_t) error { return unix.EIO }
	require.ErrorIs(t, s.release(t.Context(), dir), unix.EIO)
	require.FileExists(t, path)
	s.statfs = unix.Statfs
	s.unlink = func(string) error { return unix.EACCES }
	require.ErrorIs(t, s.release(t.Context(), dir), unix.EACCES)
	require.FileExists(t, path)
}
