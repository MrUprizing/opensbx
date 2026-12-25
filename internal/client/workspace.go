package client

import (
	"bytes"
	"context"
	"errors"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"time"

	"opensbx/models"
)

const workspaceTimeout = 30 * time.Minute

// CreateWorkspace streams a staged tar in the same request as the sandbox options.
func (c *Client) CreateWorkspace(ctx context.Context, req models.CreateWorkspaceRequest, archive io.Reader) (models.CreateSandboxResponse, error) {
	var result models.CreateSandboxResponse
	if archive == nil {
		return result, errors.New("workspace archive is required")
	}
	config, err := marshalRequest(req)
	if err != nil {
		return result, err
	}

	// Buffer only the multipart framing and config. Insert the archive before
	// the closing boundary without a producer goroutine or a replayable body.
	var framing bytes.Buffer
	form := multipart.NewWriter(&framing)
	// All framing writes go to bytes.Buffer, which never returns a write error.
	part, _ := form.CreatePart(textproto.MIMEHeader{
		"Content-Disposition": {`form-data; name="config"`},
		"Content-Type":        {"application/json"},
	})
	_, _ = part.Write(config)
	_, _ = form.CreatePart(textproto.MIMEHeader{
		"Content-Disposition": {`form-data; name="workspace"; filename="workspace.tar"`},
		"Content-Type":        {"application/x-tar"},
	})
	offset := framing.Len()
	_ = form.Close()
	body := io.MultiReader(bytes.NewReader(framing.Bytes()[:offset]), archive, bytes.NewReader(framing.Bytes()[offset:]))
	ctx, cancel := context.WithTimeout(ctx, workspaceTimeout)
	defer cancel()
	res, err := c.openBody(ctx, c.workspaceHTTP, http.MethodPost, Path("sandboxes", "workspace"), form.FormDataContentType(), body)
	if err != nil {
		return result, err
	}
	if err := c.readResponse(res, http.MethodPost, &result); err != nil {
		return models.CreateSandboxResponse{}, err
	}
	return c.createdSandbox(result)
}
