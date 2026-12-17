package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"sync"
	"unicode/utf8"

	"opensbx/internal/sandbox"
	"opensbx/models"

	"github.com/gin-gonic/gin"
)

// streamLogs streams stdout/stderr as ND-JSON lines until the command finishes.
func (h *Handler) streamLogs(c *gin.Context, sandboxID, cmdID string) {
	stdoutR, stderrR, err := h.app.StreamCommandLogs(
		c.Request.Context(), sandboxID, cmdID,
	)
	if err != nil {
		internalError(c, err)
		return
	}
	ctx, cancel := context.WithCancel(c.Request.Context())
	var wg sync.WaitGroup
	defer func() {
		cancel()
		_ = stdoutR.Close()
		_ = stderrR.Close()
		wg.Wait()
	}()

	c.Header("Content-Type", "application/x-ndjson")
	c.Status(http.StatusOK)
	flusher, _ := c.Writer.(http.Flusher)
	enc := json.NewEncoder(c.Writer)
	// Quiet commands must publish stream headers before their first output.
	if flusher != nil {
		flusher.Flush()
	}

	type logLine struct {
		Type string `json:"type"`
		Data string `json:"data"`
	}

	// Read from both streams concurrently, write as ND-JSON.
	lines := make(chan logLine, 64)
	readStream := func(r io.ReadCloser, streamType string) {
		// Read available bytes, not lines: progress without a newline must be live.
		// Only an incomplete final UTF-8 rune can carry into the next read.
		buffer := make([]byte, 32*1024)
		carry, emptyReads := 0, 0
		send := func(kind, data string) bool {
			select {
			case lines <- logLine{Type: kind, Data: data}:
				return true
			case <-ctx.Done():
				return false
			}
		}
		for {
			n, err := r.Read(buffer[carry:])
			if n == 0 && err == nil {
				emptyReads++
				if emptyReads < 100 {
					continue
				}
				err = io.ErrNoProgress
			} else {
				emptyReads = 0
			}
			total, end := carry+n, 0
			invalid := false
			for end < total && utf8.FullRune(buffer[end:total]) {
				rune, size := utf8.DecodeRune(buffer[end:total])
				if rune == utf8.RuneError && size == 1 {
					invalid = true
					break
				}
				end += size
			}
			if end > 0 && !send(streamType, string(buffer[:end])) {
				return
			}
			if invalid || err == io.EOF && end != total {
				send("error", streamType+" log source contains invalid or incomplete UTF-8 text")
				return
			}
			carry = copy(buffer, buffer[end:total])
			if err != nil {
				// Only a bare EOF is a clean end. An attach failure can wrap EOF.
				if err != io.EOF {
					message := streamType + " log source read failed"
					if errors.Is(err, sandbox.ErrLogTruncated) {
						message = streamType + " logs truncated: retained output was overwritten; full history is unavailable"
					} else if errors.Is(err, io.ErrUnexpectedEOF) {
						message = streamType + " logs truncated: incomplete source stream"
					}
					send("error", message)
				}
				return
			}
		}
	}

	wg.Add(2)
	go func() { defer wg.Done(); readStream(stdoutR, "stdout") }()
	go func() { defer wg.Done(); readStream(stderrR, "stderr") }()
	go func() { wg.Wait(); close(lines) }()

	for {
		select {
		case <-ctx.Done():
			return
		case line, ok := <-lines:
			if !ok || c.IsAborted() {
				return
			}
			if err := enc.Encode(line); err != nil {
				return
			}
			if flusher != nil {
				flusher.Flush()
			}
			if line.Type == "error" {
				return
			}
		}
	}
}

// streamWait streams ND-JSON with command status when started and when finished.
func (h *Handler) streamWait(c *gin.Context, sandboxID, cmdID string) {
	c.Header("Content-Type", "application/x-ndjson")
	c.Status(http.StatusOK)
	flusher, _ := c.Writer.(http.Flusher)
	enc := json.NewEncoder(c.Writer)

	// Emit initial status.
	cmd, err := h.app.GetCommand(c.Request.Context(), sandboxID, cmdID)
	if err != nil {
		return
	}
	// A stored exit alone does not certify that the observer succeeded.
	// Clients accept the first terminal record, so only Wait may emit it.
	if cmd.ExitCode == nil {
		if err := enc.Encode(models.CommandResponse{Command: cmd}); err != nil {
			return
		}
	}
	if flusher != nil {
		flusher.Flush()
	}

	// Wait for completion.
	cmd, err = h.app.WaitCommand(c.Request.Context(), sandboxID, cmdID)
	if err != nil {
		return
	}
	enc.Encode(models.CommandResponse{Command: cmd})
	if flusher != nil {
		flusher.Flush()
	}
}
