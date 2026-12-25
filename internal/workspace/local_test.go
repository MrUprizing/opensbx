package workspace

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"opensbx/internal/transfer"
)

func localFile(t *testing.T, root, name, body string) string {
	t.Helper()
	file := filepath.Join(root, filepath.FromSlash(name))
	require.NoError(t, os.MkdirAll(filepath.Dir(file), 0750))
	require.NoError(t, os.WriteFile(file, []byte(body), 0751))
	return file
}

func TestLocalPreviewMatchesNormalizedArchive(t *testing.T) {
	root := t.TempDir()
	files := map[string]string{
		".gitignore":    "\ufeff*.log\r\n/root.txt\nignored/\n!ignored/keep\n!.env*\n!**/api.key\n!node_modules/\n",
		"a/.gitignore":  "!allowed.log\n/hidden\n*.tmp\n",
		"a/allowed.log": "restored",
		"a/root.txt":    "nested",
		"a/sub/hidden":  "not anchored here",
		"b/test.tmp":    "sibling",
		"bin/run":       "#!/bin/sh\nexit 42\n",
		"résumé.md":     "hello",
	}
	for name, body := range files {
		localFile(t, root, name, body)
	}
	for _, name := range []string{
		"root.txt", "ignored/keep", "ignored/drop", "a/hidden", "a/other.tmp", "b/allowed.log",
		".env.local", "a/api.key", "a/node_modules/pkg/file", ".git/hooks/pre-commit",
	} {
		localFile(t, root, name, "never copy")
	}
	require.NoError(t, os.Mkdir(filepath.Join(root, "empty"), 0700))
	preview, err := Local(t.Context(), root, nil)
	require.NoError(t, err)
	archive, err := os.CreateTemp(filepath.Join(root, "a"), "project-*.tar")
	require.NoError(t, err)
	defer archive.Close()
	report, err := Local(t.Context(), root, archive)
	require.NoError(t, err)
	require.Equal(t, preview, report)
	require.Equal(t, len(files), report.Files)
	require.Equal(t, 5, report.Directories)
	require.Equal(t, 9, report.Excluded)
	var total int64
	for _, body := range files {
		total += int64(len(body))
	}
	require.Equal(t, total, report.Bytes)
	_, err = archive.Seek(0, io.SeekStart)
	require.NoError(t, err)
	var normalized bytes.Buffer
	require.NoError(t, transfer.NormalizeTar(archive, &normalized))
	tr := tar.NewReader(&normalized)
	var paths []string
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		require.NoError(t, err)
		name := strings.TrimSuffix(h.Name, "/")
		paths = append(paths, name)
		info, err := os.Stat(filepath.Join(root, name))
		require.NoError(t, err)
		require.Equal(t, int64(info.Mode().Perm()), h.Mode)
		require.Zero(t, h.Uid)
		require.Zero(t, h.Gid)
		require.Empty(t, h.Linkname)
		if info.IsDir() {
			require.Equal(t, byte(tar.TypeDir), h.Typeflag)
			continue
		}
		data, err := io.ReadAll(tr)
		require.NoError(t, err)
		require.Contains(t, files, name)
		require.Equal(t, files[name], string(data))
	}
	require.Equal(t, report.Paths, paths)
	require.Len(t, paths, len(files)+report.Directories)
	require.Contains(t, paths, "empty")
}

func TestLocalRejectsUnsafeRootsAndEntries(t *testing.T) {
	root := t.TempDir()
	file := localFile(t, root, "file", "data")
	key := localFile(t, root, ".ssh/id_rsa", "secret")
	for _, bad := range []string{"", file, filepath.Dir(key), filepath.Join(root, "missing")} {
		_, err := Local(t.Context(), bad, nil)
		require.Error(t, err)
	}
	archive, err := os.CreateTemp(root, "temp")
	require.NoError(t, err)
	require.NoError(t, archive.Close())
	_, err = Local(t.Context(), root, archive)
	require.ErrorIs(t, err, os.ErrClosed)
	localFile(t, root, ".gitignore", strings.Repeat("a", maxIgnoreBytes+1))
	_, err = Local(t.Context(), root, nil)
	require.ErrorContains(t, err, ".gitignore")
	if runtime.GOOS != "windows" {
		for _, name := range []string{`..\file`, "C:drive"} {
			dir := t.TempDir()
			localFile(t, dir, name, "data")
			_, err := Local(t.Context(), dir, nil)
			require.Error(t, err)
		}
	}
	if runtime.GOOS == "linux" {
		dir := t.TempDir()
		localFile(t, dir, "a\xffb", "data")
		_, err = Local(t.Context(), dir, nil)
		require.Error(t, err)
	}
}

func TestLocalRejectsLinksIncludingIgnoreRules(t *testing.T) {
	for _, name := range []string{"regular", ".gitignore"} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			secret := localFile(t, root, ".env", "private data")
			link := filepath.Join(root, name)
			require.NoError(t, os.Link(secret, link))
			_, err := Local(t.Context(), root, nil)
			require.ErrorContains(t, err, "hard links")
			require.NoError(t, os.Remove(link))
			if err := os.Symlink(secret, link); err != nil {
				t.Skipf("symlinks unavailable: %v", err)
			}
			var out bytes.Buffer
			_, err = Local(t.Context(), root, &out)
			require.Error(t, err)
			require.NotContains(t, out.String(), "private data")
		})
	}
	root := t.TempDir()
	link := filepath.Join(t.TempDir(), "project")
	if err := os.Symlink(root, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	_, err := Local(t.Context(), link+string(os.PathSeparator), nil)
	require.Error(t, err)
}

func TestLocalSpecialFilesAreRejectedUnlessIgnored(t *testing.T) {
	root := t.TempDir()
	t.Chdir(root) // Keep the socket name below the platform's path limit.
	sock, err := net.Listen("unix", "sock")
	if err != nil {
		t.Skipf("unix sockets unavailable: %v", err)
	}
	defer sock.Close()
	_, err = Local(t.Context(), root, nil)
	require.Error(t, err)
	localFile(t, root, ".gitignore", "sock\n.gitignore\n")
	var dst bytes.Buffer
	report, err := Local(t.Context(), root, &dst)
	require.NoError(t, err)
	require.Equal(t, Report{Paths: []string{}, Excluded: 2}, report)
	require.NoError(t, transfer.NormalizeTar(&dst, io.Discard))
}

type localWriteFunc func([]byte) (int, error)

func (f localWriteFunc) Write(p []byte) (int, error) { return f(p) }

func TestLocalPinsSourcesAgainstSwaps(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows holds open entries against rename")
	}
	for _, dir := range []bool{false, true} {
		for _, alreadyOpen := range []bool{false, true} {
			root := t.TempDir()
			if !alreadyOpen {
				localFile(t, root, "a", "first")
			}
			name := "later"
			if dir {
				name += "/file"
			}
			localFile(t, root, name, "public")
			localFile(t, root, ".env-"+name, "secret")
			target := filepath.Join(root, "later")
			var out bytes.Buffer
			swapped := false
			_, err := Local(t.Context(), root, localWriteFunc(func(p []byte) (int, error) {
				if !swapped && len(p) != 0 {
					require.NoError(t, os.Rename(target, target+".old"))
					require.NoError(t, os.Symlink(".env-later", target))
					swapped = true
				}
				return out.Write(p)
			}))
			require.True(t, swapped)
			require.NotContains(t, out.String(), "secret")
			if alreadyOpen {
				require.NoError(t, err)
				require.Contains(t, out.String(), "public")
			} else {
				require.Error(t, err)
			}
		}
	}
}

func TestLocalRejectsDisappearingSources(t *testing.T) {
	for _, isDir := range []bool{false, true} {
		root := t.TempDir()
		localFile(t, root, "a", "first")
		target := filepath.Join(root, "b")
		if isDir {
			require.NoError(t, os.Mkdir(target, 0700))
		} else {
			localFile(t, root, "b", "second")
		}
		removed := false
		_, err := Local(t.Context(), root, localWriteFunc(func(p []byte) (int, error) {
			if !removed {
				require.NoError(t, os.Remove(target))
				removed = true
			}
			return len(p), nil
		}))
		require.ErrorIs(t, err, os.ErrNotExist)
	}
}

func TestLocalEntryBudgetIncludesDirectories(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "sub")
	require.NoError(t, os.Mkdir(dir, 0700))
	for i := range transfer.MaxTarEntries - 1 {
		require.NoError(t, os.WriteFile(filepath.Join(dir, strconv.Itoa(i)), nil, 0600))
	}
	report, err := Local(t.Context(), root, nil)
	require.NoError(t, err)
	require.Len(t, report.Paths, transfer.MaxTarEntries)
	localFile(t, dir, "extra", "")
	_, err = Local(t.Context(), root, nil)
	require.ErrorIs(t, err, transfer.ErrInvalidArchive)
}

func TestLocalTransferLimits(t *testing.T) {
	root := t.TempDir()
	large := localFile(t, root, "large", "")
	// One header plus the two end blocks leave exactly this much payload.
	require.NoError(t, os.Truncate(large, transfer.MaxTransferBytes-1536))
	report, err := Local(t.Context(), root, nil)
	require.NoError(t, err)
	require.Equal(t, int64(transfer.MaxTransferBytes-1536), report.Bytes)
	for _, size := range []int64{transfer.MaxTransferBytes - 1535, transfer.MaxTransferBytes + 1} {
		require.NoError(t, os.Truncate(large, size))
		for _, dst := range []io.Writer{nil, io.Discard} {
			_, err = Local(t.Context(), root, dst)
			require.ErrorIs(t, err, transfer.ErrInvalidArchive)
		}
	}
	dir := t.TempDir()
	localFile(t, dir, strings.Repeat("a/", 64)+"file", "")
	_, err = Local(t.Context(), dir, nil)
	require.ErrorIs(t, err, transfer.ErrInvalidArchive)
}

func TestLocalCancellationAndWriteFailures(t *testing.T) {
	root := t.TempDir()
	localFile(t, root, "file", strings.Repeat("a", 65536))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	_, err := Local(ctx, root, localWriteFunc(func(p []byte) (int, error) {
		cancel()
		return len(p), nil
	}))
	require.ErrorIs(t, err, context.Canceled)
	_, err = Local(ctx, root, nil)
	require.ErrorIs(t, err, context.Canceled)
	fail := errors.New("output failed")
	for _, dir := range []string{root, t.TempDir()} {
		_, err = Local(t.Context(), dir, localWriteFunc(func([]byte) (int, error) { return 0, fail }))
		require.ErrorIs(t, err, fail)
	}
	for _, names := range [][]string{{"a"}, {"a", "b"}, {"a/file"}} {
		dir := t.TempDir()
		for _, name := range names {
			localFile(t, dir, name, "")
		}
		ctx, cancel := context.WithCancel(t.Context())
		_, err := Local(ctx, dir, localWriteFunc(func(p []byte) (int, error) {
			cancel()
			return len(p), nil
		}))
		cancel()
		require.ErrorIs(t, err, context.Canceled)
	}
}

func TestLocalDoesNotChangeFilePush(t *testing.T) {
	root := t.TempDir()
	localFile(t, root, ".env", "explicit")
	localFile(t, root, "vendor/file", "dependency")
	var dst bytes.Buffer
	require.NoError(t, transfer.CreateTarContents(root, &dst))
	tr := tar.NewReader(&dst)
	var paths []string
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		require.NoError(t, err)
		paths = append(paths, h.Name)
	}
	require.Equal(t, []string{".env", "vendor/", "vendor/file"}, paths)
}
