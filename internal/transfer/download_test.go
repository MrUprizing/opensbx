package transfer

import (
	"archive/tar"
	"bytes"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestExtractDetectsFilesystemAliases(t *testing.T) {
	for _, pair := range [][2]string{{"Docs", "docs"}, {"é", "e\u0301"}} {
		a, b := pair[0], pair[1]
		probe := t.TempDir()
		require.NoError(t, os.Mkdir(filepath.Join(probe, a), 0700))
		_, err := os.Stat(filepath.Join(probe, b))
		aliases := err == nil
		if !aliases {
			require.ErrorIs(t, err, os.ErrNotExist)
		}
		for name, entries := range map[string][]*tar.Header{
			"explicit": {
				{Name: a + "/", Typeflag: tar.TypeDir, Mode: 0700},
				regular(a+"/a", "1"),
				{Name: b + "/", Typeflag: tar.TypeDir, Mode: 0755},
				regular(b+"/b", "22"),
			},
			"implicit": {regular("parent/"+a+"/a", "1"), regular("parent/"+b+"/b", "22")},
			"mixed":    {regular(a+"/a", "1"), {Name: b + "/", Typeflag: tar.TypeDir, Mode: 0700}},
		} {
			t.Run(a+"/"+name, func(t *testing.T) {
				dir := t.TempDir()
				dst := filepath.Join(dir, "copy")
				err := extractTestArchive(bytes.NewReader(makeTar(t, entries...)), dst)
				if aliases {
					require.ErrorIs(t, err, ErrInvalidArchive)
					files, err := os.ReadDir(dir)
					require.NoError(t, err)
					require.Empty(t, files)
				} else {
					require.NoError(t, err)
					if name == "implicit" {
						dst = filepath.Join(dst, "parent")
					}
					for _, folder := range pair {
						require.DirExists(t, filepath.Join(dst, folder))
					}
					if name == "explicit" && runtime.GOOS != "windows" {
						for folder, mode := range map[string]os.FileMode{a: 0700, b: 0755} {
							info, err := os.Stat(filepath.Join(dst, folder))
							require.NoError(t, err)
							require.Equal(t, mode, info.Mode().Perm())
						}
					}
				}
			})
		}
	}
}

func TestExtractKeepsImplicitParentsOfDirectoriesPrivate(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows does not preserve POSIX directory permissions")
	}
	dst := filepath.Join(t.TempDir(), "copy")
	data := makeTar(t, &tar.Header{Name: "parent/child/", Typeflag: tar.TypeDir, Mode: 0755})
	require.NoError(t, extractTestArchive(bytes.NewReader(data), dst))
	parent, err := os.Stat(filepath.Join(dst, "parent"))
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0700), parent.Mode().Perm())
}

func TestExtractDirectoryCreationFailureDoesNotPublish(t *testing.T) {
	dir := t.TempDir()
	data := makeTar(t, regular("tree/"+strings.Repeat("x", 1024)+"/file", "x"))
	err := extractTestArchive(bytes.NewReader(data), filepath.Join(dir, "copy"))
	var pathErr *os.PathError
	require.ErrorAs(t, err, &pathErr)
	files, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Empty(t, files)
}

func TestDownloadDepthExcludesOnlyRoot(t *testing.T) {
	for _, depth := range []int{63, 64, 65} {
		t.Run(strconv.Itoa(depth), func(t *testing.T) {
			rel := strings.Repeat("a/", depth-1) + "leaf"
			data := makeTar(t, &tar.Header{Name: "root/", Typeflag: tar.TypeDir, Mode: 0755}, regular("root/"+rel, "x"))
			dir := t.TempDir()
			input, dst := filepath.Join(dir, "input.tar"), filepath.Join(dir, "copy")
			require.NoError(t, os.WriteFile(input, data, 0600))
			err := ExtractDownload(input, dst, "")
			if depth == 65 {
				require.ErrorIs(t, err, ErrInvalidArchive)
				require.NoDirExists(t, dst)
			} else {
				require.NoError(t, err)
				require.FileExists(t, filepath.Join(dst, rel))
			}
			if depth >= 64 {
				require.ErrorIs(t, NormalizeTar(bytes.NewReader(data), io.Discard), ErrInvalidArchive)
			}
		})
	}
}

func TestDownloadEntryBudgetExcludesOnlyRootDirectory(t *testing.T) {
	// A late explicit root must not cost an extra entry.
	var entries []*tar.Header
	for i := range MaxTarEntries {
		entries = append(entries, regular("tree/"+strconv.Itoa(i), ""))
	}
	entries = append(entries, &tar.Header{Name: "tree/", Typeflag: tar.TypeDir, Mode: 0755})
	dir := t.TempDir()
	src, dst := filepath.Join(dir, "file.tar"), filepath.Join(dir, "copy")
	data := makeTar(t, entries...)
	require.ErrorIs(t, NormalizeTar(bytes.NewReader(data), io.Discard), ErrInvalidArchive)
	require.NoError(t, os.WriteFile(src, data, 0600))
	require.NoError(t, ExtractDownload(src, dst, ""))
	items, err := os.ReadDir(dst)
	require.NoError(t, err)
	require.Len(t, items, MaxTarEntries)
	for _, count := range []int{9999, 10000, 10001} {
		rootFirst := []*tar.Header{entries[MaxTarEntries]}
		rootFirst = append(rootFirst, entries[:count-1]...)
		rootFirst = append(rootFirst, regular("tree/last", ""))
		err := NormalizeDownload(bytes.NewReader(makeTar(t, rootFirst...)), io.Discard, "/tree")
		if count > MaxTarEntries {
			require.ErrorIs(t, err, ErrInvalidArchive)
		} else {
			require.NoError(t, err)
		}
	}
}

func TestDownloadRelativePathBytes(t *testing.T) {
	for _, n := range []int{4095, 4096, 4097} {
		name := "folder/" + strings.Repeat(strings.Repeat("x", 127)+"/", 31) + strings.Repeat("x", n-31*128)
		data := makeTar(t, regular(name, ""))
		err := NormalizeDownload(bytes.NewReader(data), io.Discard, "/folder")
		if n > maxTarPathBytes {
			require.ErrorIs(t, err, ErrInvalidArchive)
		} else {
			require.NoError(t, err)
		}
	}
}

func TestDownloadRejectsInvalidTreesBeforePublication(t *testing.T) {
	for name, entries := range map[string][]*tar.Header{
		"missing root":     {},
		"absolute":         {regular("/abs", "")},
		"parent":           {regular("../file", "")},
		"unrequested":      {regular("C:/file", "")},
		"mixed roots":      {regular("a:b/a", ""), regular("payload/b", "")},
		"conflicting root": {regular("a:b/file", ""), regular("a:b", "")},
		"duplicate":        {regular("a:b/file", ""), regular("a:b/file", "")},
		"relative escape":  {regular("a:b/../file", "")},
		"absolute child":   {regular("a:b//file", "")},
		"drive child":      {regular("a:b/C:/file", "")},
		"backslash child":  {regular(`a:b/a\b`, "")},
		"link":             {{Name: "a:b", Typeflag: tar.TypeSymlink, Linkname: "target"}},
	} {
		t.Run(name, func(t *testing.T) {
			data := makeTar(t, entries...)
			require.ErrorIs(t, NormalizeDownload(bytes.NewReader(data), io.Discard, "/tmp/a:b"), ErrInvalidArchive)
			dir := t.TempDir()
			src := filepath.Join(dir, "input.tar")
			require.NoError(t, os.WriteFile(src, data, 0600))
			require.ErrorIs(t, ExtractDownload(src, filepath.Join(dir, "copy"), "/tmp/a:b"), ErrInvalidArchive)
			items, err := os.ReadDir(dir)
			require.NoError(t, err)
			require.Len(t, items, 1)
			require.Equal(t, "input.tar", items[0].Name())
		})
	}
}
