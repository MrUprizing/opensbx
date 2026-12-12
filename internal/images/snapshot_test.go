package images

import (
	"archive/tar"
	"bytes"
	"io"
	"testing"

	"opensbx/internal/sandbox"

	"github.com/stretchr/testify/require"
)

func TestRejectAmbiguousRootFS(t *testing.T) {
	for _, entry := range []tar.Header{
		{Name: "/absolute"}, {Name: "a/../escape"}, {Name: "dir/.wh.remove"}, {Name: ".wh.dir/file"},
		{Name: "x", Typeflag: tar.TypeLink, Linkname: "../outside"},
		{Name: "device", Typeflag: tar.TypeChar},
	} {
		var b bytes.Buffer
		w := tar.NewWriter(&b)
		require.NoError(t, w.WriteHeader(&entry))
		require.NoError(t, w.Close())
		require.Error(t, repackRootFS(&b, io.Discard), entry.Name)
	}
	var b bytes.Buffer
	w := tar.NewWriter(&b)
	require.NoError(t, w.WriteHeader(&tar.Header{Name: "valid"}))
	require.NoError(t, w.Close())
	require.Error(t, repackRootFS(bytes.NewReader(b.Bytes()[:512]), io.Discard))
	b.WriteString("another archive")
	require.Error(t, repackRootFS(&b, io.Discard))
}

func TestSnapshotRejectsOversizedEntryBeforeReadingPayload(t *testing.T) {
	var b bytes.Buffer
	w := tar.NewWriter(&b)
	require.NoError(t, w.WriteHeader(&tar.Header{Name: "oversized", Size: MaxSnapshotBytes + 1}))
	require.ErrorIs(t, repackRootFS(&b, io.Discard), sandbox.ErrSnapshotTooLarge)
}
