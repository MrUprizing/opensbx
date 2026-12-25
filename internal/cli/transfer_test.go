package cli

import (
	"archive/tar"
	"bytes"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"opensbx/internal/transfer"
)

const transferPath = "/v1/sandboxes/sbx-123/files/transfer"

func TestFileCommandsRejectInvalidGuestUTF8BeforeHTTP(t *testing.T) {
	useCLI(t, func(w http.ResponseWriter, r *http.Request) {
		t.Error("unexpected HTTP request")
		w.WriteHeader(500)
	})
	const bad = "/work/\xff"
	for _, args := range [][]string{
		{"write", "demo", bad}, {"read", "demo", bad}, {"list", "demo", bad},
		{"remove", "demo", bad}, {"push", "demo", "local", bad}, {"pull", "demo", bad, "local"},
	} {
		err := Run(t.Context(), append([]string{"file"}, args...), strings.NewReader("data"), io.Discard, io.Discard)
		require.ErrorContains(t, err, "UTF-8")
	}
}

type unseekableArchive struct{ bytes.Buffer }

func (*unseekableArchive) Seek(int64, int) (int64, error) {
	return 0, os.ErrInvalid
}

func TestPrepareDirectoryUploadRejectsFailedRewind(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "payload"), []byte("hello"), 0600))
	var dst unseekableArchive
	require.ErrorIs(t, prepareDirectoryUpload(dir, &dst), os.ErrInvalid)
	tr := tar.NewReader(&dst)
	h, err := tr.Next()
	require.NoError(t, err)
	require.Equal(t, "payload", h.Name)
	data, err := io.ReadAll(tr)
	require.NoError(t, err)
	require.Equal(t, "hello", string(data))
	_, err = tr.Next()
	require.ErrorIs(t, err, io.EOF)
}

func transferArchive(t *testing.T, name string, data []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := tar.NewWriter(&buf)
	require.NoError(t, w.WriteHeader(&tar.Header{Name: name, Size: int64(len(data)), Mode: 0600}))
	_, err := w.Write(data)
	require.NoError(t, err)
	require.NoError(t, w.Close())
	return buf.Bytes()
}

func sendArchive(w http.ResponseWriter, data []byte, status string) {
	w.Header().Set("Content-Type", "application/x-tar")
	w.Header().Set("Trailer", "X-OpenSBX-Transfer-Status")
	_, _ = w.Write(data)
	w.Header().Set("X-OpenSBX-Transfer-Status", status)
}

func TestFilePushBinaryAndDirectory(t *testing.T) {
	dir := t.TempDir()
	for _, key := range []string{"TMPDIR", "TMP", "TEMP"} {
		t.Setenv(key, dir)
	}
	src := filepath.Join(dir, "tool")
	data := []byte{0, 255, 1, 2}
	require.NoError(t, os.WriteFile(src, data, 0700))
	const guest = "/work/a & b?x#\n"
	useCLI(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/sandboxes/resolve" {
			serveCLIResponse(w, r)
			return
		}
		assert.Equal(t, "PUT", r.Method)
		assert.Equal(t, transferPath, r.URL.Path)
		assert.Equal(t, guest, r.URL.Query().Get("path"))
		body, err := io.ReadAll(r.Body)
		assert.NoError(t, err)
		switch r.Header.Get("Content-Type") {
		case "application/octet-stream":
			assert.Equal(t, data, body)
			assert.Equal(t, runtime.GOOS != "windows", r.URL.Query().Has("executable"))
		case "application/x-tar":
			assert.False(t, r.URL.Query().Has("executable"))
			tr := tar.NewReader(bytes.NewReader(body))
			h, err := tr.Next()
			if assert.NoError(t, err) {
				assert.Equal(t, "tool", h.Name)
				content, err := io.ReadAll(tr)
				assert.NoError(t, err)
				assert.Equal(t, data, content)
				_, err = tr.Next()
				assert.ErrorIs(t, err, io.EOF)
			}
		default:
			t.Errorf("unexpected media type %q", r.Header.Get("Content-Type"))
		}
		w.WriteHeader(http.StatusNoContent)
	})
	var out, stderr bytes.Buffer
	require.NoError(t, Run(t.Context(), []string{"file", "push", "demo", src, guest}, nil, &out, &stderr))
	require.Equal(t, "push /work/a & b?x#\\n complete\n", out.String())
	out.Reset()
	require.NoError(t, Run(t.Context(), []string{"file", "push", "demo", dir, guest, "--json"}, nil, &out, &stderr))
	require.JSONEq(t, `{"action":"push","sandbox_id":"sbx-123","path":"/work/a & b?x#\n","status":"complete"}`, out.String())
	require.Empty(t, stderr.String())
}

func TestFilePullPublishesOnlyCompleteValidArchive(t *testing.T) {
	data := []byte("hello\x00\xff")
	archive := transferArchive(t, "source", data)
	for _, tc := range []struct {
		status, wantErr string
		body            []byte
	}{
		{"complete", "", archive},
		{"failed", "did not complete", archive},
		{"complete", "invalid transfer archive", transferArchive(t, "../outside", data)},
	} {
		t.Run(tc.status+tc.wantErr, func(t *testing.T) {
			dir := t.TempDir()
			dst := filepath.Join(dir, "renamed")
			useCLI(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/v1/sandboxes/resolve" {
					serveCLIResponse(w, r)
					return
				}
				assert.Equal(t, "GET", r.Method)
				assert.Equal(t, transferPath, r.URL.Path)
				assert.Equal(t, "/work/x+y", r.URL.Query().Get("path"))
				sendArchive(w, tc.body, tc.status)
			})
			var out bytes.Buffer
			err := Run(t.Context(), []string{"file", "pull", "demo", "/work/x+y", dst}, nil, &out, io.Discard)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				require.Empty(t, out.String())
				items, err := os.ReadDir(dir)
				require.NoError(t, err)
				require.Empty(t, items)
				return
			}
			require.NoError(t, err)
			require.Equal(t, "pull "+dst+" complete\n", out.String())
			got, err := os.ReadFile(dst)
			require.NoError(t, err)
			require.Equal(t, data, got)
		})
	}
}

func TestFilePullTreatsGuestBasenameAsData(t *testing.T) {
	data := []byte("hello\x00\xff")
	for _, name := range []string{"a:b", "C:", `x\y`, "foo:bar", "-a 'b' 😀"} {
		t.Run(name, func(t *testing.T) {
			archive := transferArchive(t, name, data)
			useCLI(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/v1/sandboxes/resolve" {
					serveCLIResponse(w, r)
					return
				}
				assert.Equal(t, "/work/"+name, r.URL.Query().Get("path"))
				sendArchive(w, archive, "complete")
			})
			dst := filepath.Join(t.TempDir(), "copy")
			err := Run(t.Context(), []string{"file", "pull", "demo", "/work/" + name, dst}, nil, io.Discard, io.Discard)
			require.NoError(t, err)
			got, err := os.ReadFile(dst)
			require.NoError(t, err)
			require.Equal(t, data, got)
		})
	}
}

func TestTransferRejectsInvalidSourcesBeforeUpload(t *testing.T) {
	dir := t.TempDir()
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	push := func(src string) error {
		return transferFiles(t.Context(), nil, "push", "id", []string{"id", src, "/work"}, false, io.Discard, io.Discard)
	}
	require.ErrorContains(t, transferFiles(t.Context(), nil, "pull", "id", nil, false, io.Discard, io.Discard), "two paths")
	require.ErrorContains(t, transferFiles(t.Context(), nil, "copy", "id", []string{"id", "x", "y"}, false, io.Discard, io.Discard), "unknown file transfer")
	require.ErrorIs(t, push(filepath.Join(dir, "missing")), os.ErrNotExist)
	if runtime.GOOS == "windows" {
		return
	}
	large := filepath.Join(t.TempDir(), "large")
	require.NoError(t, os.WriteFile(large, nil, 0600))
	require.NoError(t, os.Truncate(large, transfer.MaxTransferBytes+1))
	require.ErrorContains(t, push(large), "exceeds 1 GiB")
	link := filepath.Join(dir, "link")
	require.NoError(t, os.Symlink(large, link))
	require.ErrorContains(t, push(link), "regular file or directory")
	require.ErrorContains(t, push(dir), "unsupported source entry")
	files, err := os.ReadDir(tmp)
	require.NoError(t, err)
	require.Empty(t, files)

	t.Setenv("TMPDIR", filepath.Join(tmp, "missing"))
	require.ErrorIs(t, push(dir), os.ErrNotExist)
	require.ErrorIs(t, transferFiles(t.Context(), nil, "pull", "id", []string{"id", "/work", dir}, false, io.Discard, io.Discard), os.ErrNotExist)
}

func TestFilePushUnreadableSourceDoesNotStartUpload(t *testing.T) {
	src := filepath.Join(t.TempDir(), "unreadable")
	require.NoError(t, os.WriteFile(src, []byte("private"), 0000))
	if f, err := os.Open(src); err == nil {
		f.Close()
		t.Skip("current user can read files without read permission")
	} else {
		require.ErrorIs(t, err, os.ErrPermission)
	}
	useCLI(t, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "GET /v1/sandboxes/resolve?target=demo", r.Method+" "+r.RequestURI)
		serveCLIResponse(w, r)
	})
	var out bytes.Buffer
	err := Run(t.Context(), []string{"file", "push", "demo", src, "/guest"}, nil, &out, io.Discard)
	require.ErrorIs(t, err, os.ErrPermission)
	require.Empty(t, out.String())
}

func TestTransferProgressCountsBytesAcrossChunks(t *testing.T) {
	var sent, received, dst bytes.Buffer
	src := &progressReader{r: strings.NewReader("abcdef"), stderr: &sent, action: "Uploading"}
	sink := &progressWriter{w: &dst, stderr: &received, action: "Downloading"}
	n, err := io.CopyBuffer(sink, src, make([]byte, 3))
	require.NoError(t, err)
	require.Equal(t, int64(6), n)
	require.Equal(t, "abcdef", dst.String())
	require.Equal(t, "\rUploading 3 bytes\rUploading 6 bytes\n", sent.String())
	require.Equal(t, "\rDownloading 3 bytes\rDownloading 6 bytes", received.String())
}
