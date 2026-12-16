package rootfs

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"opensbx/internal/sandbox"
)

func TestValidateRejectsInvalidPinnedSources(t *testing.T) {
	img, _ := snapshot(t)
	for name, mutate := range map[string]func(*sandbox.Image){
		"missing content":      func(i *sandbox.Image) { i.Content = nil },
		"missing validator":    func(i *sandbox.Image) { i.Validate = nil },
		"invalid root digest":  func(i *sandbox.Image) { i.RootDigest = "invalid" },
		"manifest identity":    func(i *sandbox.Image) { i.ManifestDigest = i.ConfigDigest },
		"config identity":      func(i *sandbox.Image) { i.ConfigDigest = i.RootDigest },
		"unsupported platform": func(i *sandbox.Image) { i.Platform.OS = "windows" },
		"variant mismatch":     func(i *sandbox.Image) { i.Platform.Variant = "v9" },
	} {
		t.Run(name, func(t *testing.T) {
			bad := img
			mutate(&bad)
			_, err := validate(t.Context(), bad)
			require.Error(t, err)
		})
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := validate(ctx, img)
	require.ErrorIs(t, err, context.Canceled)
}

func TestPrivateFilesRejectUnsafeModesAndTypes(t *testing.T) {
	h := localHost()
	dir := t.TempDir()
	require.Error(t, privateDir(filepath.Join(dir, "missing")))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "loose"), []byte("x"), 0600))
	_, err := h.openPrivate(dir, "loose")
	require.ErrorContains(t, err, "cache file")
	_, err = h.readPrivate(dir, "missing", 1)
	require.Error(t, err)
	require.Error(t, h.writePrivate(dir, "loose", []byte("x")))
	require.Error(t, h.syncDir(filepath.Join(dir, "missing")))
}

func TestDiskSizeAndChunkTraversalRejectInvalidFiles(t *testing.T) {
	dir := t.TempDir()
	invalid, err := os.CreateTemp(dir, "invalid")
	require.NoError(t, err)
	_, err = diskSize(invalid)
	require.Error(t, err)
	require.NoError(t, invalid.Close())

	disk, err := os.CreateTemp(dir, "sparse")
	require.NoError(t, err)
	defer disk.Close()
	require.NoError(t, disk.Truncate(4096))
	require.NoError(t, diskChunks(t.Context(), disk, 4096, 0, 1, func(int64, []byte) error {
		return errors.New("unexpected data")
	}))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, diskChunks(ctx, disk, 4096, 0, 1, func(int64, []byte) error { return nil }), context.Canceled)
}

func TestConverterLogKeepsOnlyDiagnosticTail(t *testing.T) {
	var log converterLog
	_, err := log.Write([]byte(strings.Repeat("a", 3000)))
	require.NoError(t, err)
	_, err = log.Write([]byte(strings.Repeat("b", 2000)))
	require.NoError(t, err)
	require.Len(t, log, 4096)
	require.Equal(t, strings.Repeat("a", 2096)+strings.Repeat("b", 2000), string(log))
	_, err = log.Write([]byte(strings.Repeat("c", 5000)))
	require.NoError(t, err)
	require.Equal(t, strings.Repeat("c", 4096), string(log))
}

func TestContextReaderAndArchiveErrorPropagation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := (contextReader{ctx: ctx, r: bytes.NewReader([]byte("x"))}).Read(make([]byte, 1))
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, io.EOF, func() error {
		_, err := (contextReader{ctx: t.Context(), r: bytes.NewReader(nil)}).Read(make([]byte, 1))
		return err
	}())
}
