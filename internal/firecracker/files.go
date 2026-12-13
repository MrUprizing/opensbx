//go:build linux

package firecracker

import (
	"context"

	gp "opensbx/internal/guestprotocol"
	"opensbx/internal/sandbox"
)

func (c *Client) guestFile(ctx context.Context, id, kind, path, content string) (string, error) {
	if err := gp.ValidatePath(path); err != nil || len(content) > gp.MaxFile {
		return "", sandbox.ErrInvalidInput
	}
	g, err := c.dialGuest(ctx, id)
	if err != nil {
		return "", err
	}
	defer g.Close()
	reply, err := g.call(gp.Frame{Kind: kind, Path: path, Data: []byte(content)}, "file")
	if err != nil {
		return "", err
	}
	return string(reply.Data), nil
}

func (c *Client) ReadFile(ctx context.Context, id, path string) (string, error) {
	return c.guestFile(ctx, id, "read", path, "")
}
func (c *Client) WriteFile(ctx context.Context, id, path, content string) error {
	_, err := c.guestFile(ctx, id, "write", path, content)
	return err
}
func (c *Client) DeleteFile(ctx context.Context, id, path string) error {
	_, err := c.guestFile(ctx, id, "delete", path, "")
	return err
}
func (c *Client) ListDir(ctx context.Context, id, path string) (string, error) {
	return c.guestFile(ctx, id, "list", path, "")
}
