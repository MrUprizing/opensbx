package api

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/gin-gonic/gin"
	"opensbx/internal/sandbox"
	"opensbx/models"
)

// coder/websocket flushes 101 before hijacking. Gin disallows Hijack after
// WriteHeaderNow, so keep Gin's status tracking and upgrade the underlying writer.
type upgradeWriter struct{ gin.ResponseWriter }

func (w upgradeWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	underlying, ok := w.ResponseWriter.(interface{ Unwrap() http.ResponseWriter })
	if !ok {
		return nil, nil, http.ErrNotSupported
	}
	return http.NewResponseController(underlying.Unwrap()).Hijack()
}

// @Summary Open a foreground session over WebSocket
// @Description First text message: TerminalRequest. Binary stdin; binary output prefixed with 1 (stdout) or 2 (stderr). Text resize, eof and final exit/error controls.
// @Tags commands
// @Param id path string true "Sandbox ID"
// @Success 101 {string} string "Switching Protocols"
// @Security ApiKeyAuth
// @Router /sandboxes/{id}/terminal [get]
func (h *Handler) terminal(c *gin.Context) {
	h.terminalMu.Lock()
	if h.terminalCtx.Err() != nil {
		h.terminalMu.Unlock()
		c.AbortWithStatus(http.StatusServiceUnavailable)
		return
	}
	h.terminals.Add(1)
	h.terminalMu.Unlock()
	defer h.terminals.Done()
	conn, err := websocket.Accept(upgradeWriter{c.Writer}, c.Request, nil)
	if err != nil {
		return
	}
	var readers sync.WaitGroup
	defer func() { _ = conn.CloseNow(); readers.Wait() }()
	ctx, cancel := context.WithCancel(c.Request.Context())
	defer cancel()
	stop := context.AfterFunc(h.terminalCtx, cancel)
	defer stop()
	code, err := h.serveTerminal(ctx, conn, c.Param("id"), &readers)
	data, _ := json.Marshal(finalEvent(code, err))
	end, done := context.WithTimeout(ctx, 5*time.Second)
	defer done()
	_ = conn.Write(end, websocket.MessageText, data)
}

// @Summary Open an ephemeral run over WebSocket
// @Description Same terminal protocol, with a sandbox creation object in the first text message. Cleanup precedes exit.
// @Tags commands
// @Success 101 {string} string "Switching Protocols"
// @Security ApiKeyAuth
// @Router /runs/terminal [get]
func (h *Handler) runTerminal(c *gin.Context) { h.terminal(c) }

func (h *Handler) serveTerminal(ctx context.Context, conn *websocket.Conn, id string, readers *sync.WaitGroup) (int, error) {
	conn.SetReadLimit(models.MaxRequestBytes)
	open, finish := context.WithTimeout(ctx, bodyReadTimeout)
	kind, data, err := conn.Read(open)
	finish()
	if err != nil {
		return 0, err
	}
	var req models.TerminalRequest
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if kind != websocket.MessageText || dec.Decode(&req) != nil || dec.Decode(new(any)) != io.EOF ||
		req.Type != "start" || (req.Width == 0) != (req.Height == 0) || (id == "") != (req.Sandbox != nil) {
		return 0, errors.New("invalid terminal start message")
	}
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	conn.SetReadLimit(32 << 10)
	send := func(channel string, payload []byte) error {
		prefix := byte(1)
		if channel == "stderr" {
			prefix = 2
		}
		write, done := context.WithTimeout(ctx, 30*time.Second)
		defer done()
		err := conn.Write(write, websocket.MessageBinary, append([]byte{prefix}, payload...))
		if err != nil {
			cancel(err)
		}
		return err
	}
	streams := sandbox.Session{Window: sandbox.Window{Width: req.Width, Height: req.Height}, Out: runWriter{"stdout", send}, Err: runWriter{"stderr", send}}
	resize := make(chan sandbox.Window, 1)
	if req.Width != 0 {
		streams.Resize = resize
	}
	reader, writer := net.Pipe()
	defer reader.Close()
	if req.Interactive {
		streams.Input = reader
	}
	// Keep a reader even after EOF so disconnects cancel silent runs. The
	// caller closes the connection after delivering the final status.
	readers.Go(func() {
		defer writer.Close()
		if err := readTerminal(ctx, conn, writer, req, resize); err != nil {
			cancel(err)
		}
	})
	code, err := h.app.executeSession(ctx, id, req.Exec, req.Sandbox, streams)
	if ctx.Err() != nil && (err == nil || errors.Is(err, context.Canceled)) {
		return 0, context.Cause(ctx)
	}
	return code, err
}

func readTerminal(ctx context.Context, conn *websocket.Conn, stdin net.Conn, req models.TerminalRequest, resize chan sandbox.Window) error {
	input := req.Interactive
	for {
		// A canceled Read closes the connection, so keep reading until
		// terminal() sends the final result and closes the socket.
		kind, data, err := conn.Read(context.WithoutCancel(ctx))
		if err != nil {
			return err
		}
		if kind == websocket.MessageBinary && input {
			if len(data) == 0 {
				continue
			}
			// A guest that stops consuming input must not prevent disconnect
			// detection indefinitely, even if it never produces output.
			_ = stdin.SetWriteDeadline(time.Now().Add(30 * time.Second))
			if _, err := stdin.Write(data); err != nil {
				if errors.Is(err, io.ErrClosedPipe) {
					return nil
				}
				return err
			}
			continue
		}
		var control models.TerminalControl
		if kind != websocket.MessageText || json.Unmarshal(data, &control) != nil {
			return errors.New("invalid terminal message")
		}
		switch {
		case control.Type == "eof" && input:
			input = false
			_ = stdin.Close()
		case control.Type == "resize" && req.Width != 0 && control.Width > 0 && control.Height > 0:
			// Replace stale dimensions instead of blocking the socket reader.
			select {
			case <-resize:
			default:
			}
			select {
			case resize <- sandbox.Window{Width: control.Width, Height: control.Height}:
			case <-ctx.Done():
				return ctx.Err()
			}
		default:
			return errors.New("invalid terminal control")
		}
	}
}
