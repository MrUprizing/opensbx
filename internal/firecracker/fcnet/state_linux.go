package fcnet

import (
	"context"
	"errors"
	"fmt"
	"os"
	"regexp"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

type networkState struct {
	root     string
	euid     func() int
	lstat    func(string) (os.FileInfo, error)
	openFile func(string, int, os.FileMode) (*os.File, error)
	flock    func(int, int) error
	mount    func(string, string, string, uintptr, string) error
	readDir  func(string) ([]os.DirEntry, error)
	statfs   func(string, *unix.Statfs_t) error
	unmount  func(string, int) error
	unlink   func(string) error
}

func localState() networkState {
	return networkState{
		root: "/run/opensbx-fcnet", euid: os.Geteuid,
		lstat: os.Lstat, openFile: os.OpenFile, flock: unix.Flock, readDir: os.ReadDir,
		mount: unix.Mount, statfs: unix.Statfs, unmount: unix.Unmount, unlink: os.Remove,
	}
}

func (s networkState) privateDir(path string) error {
	info, err := s.lstat(path)
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode().Perm() != 0700 || info.Sys().(*syscall.Stat_t).Uid != 0 {
		return fmt.Errorf("unsafe Firecracker network state directory %s", path)
	}
	return nil
}

// An exclusive mkdir is the creation intent. Serialize only the handoff to
// the per-ID lock: concurrent Remove must not unlink a just-created directory
// before its creator has locked it. Both locks disappear on a helper crash.
func (s networkState) acquire(id string, create bool) (_ *os.File, err error) {
	if s.euid() != 0 {
		return nil, errors.New("configuring Firecracker networking requires root")
	}
	if create {
		if err := os.Mkdir(s.root, 0700); err != nil && !errors.Is(err, os.ErrExist) {
			return nil, err
		}
	}
	if err := s.privateDir(s.root); err != nil {
		return nil, err
	}
	parent, err := s.openFile(s.root, os.O_RDONLY, 0)
	if err != nil {
		return nil, err
	}
	defer parent.Close()
	if err := s.flock(int(parent.Fd()), unix.LOCK_EX); err != nil {
		return nil, err
	}
	path := s.root + "/" + id
	if create {
		if err := os.Mkdir(path, 0700); err != nil {
			return nil, err
		}
		defer func() {
			if err != nil {
				err = errors.Join(err, os.Remove(path))
			}
		}()
	}
	if err := s.privateDir(path); err != nil {
		return nil, err
	}
	dir, err := s.openFile(path, os.O_RDONLY, 0)
	if err != nil {
		return nil, err
	}
	if err := s.flock(int(dir.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		dir.Close()
		return nil, fmt.Errorf("lock Firecracker network: %w", err)
	}
	if _, err := s.lstat(path); err != nil {
		dir.Close()
		return nil, err
	}
	return dir, nil
}

// Record the exact nsfs identity before mounting. A crash can leave either
// the empty mount target or the matching namespace, never an unrecorded mount.
func (s networkState) pin(dir, source string) (string, error) {
	info, err := os.Stat(source)
	if err != nil {
		return "", err
	}
	path := dir + "/" + namespaceName(info)
	f, err := s.openFile(path, os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return "", err
	}
	if err := f.Close(); err != nil {
		return "", err
	}
	if err := s.mount(source, path, "", unix.MS_BIND, ""); err != nil {
		return "", fmt.Errorf("pin Firecracker namespace: %w", err)
	}
	return path, nil
}

func namespaceName(info os.FileInfo) string {
	st := info.Sys().(*syscall.Stat_t)
	return fmt.Sprintf("net-%d-%d", st.Dev, st.Ino)
}

var namespaceTarget = regexp.MustCompile(`^net-[0-9]+-[0-9]+$`)

func (s networkState) release(ctx context.Context, dir string) error {
	entries, err := s.readDir(dir)
	if err != nil {
		return err
	}
	var mounted, fifo string
	for _, entry := range entries {
		info, err := entry.Info()
		if err != nil {
			return err
		}
		path := dir + "/" + entry.Name()
		switch {
		case entry.Name() == "exit" && info.Mode().Type() == os.ModeNamedPipe:
			fifo = path
		case entry.Name() == "api" && info.Mode().Type() == os.ModeSocket:
		case namespaceTarget.MatchString(entry.Name()) && info.Mode().IsRegular():
			var fs unix.Statfs_t
			if err := s.statfs(path, &fs); err != nil {
				return err
			}
			if fs.Type == unix.NSFS_MAGIC {
				if mounted != "" || namespaceName(info) != entry.Name() {
					return errors.New("unexpected Firecracker namespace ownership")
				}
				mounted = path
			} else if info.Size() != 0 || info.Mode().Perm() != 0600 {
				return errors.New("unexpected Firecracker namespace mount target")
			}
		default:
			return fmt.Errorf("unexpected Firecracker network state %s", path)
		}
	}
	if fifo != "" {
		if err := stopSlirp(ctx, fifo); err != nil {
			return err
		}
	}
	if mounted != "" {
		if err := s.unmount(mounted, unix.MNT_DETACH|unix.UMOUNT_NOFOLLOW); err != nil {
			return err
		}
	}
	for _, entry := range entries {
		if err := s.unlink(dir + "/" + entry.Name()); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return os.Remove(dir)
}

// Linux suppresses POLLHUP for a nonblocking FIFO reader until the first
// writer disconnects. Only our slirp inherited this reader. Opening and
// closing a writer trips --exit-fd, even after a daemon crash. ENXIO confirms
// no reader remains. Keep the handle on disk if shutdown needs a retry.
func stopSlirp(ctx context.Context, fifo string) error {
	for {
		fd, err := unix.Open(fifo, unix.O_WRONLY|unix.O_NONBLOCK|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if errors.Is(err, unix.ENXIO) {
			return nil
		}
		if err != nil {
			return err
		}
		unix.Close(fd)
		select {
		case <-ctx.Done():
			return fmt.Errorf("stop slirp4netns: %w", ctx.Err())
		case <-time.After(10 * time.Millisecond):
		}
	}
}
