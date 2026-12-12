package client

import (
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strings"
	"time"

	"opensbx/internal/transfer"
)

// UploadTransfer streams raw binary or tar data to an exact guest destination.
func (c *Client) UploadTransfer(ctx context.Context, id, guestPath, mediaType string, executable bool, body io.Reader) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Minute)
	defer cancel()
	if mediaType != "application/octet-stream" && mediaType != "application/x-tar" {
		return errors.New("unsupported transfer content type")
	}
	if body == nil {
		return errors.New("transfer body is required")
	}
	query := url.Values{"path": []string{guestPath}}
	if executable {
		query.Set("executable", "true")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, "http://"+c.addr+Path("sandboxes", id, "files", "transfer")+"?"+query.Encode(), io.LimitReader(body, transfer.MaxTransferBytes+1))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", mediaType)
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	res, err := c.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return c.failure(err, http.MethodPut, true)
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		msg, _ := io.ReadAll(io.LimitReader(res.Body, 64*1024))
		return fmt.Errorf("OpenSBX at %s: HTTP %d: %s", c.addr, res.StatusCode, c.safeText(strings.TrimSpace(string(msg))))
	}
	_, err = io.Copy(io.Discard, res.Body)
	if err != nil {
		return c.failure(err, http.MethodPut, true)
	}
	return nil
}

// DownloadTransfer streams the archive response and requires the server's
// completion trailer; an interrupted/partial archive is never reported as done.
func (c *Client) DownloadTransfer(ctx context.Context, id, guestPath string, dst io.Writer) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Minute)
	defer cancel()
	query := url.Values{"path": []string{guestPath}}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+c.addr+Path("sandboxes", id, "files", "transfer")+"?"+query.Encode(), nil)
	if err != nil {
		return err
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	res, err := c.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return c.failure(err, http.MethodGet, false)
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		msg, _ := io.ReadAll(io.LimitReader(res.Body, 64*1024))
		return fmt.Errorf("OpenSBX at %s: HTTP %d: %s", c.addr, res.StatusCode, c.safeText(strings.TrimSpace(string(msg))))
	}
	media, _, err := mime.ParseMediaType(res.Header.Get("Content-Type"))
	if err != nil || media != "application/x-tar" {
		return errors.New("expected a tar transfer from OpenSBX")
	}
	n, copyErr := io.Copy(dst, io.LimitReader(res.Body, transfer.MaxTransferBytes+1))
	if copyErr != nil {
		return fmt.Errorf("download transfer: %w", copyErr)
	}
	if n > transfer.MaxTransferBytes {
		return fmt.Errorf("download transfer exceeds %d byte limit", transfer.MaxTransferBytes)
	}
	if res.Trailer.Get("X-OpenSBX-Transfer-Status") != "complete" {
		return errors.New("transfer did not complete successfully; destination must not be published")
	}
	return nil
}
