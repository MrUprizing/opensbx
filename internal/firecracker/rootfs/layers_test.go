//go:build linux

package rootfs

import (
	"archive/tar"
	"bytes"
	"context"
	"io"
	"strings"
	"testing"

	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/static"
	"github.com/google/go-containerregistry/pkg/v1/types"
	"github.com/klauspost/compress/zstd"
	"github.com/stretchr/testify/require"

	"opensbx/internal/images"
	"opensbx/internal/sandbox"
)

func archive(t *testing.T, headers ...tar.Header) []byte {
	t.Helper()
	var b bytes.Buffer
	tw := tar.NewWriter(&b)
	for _, h := range headers {
		require.NoError(t, tw.WriteHeader(&h))
		if h.Size > 0 {
			_, err := tw.Write(bytes.Repeat([]byte("x"), int(h.Size)))
			require.NoError(t, err)
		}
	}
	require.NoError(t, tw.Close())
	return b.Bytes()
}

func image(t *testing.T, layers ...[]byte) sandbox.Image {
	t.Helper()
	img := empty.Image
	for _, data := range layers {
		var err error
		img, err = mutate.AppendLayers(img, static.NewLayer(data, types.OCIUncompressedLayer))
		require.NoError(t, err)
	}
	cfg, err := img.ConfigFile()
	require.NoError(t, err)
	cfg.OS, cfg.Architecture = "linux", "amd64"
	cfg.Config.User = "1234:2345"
	img, err = mutate.ConfigFile(img, cfg)
	require.NoError(t, err)
	m, err := img.Digest()
	require.NoError(t, err)
	c, err := img.ConfigName()
	require.NoError(t, err)
	return sandbox.Image{
		Content: img, Validate: func(context.Context) error { return nil },
		RootDigest: m.String(), ManifestDigest: m.String(), ConfigDigest: c.String(),
		Platform: sandbox.Platform{OS: cfg.OS, Architecture: cfg.Architecture},
	}
}

func TestMergePreservesInodesAndAppliesWhiteoutsBeforeNewFiles(t *testing.T) {
	base := archive(t,
		tar.Header{Name: "./etc/", Typeflag: tar.TypeDir, Mode: 01770, Uid: 88},
		tar.Header{Name: "etc/remove", Typeflag: tar.TypeReg, Size: 12},
		tar.Header{Name: "bin/a", Typeflag: tar.TypeReg, Mode: 04755, Uid: 70000, Gid: 80000, Size: 5, PAXRecords: map[string]string{"SCHILY.xattr.security.capability": "abc\x00", "SCHILY.xattr.user.untrusted": "drop"}},
		tar.Header{Name: "bin/b", Typeflag: tar.TypeLink, Linkname: "./bin/a"},
		tar.Header{Name: "bin/c", Typeflag: tar.TypeLink, Linkname: "bin/a"},
		tar.Header{Name: "var/d", Typeflag: tar.TypeReg},
		tar.Header{Name: "cache/old/file", Typeflag: tar.TypeReg},
	)
	top := archive(t,
		tar.Header{Name: "etc/new", Typeflag: tar.TypeReg, Size: 1},
		tar.Header{Name: "etc/.wh..wh..opq", Typeflag: tar.TypeReg},
		tar.Header{Name: "bin/a", Typeflag: tar.TypeSymlink, Linkname: "/bin/b"},
		tar.Header{Name: "bin/.wh.a", Typeflag: tar.TypeReg},
		tar.Header{Name: "var/d", Typeflag: tar.TypeDir, Mode: 0755},
		tar.Header{Name: "var/d/n", Typeflag: tar.TypeReg},
		tar.Header{Name: "cache/.wh.old", Typeflag: tar.TypeReg},
	)
	s, err := validate(t.Context(), image(t, base, top))
	require.NoError(t, err)
	var spool, out bytes.Buffer
	tree, err := s.unpack(t.Context(), &spool)
	require.NoError(t, err)
	require.NoError(t, tree.archive(t.Context(), bytes.NewReader(spool.Bytes()), &out))
	tr := tar.NewReader(&out)
	files := map[string]*tar.Header{}
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		require.NoError(t, err)
		files[h.Name] = h
		if h.Name == "bin/b" {
			b, err := io.ReadAll(tr)
			require.NoError(t, err)
			require.Equal(t, "xxxxx", string(b))
		}
	}
	require.Len(t, files, 11)
	require.NotContains(t, files, "etc/remove")
	require.NotContains(t, files, "cache/old")
	require.Contains(t, files, "etc/new")
	require.Contains(t, files, "var/d/n")
	require.Equal(t, int64(01770), files["etc"].Mode)
	require.Equal(t, 88, files["etc"].Uid)
	require.Equal(t, "/bin/b", files["bin/a"].Linkname)
	require.Equal(t, "bin/b", files["bin/c"].Linkname)
	require.Equal(t, int64(04755), files["bin/b"].Mode)
	require.Equal(t, 70000, files["bin/b"].Uid)
	require.Equal(t, 80000, files["bin/b"].Gid)
	require.Equal(t, "abc\x00", files["bin/b"].PAXRecords["SCHILY.xattr.security.capability"])
	require.NotContains(t, files["bin/b"].PAXRecords, "SCHILY.xattr.user.untrusted")
}

func TestRejectUnsafeEntriesAndExpansion(t *testing.T) {
	base := archive(t, tar.Header{Name: "link", Typeflag: tar.TypeSymlink, Linkname: "/etc"})
	for _, h := range []tar.Header{
		{Name: "../escape"}, {Name: "/host"}, {Name: "dir/../escape"},
		{Name: "link/file"}, {Name: "link/.wh.passwd"}, {Name: "a/.wh..."},
		{Name: "bad", Typeflag: tar.TypeLink, Linkname: "../outside"},
		{Name: "bad", Typeflag: tar.TypeLink, Linkname: "link"},
		{Name: "bad", Typeflag: tar.TypeLink, Linkname: "missing"},
		{Name: "bad", Typeflag: tar.TypeChar}, {Name: "bad", Typeflag: tar.TypeFifo},
		{Name: ".wh.file", Size: 2}, {Name: ".", Typeflag: tar.TypeReg},
		{Name: strings.Repeat("d/", 129) + "file"},
	} {
		s, err := validate(t.Context(), image(t, base, archive(t, h)))
		require.NoError(t, err)
		_, err = s.unpack(t.Context(), io.Discard)
		require.Error(t, err, "unexpectedly accepted %+v", h)
	}
	good := archive(t, tar.Header{Name: "small", Size: 4})
	for _, limited := range []*tree{{entries: maxEntries}, {size: images.MaxArchiveBytes}, {names: maxNames}} {
		require.Error(t, limited.apply(tar.NewReader(bytes.NewReader(good)), io.Discard))
	}
}

func TestCheckCompressedAndExpandedBytesIncludingPadding(t *testing.T) {
	data := archive(t, tar.Header{Name: "small", Size: 4})
	encoder, err := zstd.NewWriter(nil)
	require.NoError(t, err)
	defer encoder.Close()
	compressed := encoder.EncodeAll(data, nil)
	layer := static.NewLayer(compressed, types.OCILayerZStd)
	img, err := mutate.AppendLayers(empty.Image, layer)
	require.NoError(t, err)
	d, err := layer.Digest()
	require.NoError(t, err)
	desc := v1.Descriptor{MediaType: types.OCILayerZStd, Size: int64(len(compressed)), Digest: d}
	diff, _, err := v1.SHA256(bytes.NewReader(data))
	require.NoError(t, err)
	tree, err := (&source{}).unpack(t.Context(), io.Discard)
	require.NoError(t, err)
	require.NoError(t, tree.layer(t.Context(), img, desc, diff, io.Discard))
	require.Error(t, tree.layer(t.Context(), img, desc, d, io.Discard))
	tree.expanded = images.MaxArchiveBytes - int64(len(data)) + 1
	require.Error(t, tree.layer(t.Context(), img, desc, diff, io.Discard))

	// Mutate the bytes after the manifest and diff IDs are pinned.
	s, err := validate(t.Context(), image(t, data))
	require.NoError(t, err)
	data[512] ^= 1
	_, err = s.unpack(t.Context(), io.Discard)
	require.ErrorContains(t, err, "digest")
}
