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

func privateDir(path string) error {
	info, err := os.Lstat(path)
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
func acquire(id string, create bool) (_ *os.File, err error) {
	if os.Geteuid() != 0 {
		return nil, errors.New("configuring Firecracker networking requires root")
	}
	if create {
		if err := os.Mkdir(root, 0700); err != nil && !errors.Is(err, os.ErrExist) {
			return nil, err
		}
	}
	if err := privateDir(root); err != nil {
		return nil, err
	}
	parent, err := os.Open(root)
	if err != nil {
		return nil, err
	}
	defer parent.Close()
	if err := unix.Flock(int(parent.Fd()), unix.LOCK_EX); err != nil {
		return nil, err
	}
	path := root + "/" + id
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
	if err := privateDir(path); err != nil {
		return nil, err
	}
	dir, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	if err := unix.Flock(int(dir.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		dir.Close()
		return nil, fmt.Errorf("lock Firecracker network: %w", err)
	}
	if _, err := os.Lstat(path); err != nil {
		dir.Close()
		return nil, err
	}
	return dir, nil
}

// Record the exact nsfs identity before mounting. A crash can leave either
// the empty mount target or the matching namespace, never an unrecorded mount.
func pin(dir, source string) (string, error) {
	info, err := os.Stat(source)
	if err != nil {
		return "", err
	}
	path := dir + "/" + namespaceName(info)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return "", err
	}
	if err := f.Close(); err != nil {
		return "", err
	}
	if err := unix.Mount(source, path, "", unix.MS_BIND, ""); err != nil {
		return "", fmt.Errorf("pin Firecracker namespace: %w", err)
	}
	return path, nil
}

func namespaceName(info os.FileInfo) string {
	st := info.Sys().(*syscall.Stat_t)
	return fmt.Sprintf("net-%d-%d", st.Dev, st.Ino)
}

var namespaceTarget = regexp.MustCompile(`^net-[0-9]+-[0-9]+$`)

func release(ctx context.Context, dir string) error {
	entries, err := os.ReadDir(dir)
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
			if err := unix.Statfs(path, &fs); err != nil {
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
		if err := unix.Unmount(mounted, unix.MNT_DETACH|unix.UMOUNT_NOFOLLOW); err != nil {
			return err
		}
	}
	for _, entry := range entries {
		if err := os.Remove(dir + "/" + entry.Name()); err != nil && !errors.Is(err, os.ErrNotExist) {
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
