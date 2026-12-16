//go:build linux

package rootfs

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"opensbx/internal/images"
	"opensbx/internal/sandbox"
)

func tempFile(t *testing.T, dir string) *os.File {
	t.Helper()
	f, err := os.CreateTemp(dir, "file-*")
	require.NoError(t, err)
	t.Cleanup(func() { f.Close() })
	return f
}

func requireFiles(t *testing.T, dir string, want ...string) {
	t.Helper()
	files, err := os.ReadDir(dir)
	require.NoError(t, err)
	var names []string
	for _, f := range files {
		names = append(names, f.Name())
	}
	require.ElementsMatch(t, want, names)
}

func failTemp(pattern string, closed bool) func(string, string) (*os.File, error) {
	return func(dir, name string) (*os.File, error) {
		if name == pattern && !closed {
			return nil, io.ErrClosedPipe
		}
		f, err := os.CreateTemp(dir, name)
		if name == pattern && err == nil {
			err = f.Close()
		}
		return f, err
	}
}

func TestConverterRejectsPrivilegeAndUntrustedKitBeforeExec(t *testing.T) {
	h := localHost()
	h.run = func(*exec.Cmd) error { t.Fatal("unexpected converter invocation"); return nil }
	h.checkKit = func() error { return os.ErrPermission }
	h.euid = func() int { return 0 }
	require.ErrorContains(t, h.launchConverter(t.Context(), "unused"), "unprivileged")
	h.euid = func() int { return 1000 }
	require.ErrorIs(t, h.launchConverter(t.Context(), "unused"), os.ErrPermission)
}

func TestFormatRejectsInvalidGeometryAndSuperblock(t *testing.T) {
	stage := t.TempDir()
	disk := tempFile(t, stage)
	h := fakeVM(t, nil)
	h.run = func(*exec.Cmd) error { t.Fatal("unexpected formatter invocation"); return nil }
	require.ErrorContains(t, h.format(t.Context(), &tree{size: maxDiskBytes}, nil, disk), "exceeds limit")
	closed := tempFile(t, stage)
	require.NoError(t, closed.Close())
	require.ErrorIs(t, h.format(t.Context(), &tree{}, nil, closed), os.ErrClosed)

	files := &tree{size: 1, entries: 3}
	h.run = func(cmd *exec.Cmd) error {
		require.Equal(t, []string{"mke2fs", "-q", "-F", "-t", "ext4", "-b", "4096", "-m", "0",
			"-N", "32771", "-E", "lazy_journal_init=1", "--", disk.Name()}, cmd.Args)
		size, err := diskSize(disk)
		require.NoError(t, err)
		require.Equal(t, int64(512<<20+4*4096), size)
		return disk.Truncate(4096)
	}
	require.ErrorContains(t, h.format(t.Context(), files, nil, disk), "changed the requested disk size")
	h.run = func(*exec.Cmd) error { return nil }
	require.ErrorContains(t, h.format(t.Context(), files, nil, disk), "ext4 superblock")
	writeOnly, err := os.OpenFile(disk.Name(), os.O_WRONLY, 0)
	require.NoError(t, err)
	defer writeOnly.Close()
	require.ErrorContains(t, h.format(t.Context(), files, nil, writeOnly), "read")
}

func TestFormatCleansUpIncompleteImport(t *testing.T) {
	for _, tc := range []struct {
		name string
		want error
	}{
		{"create", io.ErrClosedPipe},
		{"archive", context.Canceled},
		{"flush", os.ErrClosed},
		{"spool close", os.ErrClosed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			disk, spool := tempFile(t, dir), tempFile(t, dir)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			h := fakeVM(t, nil)
			switch tc.name {
			case "create", "flush":
				h.createTemp = failTemp(".import-*", tc.name == "flush")
			case "archive":
				cancel()
			case "spool close":
				require.NoError(t, spool.Close())
			}
			files, err := (&source{}).unpack(t.Context(), io.Discard)
			require.NoError(t, err)
			require.ErrorIs(t, h.format(ctx, files, spool, disk), tc.want)
			requireFiles(t, dir, filepath.Base(disk.Name()), filepath.Base(spool.Name()))
		})
	}
}

func TestExportStagingFailuresCleanUp(t *testing.T) {
	dir := t.TempDir()
	disk := filepath.Join(dir, "disk")
	require.ErrorIs(t, Export(t.Context(), disk, io.Discard), os.ErrNotExist)
	require.NoError(t, os.WriteFile(disk, nil, 0600))
	require.ErrorContains(t, Export(t.Context(), disk, io.Discard), "disk size")
	require.NoError(t, os.Truncate(disk, 4096))
	for _, tc := range []struct {
		name, pattern string
		want          error
	}{
		{"open disk", "", os.ErrPermission},
		{"create stage", "", os.ErrPermission},
		{"create clone", ".disk-*", io.ErrClosedPipe},
		{"create archive", ".tar-*", io.ErrClosedPipe},
		{"size archive", ".tar-*", os.ErrClosed},
		{"create result", ".result-*", io.ErrClosedPipe},
		{"size result", ".result-*", os.ErrClosed},
		{"create config", ".vm-*", io.ErrClosedPipe},
		{"write config", ".vm-*", os.ErrClosed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := fakeVM(t, []byte{})
			switch tc.name {
			case "open disk":
				h.openFile = func(string, int, os.FileMode) (*os.File, error) { return nil, os.ErrPermission }
			case "create stage":
				h.mkdirTemp = func(string, string) (string, error) { return "", os.ErrPermission }
			default:
				h.createTemp = failTemp(tc.pattern, tc.want == os.ErrClosed)
			}
			require.ErrorIs(t, h.export(t.Context(), disk, io.Discard), tc.want)
			requireFiles(t, dir, "disk")
		})
	}
}

func TestConversionCompletionAndCancellation(t *testing.T) {
	dir := t.TempDir()
	disk := filepath.Join(dir, "disk")
	require.NoError(t, os.WriteFile(disk, make([]byte, 4096), 0600))
	for _, tc := range []struct {
		name, status, message string
		want                  error
	}{
		{"misaligned", "ok 1025\n", "invalid conversion archive length", nil},
		{"short", "ok 512\n", "invalid conversion archive length", nil},
		{"overflow", fmt.Sprintf("ok %d\n", images.MaxSnapshotBytes+512), "", sandbox.ErrSnapshotTooLarge},
		{"malformed", "ok abc\n", "did not complete", nil},
		{"truncated", "", "", io.EOF},
		{"canceled", "", "", context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			h := fakeVM(t, nil)
			var result *os.File
			h.createTemp = func(dir, pattern string) (*os.File, error) {
				f, err := os.CreateTemp(dir, pattern)
				if pattern == ".result-*" {
					result = f
				}
				return f, err
			}
			h.run = func(*exec.Cmd) error {
				switch tc.name {
				case "canceled":
					cancel()
					return io.ErrClosedPipe
				case "truncated":
					return result.Truncate(0)
				}
				_, err := result.WriteString(tc.status)
				return err
			}
			var out bytes.Buffer
			err := h.export(ctx, disk, &out)
			if tc.want != nil {
				require.ErrorIs(t, err, tc.want)
			} else {
				require.ErrorContains(t, err, tc.message)
			}
			require.Empty(t, out.Bytes())
			requireFiles(t, dir, "disk")
			_, err = result.Stat()
			require.ErrorIs(t, err, os.ErrClosed)
		})
	}
}

func TestCopyDiskReflinkAndSparseFallback(t *testing.T) {
	dir := t.TempDir()
	src, dst := tempFile(t, dir), tempFile(t, dir)
	require.NoError(t, src.Truncate(4096))
	_, err := src.WriteString("data")
	require.NoError(t, err)
	h := localHost()
	h.reflink = func(dst, src *os.File) bool {
		_, err := io.Copy(dst, io.NewSectionReader(src, 0, 4096))
		require.NoError(t, err)
		return true
	}
	require.NoError(t, h.copyDisk(t.Context(), dst, src))
	got, err := os.ReadFile(dst.Name())
	require.NoError(t, err)
	require.Len(t, got, 4096)
	require.Equal(t, "data", string(got[:4]))
	h.reflink = func(*os.File, *os.File) bool { return false }
	fallback := tempFile(t, dir)
	require.NoError(t, h.copyDisk(t.Context(), fallback, src))
	copied, err := os.ReadFile(fallback.Name())
	require.NoError(t, err)
	require.Equal(t, got, copied)
	require.NoError(t, dst.Close())
	require.ErrorIs(t, h.copyDisk(t.Context(), dst, src), os.ErrClosed)
}

func TestDiskChunkReadAndVisitFailures(t *testing.T) {
	disk := tempFile(t, t.TempDir())
	require.NoError(t, disk.Truncate(4096))
	_, err := disk.WriteString("data")
	require.NoError(t, err)
	visit := func(int64, []byte) error { return io.ErrClosedPipe }
	require.ErrorIs(t, diskChunks(t.Context(), disk, 4096, 0, 1, visit), io.ErrClosedPipe)
	require.ErrorIs(t, diskChunks(t.Context(), disk, 8192, 0, 1, visit), io.EOF)
	require.ErrorContains(t, diskChunks(t.Context(), disk, 4096, 0, 1, func(int64, []byte) error {
		return disk.Truncate(8192)
	}), "size changed")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = seal(ctx, nil, "id", nil, disk)
	require.ErrorIs(t, err, context.Canceled)
	require.NoError(t, disk.Close())
	require.Error(t, diskChunks(t.Context(), disk, 4096, 0, 1, visit))
	_, err = seal(t.Context(), nil, "id", nil, disk)
	require.ErrorIs(t, err, os.ErrClosed)
}
