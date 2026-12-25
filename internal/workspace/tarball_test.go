package workspace

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"opensbx/internal/transfer"
)

func remoteTar(t *testing.T, entries ...*tar.Header) []byte {
	t.Helper()
	var b bytes.Buffer
	tw := tar.NewWriter(&b)
	for _, h := range entries {
		require.NoError(t, tw.WriteHeader(h))
		if h.Size > 0 && h.Typeflag != tar.TypeDir {
			_, err := io.WriteString(tw, strings.Repeat("x", int(h.Size)))
			require.NoError(t, err)
		}
	}
	require.NoError(t, tw.Close())
	return b.Bytes()
}

func remoteGzip(t *testing.T, src []byte) []byte {
	t.Helper()
	var compressed bytes.Buffer
	w := gzip.NewWriter(&compressed)
	_, err := w.Write(src)
	require.NoError(t, err)
	require.NoError(t, w.Close())
	return compressed.Bytes()
}

func archiveClient(data []byte) *http.Client {
	return fixtureClient(func(*http.Request) (*http.Response, error) {
		return fixtureResponse(http.StatusOK, string(data)), nil
	})
}

const tarURL = "https://example.com/source"

func TestTarballChecksWireHashBeforeWriting(t *testing.T) {
	src := remoteTar(t,
		&tar.Header{Name: "./", Typeflag: tar.TypeDir},
		&tar.Header{Name: "./bin/", Typeflag: tar.TypeDir, Mode: 0755},
		&tar.Header{Name: "./bin/tool", Typeflag: tar.TypeReg, Mode: 06751, Uid: 99, Size: 3, PAXRecords: map[string]string{"SCHILY.xattr.foo": "bar"}},
		&tar.Header{Name: "./bin/.env.local", Typeflag: tar.TypeReg, Size: 2},
		&tar.Header{Name: ".git/", Typeflag: tar.TypeDir},
		&tar.Header{Name: ".git/config", Typeflag: tar.TypeReg, Size: 9},
	)
	src = append(src, make([]byte, 512)...)
	for _, data := range [][]byte{src, remoteGzip(t, src)} {
		var dst bytes.Buffer
		client := archiveClient(data)
		err := tarball(t.Context(), client, tarURL, strings.Repeat("0", 64), &dst)
		require.ErrorContains(t, err, "SHA-256 mismatch")
		require.Zero(t, dst.Len())
		err = tarball(t.Context(), client, tarURL, fmt.Sprintf("%X", sha256.Sum256(data)), &dst)
		require.NoError(t, err)
		require.NoError(t, transfer.NormalizeTar(bytes.NewReader(dst.Bytes()), io.Discard))
		tr := tar.NewReader(&dst)
		dir, err := tr.Next()
		require.NoError(t, err)
		require.Equal(t, "bin/", dir.Name)
		h, err := tr.Next()
		require.NoError(t, err)
		require.Equal(t, "bin/tool", h.Name)
		require.EqualValues(t, 0751, h.Mode)
		require.Zero(t, h.Uid)
		require.Empty(t, h.PAXRecords)
		payload, err := io.ReadAll(tr)
		require.NoError(t, err)
		require.Equal(t, "xxx", string(payload))
		_, err = tr.Next()
		require.ErrorIs(t, err, io.EOF)
	}
	for _, digest := range []string{"", "0123", strings.Repeat("z", 64)} {
		require.ErrorContains(t, Tarball(t.Context(), "file:///tmp/bad", digest, io.Discard), "SHA-256")
	}
	require.ErrorIs(t, Tarball(t.Context(), "http://localhost", strings.Repeat("1", 64), io.Discard), errRemoteURL)
}

func TestTarballRejectsUnsafeAndIncompleteSources(t *testing.T) {
	file := &tar.Header{Name: "name", Typeflag: tar.TypeReg, Size: 5}
	valid := remoteTar(t, file)
	gz := remoteGzip(t, valid)
	gz[len(gz)-1] ^= 1
	for name, data := range map[string][]byte{
		"parent":          remoteTar(t, &tar.Header{Name: "./a/../b"}),
		"absolute":        remoteTar(t, &tar.Header{Name: "/bad"}),
		"duplicate":       remoteTar(t, file, file),
		"conflict":        remoteTar(t, file, &tar.Header{Name: "name/child"}),
		"symlink":         remoteTar(t, &tar.Header{Name: "a", Typeflag: tar.TypeSymlink, Linkname: "b"}),
		"hardlink":        remoteTar(t, &tar.Header{Name: "a", Typeflag: tar.TypeLink, Linkname: "b"}),
		"device":          remoteTar(t, &tar.Header{Name: "a", Typeflag: tar.TypeChar}),
		"bad directory":   remoteTar(t, &tar.Header{Name: "dir/", Typeflag: tar.TypeDir, Size: 1}),
		"invalid name":    remoteTar(t, &tar.Header{Name: "bad\xff", Format: tar.FormatGNU}),
		"truncated skip":  remoteTar(t, &tar.Header{Name: ".env", Size: 8})[:515],
		"invalid gzip":    {0x1f, 0x8b},
		"gzip checksum":   gz,
		"truncated file":  valid[:514],
		"truncated tar":   valid[:len(valid)-512],
		"truncated block": valid[:len(valid)-1],
		"garbage":         append(bytes.Clone(valid), 1),
		"second archive":  append(bytes.Clone(valid), valid...),
	} {
		t.Run(name, func(t *testing.T) {
			var dst bytes.Buffer
			err := tarball(t.Context(), archiveClient(data), tarURL, fmt.Sprintf("%x", sha256.Sum256(data)), &dst)
			require.Error(t, err)
			require.Zero(t, dst.Len())
		})
	}
}

func TestTarballStagingFailure(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "missing")
	for _, name := range []string{"TMPDIR", "TMP", "TEMP"} {
		t.Setenv(name, dir)
	}
	var dst bytes.Buffer
	data := remoteTar(t)
	err := tarball(t.Context(), archiveClient(data), tarURL, fmt.Sprintf("%x", sha256.Sum256(data)), &dst)
	require.Error(t, err)
	require.Zero(t, dst.Len())
}

func TestTarballLimitsIncludeExcludedFiles(t *testing.T) {
	input := remoteTar(t, &tar.Header{Name: ".env", Size: 1 << 16})
	wire := remoteGzip(t, input)
	size, expanded := int64(len(wire)), int64(len(input))
	sum := sha256.Sum256(wire)
	stage := func(download, unpacked int64) error {
		return stageArchive(t.Context(), bytes.NewReader(wire), sum[:], "", io.Discard, download, unpacked)
	}
	require.NoError(t, stage(size, expanded))
	require.Error(t, stage(size-1, expanded))
	require.Error(t, stage(size, expanded-1))
	headers := make([]*tar.Header, transfer.MaxTarEntries+1)
	for i := range headers {
		headers[i] = &tar.Header{Name: fmt.Sprintf(".git/%d", i)}
	}
	tooMany := remoteTar(t, headers...)
	err := tarball(t.Context(), archiveClient(tooMany), tarURL, fmt.Sprintf("%x", sha256.Sum256(tooMany)), io.Discard)
	require.ErrorIs(t, err, transfer.ErrInvalidArchive)
}
