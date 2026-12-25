package transfer

import (
	"archive/tar"
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
)

// Exercise archive validation independently of the guest download label.
func extractTestArchive(src io.Reader, destination string) error {
	stage, err := os.MkdirTemp(filepath.Dir(destination), ".opensbx-transfer-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(stage)
	if err := extractStage(src, stage, nil); err != nil {
		return err
	}
	return publishEntry(stage, destination)
}

func makeTar(t *testing.T, entries ...*tar.Header) []byte {
	t.Helper()
	var b bytes.Buffer
	w := tar.NewWriter(&b)
	for _, h := range entries {
		if err := w.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if h.Typeflag == tar.TypeReg {
			if _, err := io.WriteString(w, strings.Repeat("x", int(h.Size))); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func regular(name, contents string) *tar.Header {
	return &tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: 0751, Size: int64(len(contents))}
}

func TestNormalizeTarProducesSafeArchiveAndPreservesExecutableBits(t *testing.T) {
	input := makeTar(t,
		&tar.Header{Name: "bin/", Typeflag: tar.TypeDir, Mode: 0755},
		regular("bin/tool", "hello"),
	)
	var normalized bytes.Buffer
	if err := NormalizeTar(bytes.NewReader(input), &normalized); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	destination := filepath.Join(root, "tree")
	if err := extractTestArchive(bytes.NewReader(normalized.Bytes()), destination); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(destination, "bin", "tool"))
	if err != nil || string(data) != "xxxxx" {
		t.Fatalf("file contents = %q, err=%v", data, err)
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(filepath.Join(destination, "bin", "tool"))
		if err != nil {
			t.Fatal(err)
		}
		if got := info.Mode().Perm() & 0111; got != 0111 {
			t.Fatalf("executable bits = %04o", got)
		}
	}
}

func TestExtractTarDefersDirectoryModesUntilContentsAreWritten(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows does not preserve POSIX directory permissions")
	}
	input := makeTar(t,
		&tar.Header{Name: "locked/", Typeflag: tar.TypeDir, Mode: 0500},
		regular("locked/tool", "x"),
	)
	destination := filepath.Join(t.TempDir(), "tree")
	if err := extractTestArchive(bytes.NewReader(input), destination); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(filepath.Join(destination, "locked"))
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0500 {
		t.Fatalf("directory mode = %04o, want 0500", got)
	}
	if err := os.Chmod(filepath.Join(destination, "locked"), 0700); err != nil {
		t.Fatal(err)
	}
}

func TestNormalizeTarRejectsUnsafePathsAndConflicts(t *testing.T) {
	tests := []struct {
		name    string
		entries []*tar.Header
	}{
		{"parent segment in middle", []*tar.Header{regular("safe/../escape", "x")}},
		{"drive path", []*tar.Header{regular("C:/escape", "x")}},
		{"absolute path", []*tar.Header{regular("/escape", "x")}},
		{"too deep", []*tar.Header{regular(strings.Repeat("a/", maxTarDepth)+"leaf", "x")}},
		{"too long", []*tar.Header{regular(strings.Repeat("a", maxTarPathBytes+1), "x")}},
		{"duplicate", []*tar.Header{regular("same", "x"), regular("same", "y")}},
		{"file then child", []*tar.Header{regular("node", "x"), regular("node/child", "y")}},
		{"child then file", []*tar.Header{regular("node/child", "x"), regular("node", "y")}},
		{"link", []*tar.Header{{Name: "link", Typeflag: tar.TypeSymlink, Linkname: "target"}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			data := makeTar(t, tt.entries...)
			var output bytes.Buffer
			if err := NormalizeTar(bytes.NewReader(data), &output); !errors.Is(err, ErrInvalidArchive) {
				t.Fatalf("expected invalid archive, got %v", err)
			}
		})
	}
}

func TestNormalizeTarRejectsTruncationAndTrailingData(t *testing.T) {
	valid := makeTar(t, regular("file", "content"))
	var zeroBody bytes.Buffer
	zeroWriter := tar.NewWriter(&zeroBody)
	if err := zeroWriter.WriteHeader(&tar.Header{Name: "zero", Typeflag: tar.TypeReg, Mode: 0600, Size: 2048}); err != nil {
		t.Fatal(err)
	}
	if _, err := zeroWriter.Write(make([]byte, 2048)); err != nil {
		t.Fatal(err)
	}
	if err := zeroWriter.Close(); err != nil {
		t.Fatal(err)
	}
	for name, data := range map[string][]byte{
		"missing end blocks":          valid[:len(valid)-1024],
		"missing markers after zeros": zeroBody.Bytes()[:len(zeroBody.Bytes())-1024],
		"partial end block":           valid[:len(valid)-1],
		"nonzero trailer":             append(append([]byte(nil), valid...), 1),
	} {
		t.Run(name, func(t *testing.T) {
			if err := NormalizeTar(bytes.NewReader(data), io.Discard); !errors.Is(err, ErrInvalidArchive) {
				t.Fatalf("expected invalid archive, got %v", err)
			}
		})
	}
}

func TestNormalizeTarEntryLimitIsInclusive(t *testing.T) {
	for _, count := range []int{MaxTarEntries, MaxTarEntries + 1} {
		t.Run(strconv.Itoa(count), func(t *testing.T) {
			var input bytes.Buffer
			w := tar.NewWriter(&input)
			for i := 0; i < count; i++ {
				if err := w.WriteHeader(&tar.Header{Name: filepath.ToSlash(filepath.Join("dir", strconv.Itoa(i))), Typeflag: tar.TypeDir, Mode: 0755}); err != nil {
					t.Fatal(err)
				}
			}
			if err := w.Close(); err != nil {
				t.Fatal(err)
			}
			err := NormalizeTar(bytes.NewReader(input.Bytes()), io.Discard)
			if count == MaxTarEntries && err != nil {
				t.Fatalf("accepted limit rejected: %v", err)
			}
			if count > MaxTarEntries && !errors.Is(err, ErrInvalidArchive) {
				t.Fatalf("over-limit archive accepted: %v", err)
			}
		})
	}
}

func TestCreateTarContentsRejectsSymlinksAndBoundsBeforeWriting(t *testing.T) {
	root := t.TempDir()
	link := filepath.Join(root, "link")
	if err := os.Symlink("missing", link); err == nil {
		if err := CreateTarContents(link, io.Discard); err == nil {
			t.Fatal("symlink root accepted")
		}
	}
	large := filepath.Join(root, "large")
	if err := os.WriteFile(large, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(large, MaxTransferBytes+1); err != nil {
		t.Skipf("cannot create sparse test file: %v", err)
	}
	var output bytes.Buffer
	if err := CreateTarContents(large, &output); !errors.Is(err, ErrInvalidArchive) {
		t.Fatalf("expected size rejection, got %v", err)
	}
	if output.Len() != 0 {
		t.Fatalf("wrote %d bytes before rejecting oversized source", output.Len())
	}
}

func TestCreateTarContentsArchivesDirectoryContents(t *testing.T) {
	source := filepath.Join(t.TempDir(), "source")
	if err := os.Mkdir(source, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(source, "bin"), 0755); err != nil {
		t.Fatal(err)
	}
	tool := filepath.Join(source, "bin", "tool")
	if err := os.WriteFile(tool, []byte("binary"), 0751); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" {
		if err := os.Chmod(tool, 0751); err != nil {
			t.Fatal(err)
		}
	}
	var archive bytes.Buffer
	if err := CreateTarContents(source, &archive); err != nil {
		t.Fatal(err)
	}
	destination := filepath.Join(t.TempDir(), "result")
	if err := extractTestArchive(bytes.NewReader(archive.Bytes()), destination); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(destination, "bin", "tool"))
	if err != nil || string(data) != "binary" {
		t.Fatalf("data=%q err=%v", data, err)
	}
}

func TestExtractDownloadUsesExactFileDestination(t *testing.T) {
	root := t.TempDir()
	archivePath := filepath.Join(root, "source.tar")
	if err := os.WriteFile(archivePath, makeTar(t, regular("guest-name", "payload")), 0600); err != nil {
		t.Fatal(err)
	}
	destination := filepath.Join(root, "chosen-name")
	if err := ExtractDownload(archivePath, destination, ""); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(destination)
	if err != nil || string(data) != "xxxxxxx" {
		t.Fatalf("data=%q err=%v", data, err)
	}
	if err := ExtractDownload(archivePath, destination, ""); err == nil {
		t.Fatal("existing destination overwritten")
	}
}

func FuzzValidateTarPath(f *testing.F) {
	for _, seed := range []string{"safe/path", "../escape", "safe/../escape", "C:/windows", `a\b`, "", "a/./b", strings.Repeat("a/", maxTarDepth) + "x"} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, name string) {
		clean, err := ValidateTarPath(name)
		if err != nil {
			return
		}
		if clean != name || strings.Contains(name, `\`) || strings.HasPrefix(name, "/") {
			t.Fatalf("unsafe path accepted: %q -> %q", name, clean)
		}
		for _, segment := range strings.Split(name, "/") {
			if segment == ".." {
				t.Fatalf("parent segment accepted: %q", name)
			}
		}
	})
}
