package client

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"opensbx/models"
)

// FollowEvents reconnects only this read-only stream. Every new connection
// uses the same guarded loopback transport, including the post-dial check.
func (c *Client) FollowEvents(ctx context.Context, emit func(models.SandboxEvent) error) error {
	cursor := int64(-1)
	for retries := 0; ; retries++ {
		if retries > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(time.Duration(1<<(retries-1)) * 250 * time.Millisecond):
			}
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+c.addr+Path("events"), nil)
		if err != nil {
			return err
		}
		req.Header.Set("Accept", "text/event-stream")
		if cursor >= 0 {
			req.Header.Set("Last-Event-ID", strconv.FormatInt(cursor, 10))
		}
		res, err := c.send(req, c.streamHTTP)
		if err != nil {
			var transport *requestError
			if cursor >= 0 && retries < 5 && errors.As(err, &transport) {
				continue
			}
			return err
		}
		if res.Header.Get("Content-Type") != "text/event-stream" {
			res.Body.Close()
			return errors.New("expected an event stream")
		}
		before := cursor
		err = readEventStream(res.Body, &cursor, emit)
		res.Body.Close()
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			return err
		}
		if cursor != before {
			retries = 0
		}
		if retries >= 5 {
			return errors.New("event stream disconnected; retry events --follow")
		}
	}
}

// The daemon emits one bounded JSON line per event. Advance only at a blank
// line after successful delivery, so a partial frame is replayed in full.
func readEventStream(r io.Reader, cursor *int64, emit func(models.SandboxEvent) error) error {
	scan := bufio.NewScanner(r)
	var id, kind, data string
	for scan.Scan() {
		line := scan.Text()
		if line == "" {
			if kind == "error" {
				return errors.New("event history expired; request a fresh snapshot")
			}
			if id != "" || data != "" || kind != "" {
				n, err := strconv.ParseInt(id, 10, 64)
				if err != nil || n <= 0 || *cursor >= 0 && n != *cursor+1 {
					return errors.New("invalid or non-contiguous event stream")
				}
				if data != "" || kind != "" {
					var e models.SandboxEvent
					if json.Unmarshal([]byte(data), &e) != nil || e.ID != n || kind == "" || kind != e.Type {
						return errors.New("invalid event data")
					}
					if err := emit(e); err != nil {
						return err
					}
				}
				*cursor = n
			}
			id, kind, data = "", "", ""
			continue
		}
		key, value, _ := strings.Cut(line, ": ")
		switch key {
		case "id":
			id = value
		case "event":
			kind = value
		case "data":
			data = value
		}
	}
	return nil
}
