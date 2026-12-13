package client

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"strings"
	"sync"
	"testing"
	"testing/iotest"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"opensbx/models"
)

func TestRunDeliversOutputBeforeExit(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	reader, stdout := io.Pipe()
	defer reader.Close()
	defer stdout.Close()
	stop := context.AfterFunc(ctx, func() { _ = reader.CloseWithError(ctx.Err()) })
	defer stop()
	req := models.RunRequest{
		Sandbox: models.CreateSandboxRequest{Image: "alpine"},
		Exec:    models.ExecCommandRequest{Command: "test"},
	}
	c := servingClient(t, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "POST /v1/runs", r.Method+" "+r.URL.Path)
		var got models.RunRequest
		assert.NoError(t, json.NewDecoder(r.Body).Decode(&got))
		assert.Equal(t, req, got)
		w.Header().Set("Content-Type", "application/x-ndjson; charset=utf-8")
		_, _ = io.WriteString(w, "{\"type\":\"stdout\",\"data\":\"AP8=\"}\n")
		w.(http.Flusher).Flush()
		// Withhold the remaining records until the first one reaches the caller.
		var data [2]byte
		_, err := io.ReadFull(reader, data[:])
		assert.NoError(t, err)
		assert.Equal(t, [2]byte{0, 255}, data)
		_, _ = io.WriteString(w, `{"type":"stderr","data":"ZXJyCg=="}
{"type":"exit","exit_code":255}
`)
	})
	var stderr bytes.Buffer
	code, err := c.Run(ctx, req, stdout, &stderr)
	require.NoError(t, err)
	require.Equal(t, 255, code)
	require.Equal(t, "err\n", stderr.String())
}

func TestRunFailures(t *testing.T) {
	for _, tc := range []struct {
		name, body, want string
	}{
		{"missing exit", `{"type":"stdout","data":"YQ=="}`, "before confirmed exit"},
		{"bad encoding", `{"type":"stderr","data":"?"}`, "before confirmed exit"},
		{"error", `{"type":"error","error":"failed secret"}`, "failed [redacted]"},
		{"unknown", `{"type":"done","exit_code":0}`, "invalid guest exit"},
		{"absent code", `{"type":"exit"}`, "invalid guest exit"},
		{"negative", `{"type":"exit","exit_code":-1}`, "invalid guest exit"},
		{"overflow", `{"type":"exit","exit_code":256}`, "invalid guest exit"},
		{"oversized", strings.Repeat("a", MaxStreamFrameBytes+3), "frame limit"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := servingClient(t, func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/x-ndjson")
				_, _ = io.WriteString(w, tc.body)
			})
			_, err := c.Run(t.Context(), models.RunRequest{}, io.Discard, io.Discard)
			require.ErrorContains(t, err, tc.want)
		})
	}
	c := servingClient(t, http.NotFound)
	_, err := c.Run(t.Context(), models.RunRequest{}, io.Discard, io.Discard)
	require.ErrorContains(t, err, "HTTP 404")
	c = servingClient(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
	})
	_, err = c.Run(t.Context(), models.RunRequest{}, io.Discard, io.Discard)
	require.ErrorContains(t, err, "outcome is uncertain")
	c = servingClient(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/x-ndjson")
		_, _ = io.WriteString(w, `{"type":"stdout","data":"YQ=="}`)
	})
	_, err = c.Run(t.Context(), models.RunRequest{}, failedWriter{io.ErrClosedPipe}, io.Discard)
	require.ErrorIs(t, err, io.ErrClosedPipe)
}

func terminalClient(t *testing.T, handler func(context.Context, *websocket.Conn)) *Client {
	t.Helper()
	// httptest.Server.Close does not wait for upgraded connections.
	var handlers sync.WaitGroup
	t.Cleanup(handlers.Wait)
	return servingClient(t, func(w http.ResponseWriter, r *http.Request) {
		handlers.Add(1)
		defer handlers.Done()
		assert.Equal(t, "/v1/runs/terminal", r.URL.Path)
		assert.Equal(t, "Bearer secret", r.Header.Get("Authorization"))
		conn, err := websocket.Accept(w, r, nil)
		if !assert.NoError(t, err) {
			return
		}
		defer conn.CloseNow()
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()
		handler(ctx, conn)
	})
}

func TestTerminalInteractive(t *testing.T) {
	eof := make(chan struct{})
	req := models.TerminalRequest{
		Interactive:     true,
		TerminalControl: models.TerminalControl{Width: 80, Height: 24},
		Exec:            models.ExecCommandRequest{Command: "sh"},
	}
	c := terminalClient(t, func(ctx context.Context, conn *websocket.Conn) {
		kind, data, err := conn.Read(ctx)
		assert.NoError(t, err)
		assert.Equal(t, websocket.MessageText, kind)
		var start models.TerminalRequest
		assert.NoError(t, json.Unmarshal(data, &start))
		assert.Equal(t, req, start)

		kind, data, err = conn.Read(ctx)
		assert.NoError(t, err)
		assert.Equal(t, websocket.MessageBinary, kind)
		assert.Equal(t, []byte("input\x00"), data)
		readControl := func(want string) {
			kind, data, err = conn.Read(ctx)
			assert.NoError(t, err)
			assert.Equal(t, websocket.MessageText, kind)
			assert.JSONEq(t, want, string(data))
		}
		readControl(`{"type":"eof"}`)
		close(eof)
		readControl(`{"type":"resize","width":120,"height":30}`)
		assert.NoError(t, conn.Write(ctx, websocket.MessageBinary, []byte{1, 0, 255}))
		assert.NoError(t, conn.Write(ctx, websocket.MessageBinary, []byte{2, 'e'}))
		assert.NoError(t, conn.Write(ctx, websocket.MessageText, []byte(`{"type":"exit","exit_code":7}`)))
	})
	var out, stderr bytes.Buffer
	var polls int
	size := func() (uint16, uint16) {
		polls++
		if polls == 1 {
			return 80, 24
		}
		select {
		case <-eof:
			return 120, 30
		default:
			return 0, 0
		}
	}
	code, err := c.Terminal(t.Context(), "", req, strings.NewReader("input\x00"), &out, &stderr, size)
	require.NoError(t, err)
	require.Equal(t, 7, code)
	require.Equal(t, []byte{0, 255}, out.Bytes())
	require.Equal(t, "e", stderr.String())
}

func TestTerminalExitUnblocksStdin(t *testing.T) {
	in, writer := io.Pipe()
	defer writer.Close()
	c := terminalClient(t, func(ctx context.Context, conn *websocket.Conn) {
		_, _, err := conn.Read(ctx)
		assert.NoError(t, err)
		_, err = writer.Write([]byte("x"))
		assert.NoError(t, err)
		kind, data, err := conn.Read(ctx)
		assert.NoError(t, err)
		assert.Equal(t, websocket.MessageBinary, kind)
		assert.Equal(t, "x", string(data))
		assert.NoError(t, conn.Write(ctx, websocket.MessageText, []byte(`{"type":"exit","exit_code":0}`)))
	})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	stop := context.AfterFunc(ctx, func() { _ = writer.Close() })
	defer stop()
	code, err := c.Terminal(ctx, "", models.TerminalRequest{Interactive: true}, in, io.Discard, io.Discard, nil)
	require.NoError(t, err)
	require.NoError(t, ctx.Err())
	require.Zero(t, code)
	_, err = writer.Write([]byte("after exit"))
	require.ErrorIs(t, err, io.ErrClosedPipe)
	require.NoError(t, ctx.Err())
}

func TestTerminalInputErrorCancelsRead(t *testing.T) {
	c := terminalClient(t, func(ctx context.Context, conn *websocket.Conn) {
		_, _, err := conn.Read(ctx)
		assert.NoError(t, err)
		_, _, err = conn.Read(ctx)
		assert.Error(t, err)
	})
	_, err := c.Terminal(t.Context(), "", models.TerminalRequest{Interactive: true}, iotest.ErrReader(io.ErrClosedPipe), io.Discard, io.Discard, nil)
	require.ErrorIs(t, err, io.ErrClosedPipe)
}

func TestTerminalRejectsInvalidStartAndHandshake(t *testing.T) {
	c := servingClient(t, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/v1/sandboxes/sb-1/terminal", r.URL.Path)
		http.NotFound(w, r)
	})
	start := func(sandbox *models.CreateSandboxRequest) error {
		_, err := c.Terminal(t.Context(), "sb-1", models.TerminalRequest{Sandbox: sandbox}, nil, io.Discard, io.Discard, nil)
		return err
	}
	var unsupported *json.UnsupportedValueError
	require.ErrorAs(t, start(&models.CreateSandboxRequest{Resources: &models.ResourceLimits{CPUs: math.NaN()}}), &unsupported)
	require.ErrorContains(t, start(&models.CreateSandboxRequest{Image: strings.Repeat("x", models.MaxRequestBytes)}), "exceeds 1 MiB")
	require.ErrorContains(t, start(nil), "404")
}

func TestTerminalOutputFailures(t *testing.T) {
	for _, tc := range []struct {
		name       string
		kind       websocket.MessageType
		data, want string
	}{
		{"disconnect", 0, "", "disconnected before confirmed exit"},
		{"malformed", websocket.MessageText, "{", "unexpected end"},
		{"empty", websocket.MessageBinary, "", "invalid terminal output channel"},
		{"unknown", websocket.MessageBinary, "\x03x", "invalid terminal output channel"},
		{"broken pipe", websocket.MessageBinary, "\x01x", io.ErrClosedPipe.Error()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := terminalClient(t, func(ctx context.Context, conn *websocket.Conn) {
				_, _, err := conn.Read(ctx)
				assert.NoError(t, err)
				if tc.kind != 0 {
					assert.NoError(t, conn.Write(ctx, tc.kind, []byte(tc.data)))
				}
			})
			_, err := c.Terminal(t.Context(), "", models.TerminalRequest{}, nil, failedWriter{io.ErrClosedPipe}, io.Discard, nil)
			require.ErrorContains(t, err, tc.want)
		})
	}
}

// Fail writes after the HTTP upgrade, independently of TCP buffering.
type brokenSocket struct {
	io.ReadWriteCloser
	allowStart bool
}

func (s *brokenSocket) Write(p []byte) (int, error) {
	if s.allowStart {
		s.allowStart = false
		return s.ReadWriteCloser.Write(p)
	}
	return 0, io.ErrClosedPipe
}

func TestTerminalWriteFailures(t *testing.T) {
	for _, phase := range []string{"start", "stdin", "resize"} {
		t.Run(phase, func(t *testing.T) {
			c := terminalClient(t, func(ctx context.Context, conn *websocket.Conn) {
				if phase != "start" {
					_, _, err := conn.Read(ctx)
					assert.NoError(t, err)
				}
				_, _, err := conn.Read(ctx)
				assert.Error(t, err)
			})
			transport := c.streamHTTP.Transport
			c.streamHTTP.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
				res, err := transport.RoundTrip(r)
				if err == nil && res.StatusCode == http.StatusSwitchingProtocols {
					res.Body = &brokenSocket{res.Body.(io.ReadWriteCloser), phase != "start"}
				}
				return res, err
			})
			var size func() (uint16, uint16)
			if phase == "resize" {
				size = func() (uint16, uint16) { return 80, 24 }
			}
			req := models.TerminalRequest{Interactive: phase == "stdin"}
			_, err := c.Terminal(t.Context(), "", req, strings.NewReader("input"), io.Discard, io.Discard, size)
			require.ErrorIs(t, err, io.ErrClosedPipe)
		})
	}
}
