//go:build unix

package testsupport

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
)

func TestWriteLayoutRejectsDanglingEntry(t *testing.T) {
	dir := t.TempDir()
	// A disappearing source must not be silently archived as an empty file.
	if err := os.Symlink("missing", filepath.Join(dir, "broken")); err != nil {
		t.Fatal(err)
	}
	if err := writeLayout(io.Discard, dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("dangling layout entry: got %v", err)
	}
}
