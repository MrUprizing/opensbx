package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net"
	"net/http"
	"os"
	"time"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"opensbx/internal/sandbox"
	"opensbx/internal/transfer"
	"opensbx/internal/workspace"
	"opensbx/models"
)

// @Summary Create a sandbox with a prepared project directory
// @Description Send config first (create JSON plus destination, default /workspace, and optional client-resolved commit), then workspace (application/x-tar). Requires a writable root and no published ports.
// @Tags sandboxes
// @Accept multipart/form-data
// @Produce json
// @Param config formData string true "JSON sandbox configuration (1 MiB maximum)"
// @Param workspace formData file true "Directory contents as application/x-tar (1 GiB maximum)"
// @Success 201 {object} models.CreateSandboxResponse
// @Failure 400,408,409,413,415,500,503 {object} ErrorResponse
// @Security ApiKeyAuth
// @Router /sandboxes/workspace [post]
func (h *Handler) createWorkspace(c *gin.Context) {
	media, params, err := mime.ParseMediaType(c.GetHeader("Content-Type"))
	if err != nil || media != "multipart/form-data" || params["boundary"] == "" {
		c.AbortWithStatus(http.StatusUnsupportedMediaType)
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), transferTimeout)
	defer cancel()
	end, _ := ctx.Deadline()
	controller := http.NewResponseController(c.Writer)
	defer controller.SetReadDeadline(time.Time{})
	body := http.MaxBytesReader(c.Writer, c.Request.Body, transfer.MaxTransferBytes+models.MaxRequestBytes+64*1024)
	reader := multipart.NewReader(idleReader{body, controller, end}, params["boundary"])
	result, err := h.app.readWorkspace(ctx, reader)
	var large *http.MaxBytesError
	var timeout net.Error
	switch {
	case err == nil:
		c.JSON(http.StatusCreated, result)
	case errors.Is(err, errStageBusy):
		c.JSON(http.StatusServiceUnavailable, ErrorResponse{"BUSY", errStageBusy.Error()})
	case errors.As(err, &large):
		c.JSON(http.StatusRequestEntityTooLarge, ErrorResponse{"REQUEST_TOO_LARGE", "workspace upload exceeds size limit"})
	case errors.As(err, &timeout) && timeout.Timeout():
		requestTimeout(c, "workspace creation timed out")
	case errors.Is(err, transfer.ErrInvalidArchive):
		badRequest(c, "invalid workspace archive or protected entry")
	default:
		internalError(c, err)
	}
}

var errWorkspaceParts = fmt.Errorf("%w: expected config JSON followed by one workspace tar", sandbox.ErrInvalidInput)

func workspacePartError(err error) error {
	var large *http.MaxBytesError
	var timeout net.Error
	if errors.As(err, &large) || errors.As(err, &timeout) && timeout.Timeout() {
		return err
	}
	return errWorkspaceParts
}

func (f *facade) readWorkspace(ctx context.Context, reader *multipart.Reader) (models.CreateSandboxResponse, error) {
	var empty models.CreateSandboxResponse
	part, err := reader.NextRawPart()
	if err != nil || part.FormName() != "config" {
		return empty, workspacePartError(err)
	}
	data, err := io.ReadAll(io.LimitReader(part, models.MaxRequestBytes+1))
	if len(data) > models.MaxRequestBytes {
		return empty, &http.MaxBytesError{Limit: models.MaxRequestBytes}
	}
	var req models.CreateWorkspaceRequest
	if err != nil || !validJSONUnicode(data) || decodeSandboxJSON(bytes.NewReader(data), &req) != nil {
		return empty, workspacePartError(err)
	}
	part, err = reader.NextRawPart()
	if err != nil || part.FormName() != "workspace" || part.Header.Get("Content-Type") != "application/x-tar" {
		return empty, workspacePartError(err)
	}
	return f.createWorkspace(ctx, req, part, func() error {
		if _, err := reader.NextRawPart(); err != io.EOF {
			return workspacePartError(err)
		}
		return nil
	})
}

func (f *facade) createWorkspace(ctx context.Context, req models.CreateWorkspaceRequest, body io.Reader, finish func() error) (models.CreateSandboxResponse, error) {
	var result models.CreateSandboxResponse
	app, ok := f.app.(sandbox.WorkspaceService)
	if !ok {
		return result, sandbox.ErrUnsupported
	}
	opts, err := imageOptions(req.CreateSandboxRequest)
	if err != nil {
		return result, err
	}
	if req.Destination == "" {
		req.Destination = "/workspace"
	}
	if !transfer.ValidDestination(req.Destination) {
		return result, fmt.Errorf("%w: expected an absolute, clean destination below /", sandbox.ErrInvalidInput)
	}
	if req.Commit != "" {
		if _, err := hex.DecodeString(req.Commit); len(req.Commit) != 40 || err != nil {
			return result, fmt.Errorf("%w: expected a full Git commit ID", sandbox.ErrInvalidInput)
		}
	}
	excluded := func(name string) bool { return !utf8.ValidString(name) || workspace.Protected(name) }
	digest := sha256.New()
	err = stageUpload(ctx, "tar", body, excluded, digest, func(stage *os.File, size int64) error {
		if finish != nil {
			if err := finish(); err != nil {
				return err
			}
		}
		var err error
		result, err = createdDTO(app.CreateWorkspace(ctx, opts, sandbox.Workspace{
			Commit: req.Commit, Digest: "sha256:" + hex.EncodeToString(digest.Sum(nil)),
			Destination: req.Destination, Archive: stage, Size: size,
		}))
		result.Commit = req.Commit
		return err
	})
	if errors.Is(err, transfer.ErrInvalidArchive) {
		err = errors.Join(sandbox.ErrInvalidInput, err)
	}
	return result, err
}
