package applecontainer

import (
	"encoding/binary"
	"errors"
	"fmt"
	"path/filepath"

	"golang.org/x/sys/unix"
	"opensbx/internal/sandbox"
)

var errVolumeImage = fmt.Errorf("%w: invalid Apple volume disk image", sandbox.ErrConflict)

// Use descriptor-relative operations on the exact private image reported by
// Apple. Never follow links, open a writable host file, or mount ext4 on macOS.
func openVolumeImage(v volumeConfig, offline bool) (int, error) {
	fd, err := unix.Open(v.Source, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW_ANY|unix.O_NONBLOCK, 0)
	if err != nil {
		return -1, errVolumeImage
	}
	var st unix.Stat_t
	var header [100]byte
	le := binary.LittleEndian
	if unix.Fstat(fd, &st) == nil && st.Mode&unix.S_IFMT == unix.S_IFREG &&
		st.Nlink == 1 && st.Uid == uint32(unix.Geteuid()) && st.Mode&0022 == 0 && st.Size == v.SizeInBytes {
		// Validate ext4 magic, block size and actual capacity. A stopped
		// source must be clean and require no journal recovery.
		n, err := unix.Pread(fd, header[:], 1024)
		if err == nil && n == len(header) && le.Uint16(header[56:]) == 0xef53 &&
			le.Uint32(header[24:]) == 2 && int64(le.Uint32(header[4:]))<<12 == st.Size &&
			(!offline || le.Uint16(header[58:]) == 1 && le.Uint32(header[96:])&4 == 0) {
			return fd, nil
		}
	}
	unix.Close(fd)
	return -1, errVolumeImage
}

func checkVolumeImage(v volumeConfig) error {
	fd, err := openVolumeImage(v, false)
	if err != nil {
		return err
	}
	return unix.Close(fd)
}

// APFS clones preserve holes in Apple's sparse images (512 GiB by default).
// Publish the byte-for-byte clone atomically inside the newly created volume.
func cloneVolumeImage(src, dst volumeConfig) error {
	if src.Source == dst.Source || src.SizeInBytes != dst.SizeInBytes {
		return errVolumeImage
	}
	from, err := openVolumeImage(src, true)
	if err != nil {
		return err
	}
	defer unix.Close(from)
	to, err := openVolumeImage(dst, true)
	if err != nil {
		return err
	}
	defer unix.Close(to)
	dir, err := unix.Open(filepath.Dir(dst.Source), unix.O_RDONLY|unix.O_CLOEXEC|unix.O_DIRECTORY|unix.O_NOFOLLOW_ANY, 0)
	if err != nil {
		return errVolumeImage
	}
	defer unix.Close(dir)
	const tmp = ".opensbx-version"
	if err := unix.Fclonefileat(from, dir, tmp, 0); err != nil {
		return fmt.Errorf("%w: Apple volume versions require filesystem cloning: %w", sandbox.ErrUnsupported, err)
	}
	var expected, current unix.Stat_t
	if unix.Fstat(to, &expected) != nil || unix.Fstatat(dir, "volume.img", &current, unix.AT_SYMLINK_NOFOLLOW) != nil ||
		current.Dev != expected.Dev || current.Ino != expected.Ino {
		return errors.Join(errVolumeImage, unix.Unlinkat(dir, tmp, 0))
	}
	if err := unix.Renameat(dir, tmp, dir, "volume.img"); err != nil {
		return errors.Join(err, unix.Unlinkat(dir, tmp, 0))
	}
	return unix.Fsync(dir)
}
