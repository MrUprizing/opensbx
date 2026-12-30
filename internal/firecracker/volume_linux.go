package firecracker

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"

	"golang.org/x/sys/unix"
	"opensbx/internal/firecracker/host"
	"opensbx/internal/firecracker/rootfs"
	"opensbx/internal/sandbox"
)

var _ sandbox.VolumeDriver = (*Client)(nil)

// Firecracker allocates sparse ext4 disks from 1 MiB to 1 TiB. Omit the
// size to get 1 GiB. Versions inherit the source's actual capacity.
const defaultVolumeMiB = 1024
const volumeOwner = "user.opensbx.volume"

func (c *Client) volumeDir() string { return filepath.Join(c.dir, "volumes") }

func (c *Client) volumePath(ref sandbox.VolumeRef) string {
	return filepath.Join(c.volumeDir(), ref.ID+".ext4")
}

func volumeProof(ref sandbox.VolumeRef) string {
	return host.Marker(os.Geteuid(), ref.ID, ref.Token)
}

func (c *Client) volumeStage(ref sandbox.VolumeRef) string {
	// Recovery can find a partial disk even before formatting finishes.
	return filepath.Join(c.volumeDir(), ".creating-"+volumeProof(ref))
}

func (c *Client) checkVolumeDir() error {
	var st unix.Stat_t
	if err := unix.Lstat(c.volumeDir(), &st); err != nil {
		return err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFDIR || st.Mode&0077 != 0 || int(st.Uid) != os.Geteuid() {
		return errors.New("unsafe Firecracker volume directory")
	}
	return nil
}

func (c *Client) syncVolumeDir() error {
	d, err := os.Open(c.volumeDir())
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

func (c *Client) CreateVolumeData(ctx context.Context, dst sandbox.VolumeRef, src *sandbox.VolumeRef) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if !dst.Valid() || src != nil && (!src.Valid() || src.ID == dst.ID) {
		return 0, sandbox.ErrInvalidInput
	}
	size := cmp.Or(dst.SizeMiB, dst.CapacityMiB)
	if src != nil {
		if size != 0 && size != src.CapacityMiB {
			return 0, sandbox.ErrInvalidInput
		}
		size = src.CapacityMiB
	} else if size == 0 {
		size = defaultVolumeMiB
	}
	if size < 1 || size > host.MaxVolumeMiB {
		return 0, fmt.Errorf("%w: Firecracker volume size must be 1–%d MiB", sandbox.ErrInvalidInput, host.MaxVolumeMiB)
	}
	if err := os.MkdirAll(c.volumeDir(), 0700); err != nil {
		return 0, err
	}
	if err := c.checkVolumeDir(); err != nil {
		return 0, err
	}
	stage := c.volumeStage(dst)
	// Name the inode only after it carries its proof. A crash before this
	// point cannot leave an unauthenticated file blocking recovery.
	disk, err := os.OpenFile(c.volumeDir(), unix.O_TMPFILE|os.O_RDWR, 0600)
	if err != nil {
		return 0, err
	}
	defer disk.Close()
	if err := unix.Fsetxattr(int(disk.Fd()), volumeOwner, []byte(volumeProof(dst)), unix.XATTR_CREATE); err != nil {
		return 0, err
	}
	if err := unix.Linkat(unix.AT_FDCWD, fmt.Sprintf("/proc/self/fd/%d", disk.Fd()), unix.AT_FDCWD, stage, unix.AT_SYMLINK_FOLLOW); err != nil {
		return 0, err
	}
	defer os.Remove(stage)
	if src == nil {
		if err := disk.Truncate(size << 20); err != nil {
			return 0, err
		}
		// The host formatter sees only the newly allocated empty disk.
		cmd := exec.CommandContext(ctx, "mke2fs", "-q", "-F", "-t", "ext4", "-m", "0", "-E", "lazy_journal_init=1", "--", stage)
		if err := cmd.Run(); err != nil {
			return 0, fmt.Errorf("format Firecracker volume: %w", err)
		}
	} else {
		source, err := c.openVolume(*src)
		if err != nil {
			return 0, err
		}
		defer source.Close()
		// A crashed or unreachable VMM may still own the writer ACL.
		if info, err := source.Stat(); err != nil || info.Mode().Perm() != 0600 {
			return 0, fmt.Errorf("%w: Firecracker volume is not detached", sandbox.ErrConflict)
		}
		if err := rootfs.CopyVolume(ctx, disk, source, size<<20); err != nil {
			return 0, err
		}
		// A stopped guest can leave EXT4_FEATURE_INCOMPAT_RECOVER set.
		// Replay only in the isolated converter on the unpublished copy.
		var features [1]byte
		if _, err := disk.ReadAt(features[:], 1024+96); err != nil {
			return 0, err
		}
		if features[0]&4 != 0 {
			if err := rootfs.PrepareReadOnly(ctx, stage, nil); err != nil {
				return 0, err
			}
		}
	}
	if err := checkExt4(disk, size); err != nil {
		return 0, err
	}
	if src != nil {
		if err := disk.Chmod(0400); err != nil {
			return 0, err
		}
	}
	if err := disk.Sync(); err != nil {
		return 0, err
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if err := unix.Renameat2(unix.AT_FDCWD, stage, unix.AT_FDCWD, c.volumePath(dst), unix.RENAME_NOREPLACE); err != nil {
		return 0, err
	}
	return size, c.syncVolumeDir()
}

func checkExt4(disk *os.File, size int64) error {
	info, err := disk.Stat()
	if err != nil {
		return err
	}
	var magic [2]byte
	if size < 1 || size > host.MaxVolumeMiB || info.Size() != size<<20 {
		return errors.New("invalid Firecracker volume capacity")
	}
	if _, err := disk.ReadAt(magic[:], 1024+56); err != nil || magic != [2]byte{0x53, 0xef} {
		return errors.New("invalid Firecracker ext4 volume")
	}
	return nil
}

// Authenticate the pinned inode independently of the guest-controlled disk
// contents. A corrupt filesystem must still be detachable and removable.
func (c *Client) ownedVolume(ref sandbox.VolumeRef) (*os.File, error) {
	if !ref.Valid() {
		return nil, sandbox.ErrInvalidInput
	}
	if err := c.checkVolumeDir(); err != nil {
		return nil, err
	}
	return openOwnedDisk(c.volumePath(ref), ref)
}

func openOwnedDisk(path string, ref sandbox.VolumeRef) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	var st unix.Stat_t
	var marker [64]byte
	n, err := unix.Fgetxattr(int(f.Fd()), volumeOwner, marker[:])
	if err != nil || string(marker[:n]) != volumeProof(ref) || unix.Fstat(int(f.Fd()), &st) != nil ||
		st.Mode&unix.S_IFMT != unix.S_IFREG || int(st.Uid) != os.Geteuid() || st.Nlink != 1 ||
		(st.Mode&07777 != 0600 && st.Mode&07777 != 0400 && st.Mode&07777 != 0660) {
		f.Close()
		return nil, errors.New("unexpected Firecracker volume ownership")
	}
	return f, nil
}

func (c *Client) openVolume(ref sandbox.VolumeRef) (*os.File, error) {
	f, err := c.ownedVolume(ref)
	if err != nil {
		return nil, err
	}
	if err := checkExt4(f, ref.CapacityMiB); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

func (c *Client) VerifyVolumeData(ctx context.Context, ref sandbox.VolumeRef) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	f, err := c.openVolume(ref)
	if err != nil {
		return err
	}
	return f.Close()
}

func (c *Client) RemoveVolumeData(ctx context.Context, ref sandbox.VolumeRef) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	f, err := c.ownedVolume(ref)
	if err == nil {
		defer f.Close()
		if err := os.Remove(c.volumePath(ref)); err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if staged, err := openOwnedDisk(c.volumeStage(ref), ref); err == nil {
		defer staged.Close()
		if err := os.Remove(c.volumeStage(ref)); err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := c.syncVolumeDir(); !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}
