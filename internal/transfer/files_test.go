package transfer

import (
	"archive/tar"
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestExtractDownloadPublishesOnlyOneTree(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "input.tar")
	dest := filepath.Join(dir, "renamed")
	for _, data := range [][]byte{
		makeTar(t),
		makeTar(t, regular("one", "1"), regular("two", "2")),
		makeTar(t, regular("one", "1"))[:blockSize],
	} {
		require.NoError(t, os.WriteFile(src, data, 0600))
		require.ErrorIs(t, ExtractDownload(src, dest, ""), ErrInvalidArchive)
		items, err := os.ReadDir(dir)
		require.NoError(t, err)
		require.Len(t, items, 1)
		require.Equal(t, "input.tar", items[0].Name())
	}
	data := makeTar(t,
		regular("guest/bin/tool", "abcd"),
		&tar.Header{Name: "guest/", Typeflag: tar.TypeDir, Mode: 0755},
		&tar.Header{Name: "guest/bin/", Typeflag: tar.TypeDir, Mode: 0700},
	)
	require.NoError(t, os.WriteFile(src, data, 0600))
	require.NoError(t, ExtractDownload(src, dest, ""))
	got, err := os.ReadFile(filepath.Join(dest, "bin", "tool"))
	require.NoError(t, err)
	require.Equal(t, "xxxx", string(got))
}

func TestExtractionFilesystemErrors(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "input.tar")
	dest := filepath.Join(dir, "result")
	require.ErrorIs(t, ExtractDownload(src, dest, ""), os.ErrNotExist)
	require.ErrorIs(t, CreateTarContents(src, io.Discard), os.ErrNotExist)
	data := makeTar(t, regular("tool", "file"))
	require.NoError(t, os.WriteFile(src, data, 0600))
	require.NoError(t, os.WriteFile(dest, []byte("original"), 0600))
	require.ErrorContains(t, extractTestArchive(bytes.NewReader(data), dest), "already exists")
	got, err := os.ReadFile(dest)
	require.NoError(t, err)
	require.Equal(t, "original", string(got))

	for _, target := range []string{
		filepath.Join(dir, "missing", "result"),
		filepath.Join(dir, strings.Repeat("a", 4097)),
	} {
		require.Error(t, extractTestArchive(bytes.NewReader(data), target))
		require.Error(t, ExtractDownload(src, target, ""))
	}
	items, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Len(t, items, 2, "failed publication left temporary files")
}

func TestExtractIntoDoesNotClobberExistingFiles(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "existing")
	require.NoError(t, os.WriteFile(path, []byte("original"), 0600))
	root, err := os.OpenRoot(dir)
	require.NoError(t, err)
	defer root.Close()
	for _, entry := range []*tar.Header{
		regular("existing", "new"),
		regular("existing/child", "new"),
		{Name: "existing/child/", Typeflag: tar.TypeDir, Mode: 0700},
	} {
		var pathErr *os.PathError
		require.ErrorAs(t, extractInto(bytes.NewReader(makeTar(t, entry)), root, nil), &pathErr)
		got, err := os.ReadFile(path)
		require.NoError(t, err)
		require.Equal(t, "original", string(got))
	}
}

func TestMissingStageAndDisappearingEntry(t *testing.T) {
	dir := t.TempDir()
	stage := filepath.Join(dir, "stage")
	dst := filepath.Join(dir, "result")
	require.ErrorIs(t, extractStage(bytes.NewReader(makeTar(t)), stage, nil), os.ErrNotExist)
	require.ErrorIs(t, publishExact(stage, dst), os.ErrNotExist)
	require.NoError(t, os.Mkdir(stage, 0700))
	require.ErrorIs(t, publishEntry(filepath.Join(stage, "gone"), dst), os.ErrNotExist)
	require.NoFileExists(t, dst)
}

func TestPublicationRejectsSymlinkInStage(t *testing.T) {
	dir := t.TempDir()
	stage := filepath.Join(dir, "stage")
	dst := filepath.Join(dir, "result")
	require.NoError(t, os.Mkdir(stage, 0700))
	if err := os.Symlink("missing", filepath.Join(stage, "link")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	require.ErrorIs(t, publishExact(stage, dst), ErrInvalidArchive)
	_, err := os.Lstat(dst)
	require.ErrorIs(t, err, os.ErrNotExist)
}

func TestExtractIntoReportsLostDirectoryBeforeApplyingModes(t *testing.T) {
	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	require.NoError(t, err)
	defer root.Close()
	data := makeTar(t, &tar.Header{Name: "empty/", Typeflag: tar.TypeDir, Mode: 0755})
	src := io.MultiReader(bytes.NewReader(data), readFunc(func([]byte) (int, error) {
		require.NoError(t, os.Remove(filepath.Join(dir, "empty")))
		return 0, io.EOF
	}))
	require.ErrorIs(t, extractInto(src, root, nil), os.ErrNotExist)
}

func TestCreateTarContentsRejectsNestedSymlink(t *testing.T) {
	dir := t.TempDir()
	if err := os.Symlink("missing", filepath.Join(dir, "link")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	require.ErrorContains(t, CreateTarContents(dir, io.Discard), "unsupported source entry")
}

func TestCreateTarContentsReportsDisappearingSources(t *testing.T) {
	for _, tc := range []struct {
		name, remove string
	}{
		{"file between header and read", "a"},
		{"directory before descent", "b"},
		{"later file before stat", "c"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if tc.remove != "b" {
				require.NoError(t, os.WriteFile(filepath.Join(dir, "a"), []byte("data"), 0600))
			}
			require.NoError(t, os.Mkdir(filepath.Join(dir, "b"), 0700))
			require.NoError(t, os.WriteFile(filepath.Join(dir, "c"), nil, 0600))
			// Mutate the source synchronously as the first header is emitted.
			removed := false
			dst := writeFunc(func(p []byte) (int, error) {
				if !removed && len(p) != 0 {
					require.NoError(t, os.Remove(filepath.Join(dir, tc.remove)))
					removed = true
				}
				return len(p), nil
			})
			require.ErrorIs(t, CreateTarContents(dir, dst), os.ErrNotExist)
		})
	}
}
