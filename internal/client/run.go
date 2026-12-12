package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/muesli/cancelreader"
	"opensbx/models"
)

func (c *Client) finish(event models.RunEvent) (int, error) {
	if event.Type == "error" && event.Error != "" {
		return 0, errors.New(c.safeText(event.Error))
	}
	if event.Type != "exit" || event.ExitCode == nil || *event.ExitCode < 0 || *event.ExitCode > 255 {
		return 0, errors.New("missing or invalid guest exit status")
	}
	return *event.ExitCode, nil
}

func (c *Client) Run(ctx context.Context, req models.RunRequest, stdout, stderr io.Writer) (int, error) {
	res, err := c.open(ctx, c.http, http.MethodPost, Path("runs"), req)
	if err != nil {
		return 0, err
	}
	defer res.Body.Close()
	if media, _, _ := mime.ParseMediaType(res.Header.Get("Content-Type")); media != "application/x-ndjson" {
		return 0, errors.New("expected an NDJSON run response; execution outcome is uncertain")
	}
	records := streamRecords(res.Body)
	for {
		var event models.RunEvent
		if err := decodeRecord(records, &event); err != nil {
			return 0, fmt.Errorf("run ended before confirmed exit and cleanup: %w", err)
		}
		dst := stdout
		switch event.Type {
		case "stdout":
		case "stderr":
			dst = stderr
		default:
			return c.finish(event)
		}
		if _, err := dst.Write(event.Data); err != nil {
			return 0, err
		}
	}
}

func (c *Client) Terminal(ctx context.Context, id string, req models.TerminalRequest, stdin io.Reader, stdout, stderr io.Writer, size func() (uint16, uint16)) (int, error) {
	path := Path("runs", "terminal")
	if id != "" {
		path = Path("sandboxes", id, "terminal")
	}
	start, err := json.Marshal(req)
	if err != nil {
		return 0, err
	}
	if len(start) > models.MaxRequestBytes {
		return 0, errors.New("terminal request exceeds 1 MiB")
	}
	headers := make(http.Header)
	if c.token != "" {
		headers.Set("Authorization", "Bearer "+c.token)
	}
	var input cancelreader.CancelReader
	if req.Interactive {
		input, err = cancelreader.NewReader(stdin)
		if err != nil {
			return 0, err
		}
		defer input.Close()
	}
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	conn, _, err := websocket.Dial(ctx, "ws://"+c.addr+path, &websocket.DialOptions{HTTPClient: c.streamHTTP, HTTPHeader: headers})
	if err != nil {
		return 0, errors.New(c.safeText(err.Error()))
	}
	defer conn.CloseNow()
	conn.SetReadLimit(MaxStreamFrameBytes)
	if err := conn.Write(ctx, websocket.MessageText, start); err != nil {
		return 0, err
	}
	var wg sync.WaitGroup
	defer func() {
		cancel(nil)
		if input != nil && !input.Cancel() {
			// A non-pollable pipe (including an io.Pipe) may be waiting for
			// input after the guest has already exited.
			if _, console := stdin.(cancelreader.File); !console {
				if closer, ok := stdin.(io.Closer); ok {
					_ = closer.Close()
				}
			}
		}
		wg.Wait()
	}()
	if input != nil {
		wg.Go(func() {
			buffer := make([]byte, 32<<10)
			for {
				n, err := input.Read(buffer)
				if n > 0 {
					if e := conn.Write(ctx, websocket.MessageBinary, buffer[:n]); e != nil {
						cancel(e)
						return
					}
				}
				if err != nil {
					if errors.Is(err, io.EOF) {
						err = conn.Write(ctx, websocket.MessageText, []byte(`{"type":"eof"}`))
					}
					if err != nil {
						cancel(err)
					}
					return
				}
			}
		})
	}
	if size != nil {
		wg.Go(func() {
			ticker := time.NewTicker(150 * time.Millisecond)
			defer ticker.Stop()
			width, height := req.Width, req.Height
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					w, h := size()
					if w == 0 || h == 0 || w == width && h == height {
						continue
					}
					frame, _ := json.Marshal(models.TerminalControl{Type: "resize", Width: w, Height: h})
					if err := conn.Write(ctx, websocket.MessageText, frame); err != nil {
						cancel(err)
						return
					}
					width, height = w, h
				}
			}
		})
	}
	for {
		kind, data, err := conn.Read(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return 0, context.Cause(ctx)
			}
			return 0, fmt.Errorf("terminal disconnected before confirmed exit: %w", err)
		}
		if kind == websocket.MessageText {
			var event models.RunEvent
			if err := json.Unmarshal(data, &event); err != nil {
				return 0, err
			}
			return c.finish(event)
		}
		if len(data) < 1 || data[0] != 1 && data[0] != 2 {
			return 0, errors.New("invalid terminal output channel")
		}
		dst := stdout
		if data[0] == 2 {
			dst = stderr
		}
		if _, err := dst.Write(data[1:]); err != nil {
			return 0, err
		}
	}
}
