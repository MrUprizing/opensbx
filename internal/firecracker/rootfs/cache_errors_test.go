//go:build linux

package rootfs

import (
	"archive/tar"
	"context"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/require"
)

func privateCache(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "cache")
	require.NoError(t, os.Mkdir(dir, 0700))
	return dir
}

func TestCanceledMaterializeWaiterLeavesNoCache(t *testing.T) {
	img := image(t)
	s, err := validate(t.Context(), img)
	require.NoError(t, err)
	dir := filepath.Join(t.TempDir(), "cache")
	synctest.Test(t, func(t *testing.T) {
		unlock, err := builds.Acquire(t.Context(), s.key)
		require.NoError(t, err)
		defer unlock()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan error, 1)
		go func() {
			_, err := Materialize(ctx, dir, img)
			done <- err
		}()
		synctest.Wait()
		require.Equal(t, 2, builds.References(s.key))
		cancel()
		require.ErrorIs(t, <-done, context.Canceled)
		require.Equal(t, 1, builds.References(s.key))
	})
	require.NoDirExists(t, dir)
}

func TestMaterializeAndCloneRejectIncompleteCache(t *testing.T) {
	ctx := t.Context()
	img := image(t)
	s, err := validate(ctx, img)
	require.NoError(t, err)
	dir := privateCache(t)
	entry := filepath.Join(dir, s.key)
	dst := filepath.Join(t.TempDir(), "clone")
	proof := strings.Repeat("1", 64)
	ref := s.key + "." + proof
	h := fakeVM(t, nil)
	check := func(want string) {
		t.Helper()
		_, err := h.materialize(ctx, dir, img)
		require.ErrorContains(t, err, want)
		_, err = Clone(ctx, dir, ref, dst, noBoot)
		require.ErrorContains(t, err, want)
		requireFiles(t, filepath.Dir(dst))
	}
	_, err = Clone(ctx, dir, ref, dst, noBoot)
	require.ErrorIs(t, err, os.ErrNotExist)
	require.NoError(t, h.writePrivate(dir, keyFile, []byte("invalid")))
	check("cache key")
	replace(t, filepath.Join(dir, keyFile), make([]byte, 32))
	_, err = Clone(ctx, dir, ref, dst, noBoot)
	require.ErrorIs(t, err, os.ErrNotExist)
	_, err = Materialize(ctx, filepath.Join(dir, keyFile), img)
	require.Error(t, err)
	require.NoError(t, os.Mkdir(entry, 0700))
	require.NoError(t, os.Chmod(entry, 0755))
	check("private directory")
	require.NoError(t, os.Chmod(entry, 0700))
	check("no such file")
	require.NoError(t, h.writePrivate(entry, proofFile, []byte(proof)))
	check(configFile)
	require.NoError(t, h.writePrivate(entry, configFile, s.raw))
	replace(t, filepath.Join(entry, proofFile), []byte(proof+"x"))
	check("oversize")
	replace(t, filepath.Join(entry, proofFile), []byte(proof))
	check(diskFile)
	require.NoError(t, h.writePrivate(entry, diskFile, []byte("short")))
	check("disk size")
}

func TestCacheKeyInitializationCleansUpFailures(t *testing.T) {
	for _, name := range []string{"mkdir", "write", "link", "lost race"} {
		t.Run(name, func(t *testing.T) {
			dir := privateCache(t)
			h := localHost()
			want := os.ErrPermission
			switch name {
			case "mkdir":
				h.mkdirTemp = func(string, string) (string, error) { return "", os.ErrPermission }
			case "write":
				h.openFile = func(path string, flags int, mode os.FileMode) (*os.File, error) {
					return os.OpenFile(path, flags&^os.O_WRONLY, mode)
				}
				want = syscall.EBADF
			case "link":
				h.link = func(string, string) error { return os.ErrPermission }
			case "lost race":
				h.link = func(src, dst string) error {
					require.NoError(t, os.WriteFile(dst, make([]byte, 32), 0400))
					return os.Link(src, dst)
				}
			}
			key, err := h.cacheKey(dir, true)
			if name == "lost race" {
				require.NoError(t, err)
				require.Equal(t, make([]byte, 32), key)
				requireFiles(t, dir, keyFile)
				return
			}
			require.ErrorIs(t, err, want)
			require.Empty(t, key)
			requireFiles(t, dir)
		})
	}
}

func TestPrivateFileOpenDetectsReplacementAndClosesHandle(t *testing.T) {
	h := localHost()
	dir := privateCache(t)
	require.NoError(t, h.writePrivate(dir, keyFile, []byte("original")))
	h.openFile = func(string, int, os.FileMode) (*os.File, error) { return nil, os.ErrPermission }
	_, err := h.openPrivate(dir, keyFile)
	require.ErrorIs(t, err, os.ErrPermission)
	var replacement *os.File
	h.openFile = func(path string, flags int, mode os.FileMode) (*os.File, error) {
		require.NoError(t, os.Rename(path, path+".old"))
		require.NoError(t, os.WriteFile(path, []byte("changed"), 0400))
		replacement, err = os.OpenFile(path, flags, mode)
		return replacement, err
	}
	_, err = h.openPrivate(dir, keyFile)
	require.ErrorContains(t, err, "unexpected change")
	_, err = replacement.Stat()
	require.ErrorIs(t, err, os.ErrClosed)
}

func TestBuildStagingFailures(t *testing.T) {
	ctx := t.Context()
	s, err := validate(ctx, image(t))
	require.NoError(t, err)
	for _, name := range []string{"stage", "spool", "unlink", "layer", "disk", "chmod", "seal"} {
		t.Run(name, func(t *testing.T) {
			dir := privateCache(t)
			h := fakeVM(t, nil)
			src := s
			var err error
			var disk *os.File
			want := os.ErrPermission
			switch name {
			case "stage":
				h.mkdirTemp = func(string, string) (string, error) { return "", os.ErrPermission }
			case "spool":
				h.createTemp = failTemp(".data-*", false)
				want = io.ErrClosedPipe
			case "unlink":
				h.createTemp = func(dir, pattern string) (*os.File, error) {
					f := tempFile(t, dir)
					return f, os.Remove(f.Name())
				}
				want = os.ErrNotExist
			case "layer":
				src, err = validate(ctx, image(t, []byte("partial header")))
				require.NoError(t, err)
				want = io.ErrUnexpectedEOF
			case "disk":
				h.openFile = func(string, int, os.FileMode) (*os.File, error) { return nil, os.ErrPermission }
			case "chmod", "seal":
				h.openFile = func(path string, flags int, mode os.FileMode) (*os.File, error) {
					disk, err = os.OpenFile(path, flags, mode)
					return disk, err
				}
				run := h.run
				h.run = func(cmd *exec.Cmd) error {
					if err := run(cmd); err != nil || cmd.Args[0] == "mke2fs" {
						return err
					}
					if name == "seal" {
						return disk.Truncate(1)
					}
					return disk.Close()
				}
				want = os.ErrClosed
			}
			ref, err := h.build(ctx, src, dir, nil)
			if name == "seal" {
				require.ErrorContains(t, err, "disk size")
			} else {
				require.ErrorIs(t, err, want)
			}
			require.Empty(t, ref)
			requireFiles(t, dir)
		})
	}
}

func TestBuildPublicationFailures(t *testing.T) {
	img := image(t, archive(t, tar.Header{Name: "file", Size: 3}))
	s, err := validate(t.Context(), img)
	require.NoError(t, err)
	for _, name := range []string{diskFile, configFile, proofFile, "stage", "cancel", "rename", "cache"} {
		t.Run(name, func(t *testing.T) {
			h := fakeVM(t, nil)
			dir := privateCache(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			key, err := h.cacheKey(dir, true)
			require.NoError(t, err)
			h.sync = func(f *os.File) error {
				base := filepath.Base(f.Name())
				if base == name {
					return io.ErrClosedPipe
				}
				if strings.HasPrefix(base, ".build-") {
					switch name {
					case "stage":
						return io.ErrClosedPipe
					case "cancel":
						cancel()
					case "rename":
						require.NoError(t, os.WriteFile(filepath.Join(dir, s.key), []byte("existing"), 0600))
					}
				}
				return f.Sync()
			}
			ref, err := h.build(ctx, s, dir, key)
			require.Empty(t, ref)
			switch name {
			case "rename":
				var linkErr *os.LinkError
				require.ErrorAs(t, err, &linkErr)
				data, err := os.ReadFile(filepath.Join(dir, s.key))
				require.NoError(t, err)
				require.Equal(t, "existing", string(data))
				requireFiles(t, dir, keyFile, s.key)
			case "cache":
				// A failed directory sync follows the atomic rename. The entry
				// must be complete and verifiable even though no ref was issued.
				require.ErrorIs(t, err, io.ErrClosedPipe)
				requireFiles(t, dir, keyFile, s.key)
				requireFiles(t, filepath.Join(dir, s.key), configFile, proofFile, diskFile)
				_, err = h.materialize(ctx, dir, img)
				require.NoError(t, err)
			default:
				if name == "cancel" {
					require.ErrorIs(t, err, context.Canceled)
				} else {
					require.ErrorIs(t, err, io.ErrClosedPipe)
				}
				requireFiles(t, dir, keyFile)
			}
		})
	}
}

func TestCloneStagingFailureNeverPublishes(t *testing.T) {
	ctx := t.Context()
	img := image(t)
	h := fakeVM(t, nil)
	dir, dest := privateCache(t), filepath.Join(t.TempDir(), "disk")
	ref, err := h.materialize(ctx, dir, img)
	require.NoError(t, err)
	_, err = Clone(ctx, dir, ref, filepath.Join(dest, "missing"), noBoot)
	require.ErrorIs(t, err, os.ErrNotExist)
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		_, err := Clone(ctx, dir, ref, dest, func(*os.File) error {
			// Cancel after verification finishes but before prepare releases
			// the publisher. A completed copy must still be discarded.
			synctest.Wait()
			cancel()
			return nil
		})
		require.ErrorIs(t, err, context.Canceled)
		requireFiles(t, filepath.Dir(dest))
	})
	h.sync = func(*os.File) error { return io.ErrClosedPipe }
	_, err = h.clone(ctx, dir, ref, dest, noBoot)
	require.ErrorIs(t, err, io.ErrClosedPipe)
	requireFiles(t, filepath.Dir(dest))

	// An authenticated disk still cannot be published with malformed metadata.
	h = fakeVM(t, nil)
	dir = privateCache(t)
	key, err := h.cacheKey(dir, true)
	require.NoError(t, err)
	s, err := validate(ctx, img)
	require.NoError(t, err)
	s.raw = []byte("{")
	ref, err = h.build(ctx, s, dir, key)
	require.NoError(t, err)
	_, err = Clone(ctx, dir, ref, dest, noBoot)
	var invalid *json.SyntaxError
	require.ErrorAs(t, err, &invalid)
	requireFiles(t, filepath.Dir(dest))
}
