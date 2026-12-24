package api

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"opensbx/internal/sandbox"
	"opensbx/models"

	"github.com/coder/websocket"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func dialTerminal(t *testing.T, ctx context.Context, addr string) *websocket.Conn {
	t.Helper()
	conn, _, err := websocket.Dial(ctx, "ws://"+addr+"/v1/sandboxes/sb/terminal", &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": {"Bearer test-token"}},
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.CloseNow() })
	return conn
}

func TestTerminalRejectsInvalidFrames(t *testing.T) {
	_, _, addr := directServer(t, directApp{execute: func(ctx context.Context, _ sandbox.Session) (int, error) {
		<-ctx.Done()
		return 0, ctx.Err()
	}})
	const start = `{"type":"start","exec":{"command":"demo"}}`
	for _, tc := range []struct{ name, first, next, want string }{
		{"incomplete window", `{"type":"start","width":80}`, "", "invalid terminal start message"},
		{"creation on existing sandbox", `{"type":"start","sandbox":{"image":"local"}}`, "", "invalid terminal start message"},
		{"malformed control", start, "{", "invalid terminal message"},
		{"resize without PTY", start, `{"type":"resize","width":80,"height":24}`, "invalid terminal control"},
		{"EOF without stdin", start, `{"type":"eof"}`, "invalid terminal control"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			conn := dialTerminal(t, ctx, addr)
			require.NoError(t, conn.Write(ctx, websocket.MessageText, []byte(tc.first)))
			if tc.next != "" {
				require.NoError(t, conn.Write(ctx, websocket.MessageText, []byte(tc.next)))
			}
			kind, data, err := conn.Read(ctx)
			require.NoError(t, err)
			require.Equal(t, websocket.MessageText, kind)
			require.JSONEq(t, `{"type":"error","error":"`+tc.want+`"}`, string(data))
		})
	}
}

func TestRunTerminalRejectsSandboxIdentity(t *testing.T) {
	_, _, addr := directServer(t, directApp{})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	for _, field := range []string{`"name":"dev"`, `"tags":{}`} {
		conn, _, err := websocket.Dial(ctx, "ws://"+addr+"/v1/runs/terminal", &websocket.DialOptions{
			HTTPHeader: http.Header{"Authorization": {"Bearer test-token"}},
		})
		require.NoError(t, err)
		t.Cleanup(func() { _ = conn.CloseNow() })
		start := `{"type":"start","sandbox":{"image":"local",` + field + `},"exec":{"command":"demo"}}`
		require.NoError(t, conn.Write(ctx, websocket.MessageText, []byte(start)))
		kind, data, err := conn.Read(ctx)
		require.NoError(t, err)
		require.Equal(t, websocket.MessageText, kind)
		require.JSONEq(t, `{"type":"error","error":"invalid terminal start message"}`, string(data))
	}
}

func TestTerminalEmptyFrameDoesNotCloseInput(t *testing.T) {
	_, _, addr := directServer(t, directApp{execute: func(_ context.Context, s sandbox.Session) (int, error) {
		_, err := io.Copy(s.Err, s.Input)
		return 0, err
	}})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	conn := dialTerminal(t, ctx, addr)
	require.NoError(t, conn.Write(ctx, websocket.MessageText, []byte(`{"type":"start","interactive":true,"exec":{"command":"cat"}}`)))
	require.NoError(t, conn.Write(ctx, websocket.MessageBinary, nil))
	require.NoError(t, conn.Write(ctx, websocket.MessageBinary, []byte{0, 0xff}))
	require.NoError(t, conn.Write(ctx, websocket.MessageText, []byte(`{"type":"eof"}`)))
	kind, data, err := conn.Read(ctx)
	require.NoError(t, err)
	require.Equal(t, websocket.MessageBinary, kind)
	require.Equal(t, []byte{2, 0, 0xff}, data)
	kind, data, err = conn.Read(ctx)
	require.NoError(t, err)
	require.Equal(t, websocket.MessageText, kind)
	require.JSONEq(t, `{"type":"exit","exit_code":0}`, string(data))
}

func TestTerminalDisconnectCancelsSessionAndRejectsOutput(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	writeError := make(chan error, 1)
	_, _, addr := directServer(t, directApp{execute: func(ctx context.Context, s sandbox.Session) (int, error) {
		if _, err := io.WriteString(s.Out, "ready"); err != nil {
			return 0, err
		}
		<-ctx.Done()
		_, err := io.WriteString(s.Out, "late")
		writeError <- err
		return 0, ctx.Err()
	}})
	conn := dialTerminal(t, ctx, addr)
	require.NoError(t, conn.Write(ctx, websocket.MessageText, []byte(`{"type":"start","exec":{"command":"demo"}}`)))
	_, _, err := conn.Read(ctx)
	require.NoError(t, err)
	// Use the close handshake: an abrupt TCP disconnect may still accept
	// one buffered write before the peer's reset reaches the server.
	require.NoError(t, conn.Close(websocket.StatusNormalClosure, "done"))
	select {
	case err := <-writeError:
		require.Error(t, err)
	case <-ctx.Done():
		t.Fatal("session not cancelled after disconnect")
	}
}

func TestTerminalShutdownDrainsPendingStartAndRefusesNewSessions(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	h, _, addr := directServer(t, directApp{})
	conn := dialTerminal(t, ctx, addr)
	h.ShutdownTerminals(ctx)
	require.NoError(t, ctx.Err())
	_, _, err := conn.Read(ctx)
	require.Error(t, err)
	require.NoError(t, ctx.Err())

	r := gin.New()
	h.RegisterRoutes(r.Group("/v1"))
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest("GET", "/v1/runs/terminal", nil))
	require.Equal(t, http.StatusServiceUnavailable, w.Code)
}

func TestTerminalUpgradeRequiresUnwrappableWriter(t *testing.T) {
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	type wrapped struct{ gin.ResponseWriter }
	_, _, err := (upgradeWriter{wrapped{c.Writer}}).Hijack()
	require.ErrorIs(t, err, http.ErrNotSupported)
}

// Expire the real pipe deadline immediately instead of waiting 30 seconds
// for a guest that stopped reading.
type stalledStdin struct{ net.Conn }

func (s stalledStdin) SetWriteDeadline(time.Time) error {
	return s.Conn.SetWriteDeadline(time.Now())
}

func TestTerminalInputAfterGuestStopsReading(t *testing.T) {
	for _, tc := range []struct {
		name string
		want error
	}{
		{"guest exited", nil},
		{"guest stalled", os.ErrDeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			reader, writer := net.Pipe()
			defer reader.Close()
			defer writer.Close()
			if tc.want == nil {
				require.NoError(t, reader.Close())
			} else {
				writer = stalledStdin{writer}
			}
			done := make(chan error, 1)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				conn, err := websocket.Accept(w, r, nil)
				if err != nil {
					done <- err
					return
				}
				defer conn.CloseNow()
				done <- readTerminal(ctx, conn, writer, models.TerminalRequest{Interactive: true}, nil)
			}))
			defer server.Close()
			conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(server.URL, "http"), nil)
			require.NoError(t, err)
			defer conn.CloseNow()
			require.NoError(t, conn.Write(ctx, websocket.MessageBinary, []byte("data")))
			select {
			case err := <-done:
				require.ErrorIs(t, err, tc.want)
			case <-ctx.Done():
				t.Fatal("terminal reader blocked after guest stopped consuming input")
			}
		})
	}
}
