//go:build linux

package rootfs

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"opensbx/internal/firecracker/probe"
	"opensbx/internal/images"
	"opensbx/internal/sandbox"
)

const maxDiskBytes = 26 << 30

func diskSize(f *os.File) (int64, error) {
	info, err := f.Stat()
	if err != nil {
		return 0, err
	}
	size := info.Size()
	if !info.Mode().IsRegular() || size < 4096 || size > maxDiskBytes || size%4096 != 0 {
		return 0, errors.New("invalid Firecracker disk size")
	}
	return size, nil
}

// Stock mke2fs only sees an empty, private disk. Import guest entries in a
// disposable conversion VM, not through host tar or a host filesystem mount.
func (h host) format(ctx context.Context, t *tree, spool, disk *os.File) error {
	// Allow for block rounding, inodes, journal and guest writes.
	size := (t.size + t.size/8 + int64(t.entries)*4096 + (512 << 20) + 4095) &^ 4095
	if size > maxDiskBytes {
		return errors.New("requested Firecracker disk exceeds limit")
	}
	if err := disk.Truncate(size); err != nil {
		return err
	}
	cmd := exec.CommandContext(ctx, "mke2fs", "-q", "-F", "-t", "ext4", "-b", "4096", "-m", "0",
		"-N", strconv.Itoa(t.entries+32768), "-E", "lazy_journal_init=1", "--", disk.Name())
	if err := h.run(cmd); err != nil {
		return fmt.Errorf("mke2fs: %w", err)
	}
	if got, err := diskSize(disk); err != nil || got != size {
		return errors.New("mke2fs changed the requested disk size")
	}
	var magic [2]byte
	if _, err := disk.ReadAt(magic[:], 1024+56); err != nil {
		return err
	}
	if magic != [2]byte{0x53, 0xef} {
		return errors.New("mke2fs did not produce an ext4 superblock")
	}
	stage := filepath.Dir(disk.Name())
	archive, err := h.createTemp(stage, ".import-*")
	if err != nil {
		return err
	}
	defer os.Remove(archive.Name())
	defer archive.Close()
	buf := bufio.NewWriterSize(archive, 256<<10)
	if err := t.archive(ctx, spool, buf); err != nil {
		return err
	}
	if err := buf.Flush(); err != nil {
		return err
	}
	if err := spool.Close(); err != nil {
		return err
	}
	_, err = h.convert(ctx, stage, disk.Name(), archive.Name(), "import")
	return err
}

func (h host) copyDisk(ctx context.Context, dst, src *os.File) error {
	size, err := diskSize(src)
	if err != nil {
		return err
	}
	return h.copySparse(ctx, dst, src, size)
}

// CopyVolume preserves holes in a quiescent volume. Volume capacities are
// independent of the OCI conversion limit on root disks.
func CopyVolume(ctx context.Context, dst, src *os.File, size int64) error {
	return localHost().copySparse(ctx, dst, src, size)
}

func (h host) copySparse(ctx context.Context, dst, src *os.File, size int64) error {
	if h.reflink(dst, src) {
		return ctx.Err()
	}
	// Preserve holes on hosts without FICLONE (including cross-device copies).
	if err := dst.Truncate(size); err != nil {
		return err
	}
	return diskChunks(ctx, src, size, 0, 1, func(offset int64, data []byte) error {
		_, err := dst.WriteAt(data, offset)
		return err
	})
}

// Visit every lanes-th chunk starting at lane. SEEK_DATA can skip entire
// strides of holes, but the next data may belong to a different lane.
func diskChunks(ctx context.Context, src *os.File, size, lane, lanes int64, visit func(int64, []byte) error) error {
	const chunk = 128 << 10
	stride := lanes * chunk
	buf, zero := make([]byte, chunk), make([]byte, chunk)
	for offset := lane * chunk; offset < size; offset += stride {
		if err := ctx.Err(); err != nil {
			return err
		}
		data, err := nextData(src, offset, size)
		if err != nil {
			return err
		}
		if data >= size {
			break
		}
		offset += (data - offset) / stride * stride
		if data >= offset+chunk {
			continue
		}
		n := min(int64(len(buf)), size-offset)
		if _, err := src.ReadAt(buf[:n], offset); err != nil {
			return err
		}
		if !bytes.Equal(buf[:n], zero[:n]) {
			if err := visit(offset, buf[:n]); err != nil {
				return err
			}
		}
	}
	if current, err := src.Stat(); err != nil || current.Size() != size {
		return errors.New("disk size changed during verification")
	}
	return ctx.Err()
}

// Export streams a stopped, exclusively owned disk. The caller holds the
// lifecycle lock and passes the stream to images.WriteSnapshot for repacking.
// Journal replay is allowed only in a disposable copy of the stopped disk.
func Export(ctx context.Context, disk string, dst io.Writer) error {
	return localHost().export(ctx, disk, dst)
}

func (h host) export(ctx context.Context, disk string, dst io.Writer) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	info, err := os.Lstat(disk)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return errors.New("invalid Firecracker snapshot disk")
	}
	src, err := h.openFile(disk, os.O_RDONLY, 0)
	if err != nil {
		return err
	}
	defer src.Close()
	stage, err := h.mkdirTemp(filepath.Dir(disk), ".export-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(stage)
	clone, err := h.createTemp(stage, ".disk-*")
	if err != nil {
		return err
	}
	defer clone.Close()
	if err := h.copyDisk(ctx, clone, src); err != nil {
		return err
	}
	out, err := h.createTemp(stage, ".tar-*")
	if err != nil {
		return err
	}
	defer out.Close()
	if err := out.Truncate(images.MaxSnapshotBytes + 512); err != nil {
		return err
	}
	n, err := h.convert(ctx, stage, clone.Name(), out.Name(), "export")
	if err != nil {
		return err
	}
	if n > images.MaxSnapshotBytes {
		return sandbox.ErrSnapshotTooLarge
	}
	if n < 1024 || n%512 != 0 {
		return errors.New("invalid conversion archive length")
	}
	_, err = io.CopyN(dst, contextReader{ctx, out}, n)
	return err
}

// PrepareReadOnly runs only on private copies, before granting VMM access.
// ext4 needs a writable device to replay its journal. The same offline VM
// can also create missing mount points in a new read-only root disk.
func PrepareReadOnly(ctx context.Context, disk string, mounts []sandbox.Mount) error {
	return localHost().prepareReadOnly(ctx, disk, mounts)
}

func (h host) prepareReadOnly(ctx context.Context, disk string, mounts []sandbox.Mount) error {
	if err := sandbox.ValidateMounts(mounts, sandbox.SecurityPolicy{ReadOnly: true}); err != nil {
		return err
	}
	stage := filepath.Dir(disk)
	input, err := h.createTemp(stage, ".targets-*")
	if err != nil {
		return err
	}
	defer os.Remove(input.Name())
	defer input.Close()
	for _, m := range mounts {
		if _, err := fmt.Fprintln(input, m.Destination); err != nil {
			return err
		}
	}
	if _, err := fmt.Fprintln(input, "end"); err != nil {
		return err
	}
	if err := input.Truncate(16 << 10); err != nil {
		return err
	}
	_, err = h.convert(ctx, stage, disk, input.Name(), "prepare")
	return err
}

// The converter has no network, API socket, shared host filesystem or guest
// agent. Only disposable files are attached. A clean VMM exit can also mean
// a guest panic, so require the completion record written after unmount.
func (h host) convert(ctx context.Context, stage, disk, archive, mode string) (int64, error) {
	export := mode == "export"
	result, err := h.createTemp(stage, ".result-*")
	if err != nil {
		return 0, err
	}
	defer os.Remove(result.Name())
	defer result.Close()
	if err := result.Truncate(4096); err != nil {
		return 0, err
	}
	drive := func(id, name string, ro bool) map[string]any {
		return map[string]any{"drive_id": id, "path_on_host": name, "is_read_only": ro, "is_root_device": false, "cache_type": "Writeback"}
	}
	config := map[string]any{
		"boot-source":    map[string]string{"kernel_image_path": assetDir + "/kernel", "initrd_path": assetDir + "/rootfs-initramfs", "boot_args": "quiet reboot=k panic=1 pci=off opensbx." + mode},
		"machine-config": probe.MachineConfig(1, 192),
		"drives":         []map[string]any{drive("fs", disk, false), drive("tar", archive, !export), drive("result", result.Name(), false)},
	}
	f, err := h.createTemp(stage, ".vm-*")
	if err != nil {
		return 0, err
	}
	defer os.Remove(f.Name())
	defer f.Close()
	if err := json.NewEncoder(f).Encode(config); err != nil {
		return 0, err
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	if err := h.launchConverter(ctx, f.Name()); err != nil {
		if ctx.Err() != nil {
			return 0, ctx.Err()
		}
		return 0, fmt.Errorf("run Firecracker rootfs %s (check KVM access and rootfs-initramfs): %w", mode, err)
	}
	var status [64]byte
	if _, err := result.ReadAt(status[:], 0); err != nil {
		return 0, err
	}
	line, _, ok := strings.Cut(string(status[:]), "\n")
	count, prefix := strings.CutPrefix(line, "ok ")
	n, err := strconv.ParseInt(count, 10, 64)
	if !ok || !prefix || err != nil || (!export && n != 0) {
		return 0, fmt.Errorf("rootfs %s did not complete", mode)
	}
	return n, ctx.Err()
}
