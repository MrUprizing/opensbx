//go:build darwin || linux

package images

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/types"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func TestImportRejectsNonSeekableArchiveAndCleansStage(t *testing.T) {
	s, err := Open(t.TempDir())
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "archive.fifo")
	require.NoError(t, unix.Mkfifo(path, 0600))
	// Keep both ends open so the reader can inspect the gzip signature.
	f, err := os.OpenFile(path, os.O_RDWR|unix.O_NONBLOCK, 0)
	require.NoError(t, err)
	defer f.Close()
	_, err = f.Write([]byte{0x1f, 0x8b})
	require.NoError(t, err)
	err = s.Import(t.Context(), path, fixtureRef, v1.Platform{})
	require.ErrorIs(t, err, unix.ESPIPE)
	requireNoStaging(t, s.dir)
}

func TestBlobPermissionsPreventValidationAndSnapshotWrites(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can bypass file permissions")
	}
	dir := t.TempDir()
	blobs := filepath.Join(dir, "blobs", "sha256")
	require.NoError(t, os.MkdirAll(blobs, 0700))
	d := storeBlob(t, dir, inlineBlob([]byte("private"), types.OCILayer))
	path, err := blobPath(dir, d.Digest)
	require.NoError(t, err)
	require.NoError(t, os.Chmod(path, 0000))
	_, err = validateGraph(dir, d, 0, map[string]bool{})
	require.ErrorIs(t, err, os.ErrPermission)
	require.NoError(t, os.Chmod(blobs, 0500))
	defer os.Chmod(blobs, 0700)
	digest, err := WriteSnapshot(t.Context(), dir, &v1.ConfigFile{}, bytes.NewReader(snapshotRootFS(t)))
	require.ErrorIs(t, err, os.ErrPermission)
	require.Empty(t, digest)
	requireNoStaging(t, blobs)
}
