package client

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"opensbx/internal/transfer"
)

func TestTransferBinaryAndArchive(t *testing.T) {
	const guest = "/work/a+b & c?#"
	data := bytes.Repeat([]byte{0, 0xff, '\n', 1}, 64<<10)
	c := servingClient(t, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/v1/sandboxes/a%2Fb/files/transfer", r.URL.EscapedPath())
		assert.Equal(t, guest, r.URL.Query().Get("path"))
		assert.Equal(t, "Bearer secret", r.Header.Get("Authorization"))
		switch r.Method {
		case http.MethodPut:
			assert.Equal(t, "application/octet-stream", r.Header.Get("Content-Type"))
			assert.Equal(t, "true", r.URL.Query().Get("executable"))
			body, err := io.ReadAll(r.Body)
			assert.NoError(t, err)
			assert.True(t, bytes.Equal(data, body), "binary upload changed")
			_, _ = io.WriteString(w, "stored")
		case http.MethodGet:
			assert.False(t, r.URL.Query().Has("executable"))
			w.Header().Set("Content-Type", "application/x-tar; version=1")
			w.Header().Set("Trailer", "X-OpenSBX-Transfer-Status")
			_, _ = w.Write(data[:1024])
			w.(http.Flusher).Flush()
			_, _ = w.Write(data[1024:])
			w.Header().Set("X-OpenSBX-Transfer-Status", "complete")
		default:
			t.Errorf("unexpected method %s", r.Method)
		}
	})
	require.NoError(t, c.UploadTransfer(t.Context(), "a/b", guest, "application/octet-stream", true, bytes.NewReader(data)))
	var dst bytes.Buffer
	require.NoError(t, c.DownloadTransfer(t.Context(), "a/b", guest, &dst))
	require.True(t, bytes.Equal(data, dst.Bytes()), "binary download changed")
}

func TestTransferRejectsInvalidInputAndCancellation(t *testing.T) {
	c := servingClient(t, func(_ http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected request: %s", r.RequestURI)
	})
	ctx, cancel := context.WithCancel(t.Context())
	require.ErrorContains(t, c.UploadTransfer(ctx, "sb", "/", "text/plain", false, http.NoBody), "unsupported")
	require.ErrorContains(t, c.UploadTransfer(ctx, "sb", "/", "application/x-tar", false, nil), "body is required")
	cancel()
	require.ErrorIs(t, c.UploadTransfer(ctx, "sb", "/", "application/x-tar", false, http.NoBody), context.Canceled)
	require.ErrorIs(t, c.DownloadTransfer(ctx, "sb", "/", io.Discard), context.Canceled)

	// Neither transfer direction may initiate I/O if the URL cannot be built.
	c.addr = "[::1"
	require.ErrorContains(t, c.UploadTransfer(t.Context(), "sb", "/", "application/x-tar", false, http.NoBody), "missing ']'")
	require.ErrorContains(t, c.DownloadTransfer(t.Context(), "sb", "/", io.Discard), "missing ']'")
}

func TestTransferFailures(t *testing.T) {
	for _, tc := range []struct {
		name, upload, download string
	}{
		{"rejected", "HTTP 403: invalid [redacted]", "HTTP 403: invalid [redacted]"},
		{"disconnected", "outcome is uncertain", "cannot reach"},
		{"truncated", "outcome is uncertain", "unexpected EOF"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := servingClient(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPut {
					assert.Equal(t, "application/x-tar", r.Header.Get("Content-Type"))
					assert.False(t, r.URL.Query().Has("executable"))
					_, _ = io.Copy(io.Discard, r.Body)
				}
				switch tc.name {
				case "rejected":
					http.Error(w, "invalid secret", http.StatusForbidden)
				case "disconnected":
					panic(http.ErrAbortHandler)
				case "truncated":
					w.Header().Set("Content-Type", "application/x-tar")
					w.Header().Set("Content-Length", "512")
					_, _ = io.WriteString(w, "short")
				}
			})
			err := c.UploadTransfer(t.Context(), "sb", "/", "application/x-tar", false, strings.NewReader("tar"))
			require.ErrorContains(t, err, tc.upload)
			err = c.DownloadTransfer(t.Context(), "sb", "/", io.Discard)
			require.ErrorContains(t, err, tc.download)
		})
	}
}

func TestDownloadRequiresCompletionTrailer(t *testing.T) {
	for _, tc := range []struct {
		name, media, status, body, wantErr string
	}{
		{"wrong type", "text/plain", "complete", "", "expected a tar"},
		{"missing", "application/x-tar", "", "partial", "must not be published"},
		{"failed", "application/x-tar", "failed", "partial", "must not be published"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := servingClient(t, func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", tc.media)
				w.Header().Set("X-OpenSBX-Transfer-Status", "complete") // A header is not a trailer.
				_, _ = io.WriteString(w, "partial")
				if tc.status != "" {
					w.Header().Set(http.TrailerPrefix+"X-OpenSBX-Transfer-Status", tc.status)
				}
			})
			var dst bytes.Buffer
			require.ErrorContains(t, c.DownloadTransfer(t.Context(), "sb", "/", &dst), tc.wantErr)
			require.Equal(t, tc.body, dst.String())
		})
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

type zeroStream struct{}

func (zeroStream) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
}

func TestTransferByteLimit(t *testing.T) {
	// Generate data on demand so neither direction buffers a GiB or needs a socket.
	c, err := New("", "")
	require.NoError(t, err)
	defer c.Close()
	const size = int64(transfer.MaxTransferBytes)
	c.http.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Method == http.MethodPut {
			defer r.Body.Close()
			n, err := io.Copy(io.Discard, r.Body)
			require.NoError(t, err)
			require.Equal(t, size+1, n, "server needs one extra byte to detect overflow")
			return &http.Response{StatusCode: http.StatusRequestEntityTooLarge, Body: http.NoBody}, nil
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"application/x-tar"}},
			Body:       io.NopCloser(io.LimitReader(zeroStream{}, size+2)),
		}, nil
	})
	err = c.UploadTransfer(t.Context(), "sb", "/", "application/x-tar", false, io.LimitReader(zeroStream{}, size+2))
	require.ErrorContains(t, err, "HTTP 413")
	require.ErrorContains(t, c.DownloadTransfer(t.Context(), "sb", "/", io.Discard), "exceeds")
}
