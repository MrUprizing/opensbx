//go:build linux

// Package rootfs turns pinned Linux OCI images into private Firecracker disks.
// The daemon owns the cache directory, its ancestors and the sealing key.
// Never make the cache or a prepared disk available to a guest; attach a clone.
package rootfs

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	v1 "github.com/google/go-containerregistry/pkg/v1"
	"golang.org/x/sync/errgroup"
	"golang.org/x/sys/unix"

	"opensbx/internal/runtimeio"
	"opensbx/internal/sandbox"
)

var builds runtimeio.KeyLocks

const (
	keyFile    = ".rootfs-key"
	diskFile   = "root.ext4"
	configFile = "config.json"
	proofFile  = "proof"
)

// Materialize returns an opaque, immutable reference, never a host path. Only
// a missing entry is a cache miss; corrupted entries require explicit removal.
func Materialize(ctx context.Context, cacheDir string, image sandbox.Image) (string, error) {
	return localHost().materialize(ctx, cacheDir, image)
}

func (h host) materialize(ctx context.Context, cacheDir string, image sandbox.Image) (string, error) {
	s, err := validate(ctx, image)
	if err != nil {
		return "", err
	}
	unlock, err := builds.Acquire(ctx, s.key)
	if err != nil {
		return "", err
	}
	defer unlock()
	if err := os.MkdirAll(cacheDir, 0700); err != nil {
		return "", err
	}
	key, err := h.cacheKey(cacheDir, true)
	if err != nil {
		return "", err
	}
	dir := filepath.Join(cacheDir, s.key)
	if _, err := os.Lstat(dir); errors.Is(err, os.ErrNotExist) {
		return h.build(ctx, s, cacheDir, key)
	} else if err != nil {
		return "", err
	}
	if err := privateDir(dir); err != nil {
		return "", err
	}
	raw, err := h.readPrivate(dir, configFile, maxMetadata)
	if err != nil {
		return "", err
	}
	if !bytes.Equal(raw, s.raw) {
		return "", errors.New("cached OCI configuration mismatch")
	}
	proof, err := h.readPrivate(dir, proofFile, 64)
	if err != nil {
		return "", err
	}
	f, err := h.openPrivate(dir, diskFile)
	if err != nil {
		return "", err
	}
	defer f.Close()
	got, err := seal(ctx, key, s.key, raw, f)
	if err != nil {
		return "", err
	}
	if !hmac.Equal(proof, []byte(got)) {
		return "", errors.New("invalid Firecracker disk cache proof")
	}
	return s.key + "." + got, nil
}

func (h host) build(ctx context.Context, s *source, cacheDir string, key []byte) (string, error) {
	stage, err := h.mkdirTemp(cacheDir, ".build-*")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(stage)
	spool, err := h.createTemp(stage, ".data-*")
	if err != nil {
		return "", err
	}
	defer spool.Close()
	if err := os.Remove(spool.Name()); err != nil {
		return "", err
	}
	// Hide File.ReadFrom so all entries reuse the bounded copy buffer.
	t, err := s.unpack(ctx, struct{ io.Writer }{spool})
	if err != nil {
		return "", err
	}
	disk, err := h.openFile(filepath.Join(stage, diskFile), os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
	if err != nil {
		return "", err
	}
	defer disk.Close()
	if err := h.format(ctx, t, spool, disk); err != nil {
		return "", err
	}
	if err := disk.Chmod(0400); err != nil {
		return "", err
	}
	if err := h.sync(disk); err != nil {
		return "", err
	}
	proof, err := seal(ctx, key, s.key, s.raw, disk)
	if err != nil {
		return "", err
	}
	if err := h.writePrivate(stage, configFile, s.raw); err != nil {
		return "", err
	}
	if err := h.writePrivate(stage, proofFile, []byte(proof)); err != nil {
		return "", err
	}
	if err := h.syncDir(stage); err != nil {
		return "", err
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if err := os.Rename(stage, filepath.Join(cacheDir, s.key)); err != nil {
		return "", err
	}
	if err := h.syncDir(cacheDir); err != nil {
		return "", err
	}
	return s.key + "." + proof, nil
}

// Disk retains the authenticated inode until the caller finishes attaching it.
type Disk struct {
	File   *os.File
	Config v1.Config
}

// Clone publishes a verified private disk without replacing an existing path.
// While the disk is staged, prepare may pin its inode but must boot with a
// separate empty drive. The caller must close File on success.
func Clone(ctx context.Context, cacheDir, ref, dest string, prepare func(*os.File) error) (Disk, error) {
	return localHost().clone(ctx, cacheDir, ref, dest, prepare)
}

func (h host) clone(ctx context.Context, cacheDir, ref, dest string, prepare func(*os.File) error) (Disk, error) {
	var zero Disk
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	id, proof, ok := strings.Cut(ref, ".")
	if !ok || !isHex(id) || !isHex(proof) {
		return zero, errors.New("invalid Firecracker rootfs reference")
	}
	key, err := h.cacheKey(cacheDir, false)
	if err != nil {
		return zero, err
	}
	dir := filepath.Join(cacheDir, id)
	if err := privateDir(dir); err != nil {
		return zero, err
	}
	stored, err := h.readPrivate(dir, proofFile, 64)
	if err != nil {
		return zero, err
	}
	if !hmac.Equal(stored, []byte(proof)) {
		return zero, errors.New("stale Firecracker rootfs reference")
	}
	raw, err := h.readPrivate(dir, configFile, maxMetadata)
	if err != nil {
		return zero, err
	}
	src, err := h.openPrivate(dir, diskFile)
	if err != nil {
		return zero, err
	}
	defer src.Close()
	tmp, err := h.createTemp(filepath.Dir(dest), ".clone-*")
	if err != nil {
		return zero, err
	}
	published := false
	defer func() {
		if !published {
			tmp.Close()
			os.Remove(tmp.Name())
		}
	}()
	var group errgroup.Group
	group.Go(func() error { return prepare(tmp) })
	group.Go(func() error { return h.verifyCopy(ctx, tmp, src, key, id, raw, proof) })
	if err := group.Wait(); err != nil {
		return zero, err
	}
	var cfg v1.ConfigFile
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return zero, err
	}
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	// Recovery must see either no disk or a private single-link inode,
	// even if the daemon exits immediately after publishing the clone.
	if err := unix.Renameat2(unix.AT_FDCWD, tmp.Name(), unix.AT_FDCWD, dest, unix.RENAME_NOREPLACE); err != nil {
		return zero, err
	}
	verified, err := tmp.Stat()
	if err != nil {
		return zero, err
	}
	current, err := os.Lstat(dest)
	if err != nil || !os.SameFile(verified, current) {
		return zero, errors.New("published Firecracker disk identity changed")
	}
	published = true
	return Disk{File: tmp, Config: cfg.Config}, nil
}

func (h host) verifyCopy(ctx context.Context, tmp, src *os.File, key []byte, id string, raw []byte, proof string) error {
	if err := h.copyDisk(ctx, tmp, src); err != nil {
		return err
	}
	// Read back the actual clone while flushing it. Neither operation may
	// outlive the staging file or the caller's lifecycle lock.
	synced := make(chan error, 1)
	go func() { synced <- h.sync(tmp) }()
	got, err := seal(ctx, key, id, raw, tmp)
	if err := errors.Join(err, <-synced); err != nil {
		return err
	}
	if !hmac.Equal([]byte(proof), []byte(got)) {
		return errors.New("invalid Firecracker clone proof")
	}
	return nil
}

func isHex(s string) bool {
	return len(s) == 64 && strings.Trim(s, "0123456789abcdef") == ""
}

func privateDir(dir string) error {
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		return errors.New("expected a private directory for the Firecracker cache")
	}
	return nil
}

func (h host) openPrivate(dir, name string) (*os.File, error) {
	path := filepath.Join(dir, name)
	before, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !before.Mode().IsRegular() || before.Mode().Perm() != 0400 {
		return nil, errors.New("invalid Firecracker cache file")
	}
	f, err := h.openFile(path, os.O_RDONLY, 0)
	if err != nil {
		return nil, err
	}
	after, err := f.Stat()
	if err != nil || !os.SameFile(before, after) {
		f.Close()
		return nil, errors.New("unexpected change to Firecracker cache file")
	}
	return f, nil
}

func (h host) readPrivate(dir, name string, max int64) ([]byte, error) {
	f, err := h.openPrivate(dir, name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, max+1))
	if int64(len(b)) > max {
		return nil, errors.New("oversize Firecracker metadata")
	}
	return b, err
}

func (h host) writePrivate(dir, name string, data []byte) error {
	f, err := h.openFile(filepath.Join(dir, name), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0400)
	if err != nil {
		return err
	}
	defer f.Close()
	if _, err := f.Write(data); err != nil {
		return err
	}
	return h.sync(f)
}

func (h host) syncDir(dir string) error {
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer f.Close()
	return h.sync(f)
}

// The cache key is the trust anchor, separate from all image entries. Link
// the complete key into place once, including when two images race on startup.
func (h host) cacheKey(dir string, create bool) ([]byte, error) {
	if err := privateDir(dir); err != nil {
		return nil, err
	}
	key, err := h.readPrivate(dir, keyFile, sha256.Size)
	if create && errors.Is(err, os.ErrNotExist) {
		stage, err := h.mkdirTemp(dir, ".key-*")
		if err != nil {
			return nil, err
		}
		defer os.RemoveAll(stage)
		key = make([]byte, sha256.Size)
		rand.Read(key)
		if err := h.writePrivate(stage, keyFile, key); err != nil {
			return nil, err
		}
		if err := h.link(filepath.Join(stage, keyFile), filepath.Join(dir, keyFile)); err != nil {
			if errors.Is(err, os.ErrExist) {
				return h.cacheKey(dir, false)
			}
			return nil, err
		}
		return key, h.syncDir(dir)
	}
	if err != nil {
		return nil, err
	}
	if len(key) != sha256.Size {
		return nil, errors.New("invalid Firecracker cache key")
	}
	return key, nil
}

func seal(ctx context.Context, key []byte, id string, config []byte, disk *os.File) (string, error) {
	size, err := diskSize(disk)
	if err != nil {
		return "", err
	}
	mac := hmac.New(sha256.New, key)
	fmt.Fprintf(mac, "%s:%x:%d:", id, sha256.Sum256(config), size)
	// Stripe consecutive chunks across four SHA-256 streams so even densely
	// packed data near the start of a sparse disk can be verified in parallel.
	// Lane count and digest order are part of the rootfs-v3 proof format.
	var sums [4][]byte
	group, work := errgroup.WithContext(ctx)
	for lane := range sums {
		group.Go(func() error {
			h := sha256.New()
			err := diskChunks(work, disk, size, int64(lane), int64(len(sums)), func(offset int64, data []byte) error {
				h.Write(binary.BigEndian.AppendUint64(nil, uint64(offset)))
				h.Write(data)
				return nil
			})
			sums[lane] = h.Sum(nil)
			return err
		})
	}
	if err := group.Wait(); err != nil {
		return "", err
	}
	for _, sum := range sums {
		mac.Write(sum)
	}
	return hex.EncodeToString(mac.Sum(nil)), ctx.Err()
}
