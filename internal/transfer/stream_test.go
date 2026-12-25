package transfer

import (
	"archive/tar"
	"bytes"
	"io"
	"os"
	"path/filepath"
	"testing"
	"testing/iotest"

	"github.com/stretchr/testify/require"
)

func TestEntryPolicyBoundsExpandedContent(t *testing.T) {
	policy := entryPolicy{seen: make(map[string]entryKind)}
	_, _, err := policy.accept(&tar.Header{Name: "dir/", Typeflag: tar.TypeDir, Size: 1})
	require.ErrorIs(t, err, ErrInvalidArchive)
	_, _, err = policy.accept(&tar.Header{Name: "large", Typeflag: tar.TypeReg, Size: MaxTransferBytes - 1})
	require.NoError(t, err)
	_, _, err = policy.accept(regular("next", "ab"))
	require.ErrorIs(t, err, ErrInvalidArchive)
	_, _, err = policy.accept(regular("next", "a"))
	require.NoError(t, err, "a rejected entry must not consume space or reserve its name")
}

func TestTransferBoundsIncludeArchiveOverhead(t *testing.T) {
	// Start at the last block to exercise the byte counters without a GiB fixture.
	input := &countedReader{r: bytes.NewReader(make([]byte, blockSize+1)), n: MaxTransferBytes - blockSize}
	block := make([]byte, blockSize)
	_, err := io.ReadFull(input, block)
	require.NoError(t, err)
	_, err = input.Read(block)
	require.ErrorIs(t, err, ErrInvalidArchive)

	var dst bytes.Buffer
	output := &boundedWriter{w: &dst, n: MaxTransferBytes - blockSize}
	_, err = output.Write(block)
	require.NoError(t, err)
	n, err := output.Write(block[:1])
	require.ErrorIs(t, err, ErrInvalidArchive)
	require.Zero(t, n)
	require.Equal(t, blockSize, dst.Len())
}

func TestEndMarkerChecksBothBlocksAcrossReads(t *testing.T) {
	// Simulate a parser consuming a large chunk and then a short final read.
	for _, offset := range []int{0, blockSize, 2 * blockSize} {
		data := make([]byte, 3*blockSize)
		data[offset] = 1
		input := &countedReader{r: bytes.NewReader(data)}
		_, err := io.ReadFull(input, make([]byte, len(data)-1))
		require.NoError(t, err)
		_, err = io.ReadFull(input, make([]byte, 1))
		require.NoError(t, err)
		err = checkTarEnd(input, blockSize)
		if offset == 0 {
			require.NoError(t, err)
		} else {
			require.ErrorIs(t, err, ErrInvalidArchive)
		}
	}
}

type readFunc func([]byte) (int, error)

func (f readFunc) Read(p []byte) (int, error) { return f(p) }

type writeFunc func([]byte) (int, error)

func (f writeFunc) Write(p []byte) (int, error) { return f(p) }

func TestInvalidStreamsNeverPublish(t *testing.T) {
	data := makeTar(t, regular("file", "payload"))
	invalid := makeTar(t, regular("file", "payload"), regular("file", "duplicate"))
	for _, tc := range []struct {
		name   string
		prefix []byte
		tail   io.Reader
		want   error
	}{
		{"partial header", data[:12], nil, ErrInvalidArchive},
		{"duplicate after valid file", invalid, nil, ErrInvalidArchive},
		{"partial content", data[:blockSize+1], nil, ErrInvalidArchive},
		{"read error in file", data[:blockSize+1], iotest.ErrReader(io.ErrClosedPipe), io.ErrClosedPipe},
		{"missing end marker", data[:len(data)-blockSize], nil, ErrInvalidArchive},
		{"unaligned padding", append(bytes.Clone(data), 0), nil, ErrInvalidArchive},
		{"read error after marker", data, iotest.ErrReader(io.ErrClosedPipe), io.ErrClosedPipe},
		{"stalled after marker", data, readFunc(func([]byte) (int, error) { return 0, nil }), io.ErrNoProgress},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stream := func() io.Reader {
				prefix := bytes.NewReader(tc.prefix)
				if tc.tail == nil {
					return prefix
				}
				return io.MultiReader(prefix, tc.tail)
			}
			require.ErrorIs(t, NormalizeTar(stream(), io.Discard), tc.want)
			dir := t.TempDir()
			require.ErrorIs(t, extractTestArchive(stream(), filepath.Join(dir, "result")), tc.want)
			entries, err := os.ReadDir(dir)
			require.NoError(t, err)
			require.Empty(t, entries, "failed extraction left a stage or published partial data")
		})
	}
}

func TestArchiveWriterFailures(t *testing.T) {
	src := filepath.Join(t.TempDir(), "file")
	require.NoError(t, os.WriteFile(src, []byte("payload"), 0600))
	data := makeTar(t, regular("file", "payload"))
	for _, tc := range []struct {
		name  string
		limit int
	}{
		{"header", 0},
		{"content", blockSize},
		{"end marker", 2 * blockSize},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sink := func() io.Writer {
				left := tc.limit
				return writeFunc(func(p []byte) (int, error) {
					if len(p) > left {
						return 0, io.ErrClosedPipe
					}
					left -= len(p)
					return len(p), nil
				})
			}
			require.ErrorIs(t, NormalizeTar(bytes.NewReader(data), sink()), io.ErrClosedPipe)
			require.ErrorIs(t, CreateTarContents(src, sink()), io.ErrClosedPipe)
		})
	}
}
