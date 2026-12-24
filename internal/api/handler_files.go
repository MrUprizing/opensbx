package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"opensbx/internal/sandbox"
	"opensbx/models"

	"github.com/gin-gonic/gin"
)

// File backends may wrap a native ID or untrusted guest diagnostics. Only
// expose stable domain errors and the facade's own encoding diagnostics.
func fileError(c *gin.Context, err error) {
	if _, ok := err.(encodingError); ok {
		internalError(c, err)
		return
	}
	switch {
	case errors.Is(err, sandbox.ErrPathNotFound):
		notFound(c, "guest path")
	case errors.Is(err, sandbox.ErrInvalidInput):
		badRequest(c, "invalid guest path, file type or content")
	case errors.Is(err, sandbox.ErrNotRunning):
		conflict(c, sandbox.ErrNotRunning.Error())
	case errors.Is(err, sandbox.ErrNotFound):
		notFound(c, "sandbox")
	case errors.Is(err, sandbox.ErrUnsupported):
		internalError(c, sandbox.ErrUnsupported)
	case errors.Is(err, context.DeadlineExceeded):
		internalError(c, context.DeadlineExceeded)
	default:
		internalError(c, errors.New("file operation failed"))
	}
}

// readFile handles GET /v1/sandboxes/:id/files?path=<path>.
// @Summary      Read a file
// @Description  Returns the content of a file at the given path inside the sandbox.
// @Tags         files
// @Produce      json
// @Param        id    path      string  true  "Sandbox ID"
// @Param        path  query     string  true  "File path inside the sandbox"
// @Success      200   {object}  models.FileReadResponse
// @Failure      422   {object}  ErrorResponse "File content is not UTF-8"
// @Failure      400   {object}  ErrorResponse
// @Failure      404   {object}  ErrorResponse
// @Failure      409   {object}  ErrorResponse "Sandbox is not running"
// @Failure      500   {object}  ErrorResponse
// @Security     ApiKeyAuth
// @Router       /sandboxes/{id}/files [get]
func (h *Handler) readFile(c *gin.Context) {
	path := c.Query("path")
	if path == "" {
		badRequest(c, "path query param is required")
		return
	}

	content, err := h.app.ReadFile(c.Request.Context(), c.Param("id"), path)
	if err != nil {
		fileError(c, err)
		return
	}

	c.JSON(http.StatusOK, models.FileReadResponse{Path: path, Content: content})
}

// writeFile handles PUT /v1/sandboxes/:id/files?path=<path>.
// @Summary      Write a file
// @Description  Write or overwrite a file inside the sandbox. Creates parent directories as needed.
// @Tags         files
// @Accept       json
// @Produce      json
// @Param        id    path      string                  true  "Sandbox ID"
// @Param        path  query     string                  true  "File path inside the sandbox"
// @Param        body  body      models.FileWriteRequest  true  "File content"
// @Success      200   {object}  map[string]string  "path and status"
// @Failure      400   {object}  ErrorResponse
// @Failure      404   {object}  ErrorResponse
// @Failure      409   {object}  ErrorResponse "Sandbox is not running"
// @Failure      500   {object}  ErrorResponse
// @Security     ApiKeyAuth
// @Router       /sandboxes/{id}/files [put]
func (h *Handler) writeFile(c *gin.Context) {
	path := c.Query("path")
	if path == "" {
		badRequest(c, "path query param is required")
		return
	}

	var req struct {
		Content *string `json:"content"`
	}
	decoder := json.NewDecoder(c.Request.Body)
	if err := decoder.Decode(&req); err != nil {
		badRequest(c, err.Error())
		return
	}
	var extra any
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		badRequest(c, "body must contain exactly one JSON object")
		return
	}

	if req.Content == nil {
		badRequest(c, "content must be a string (empty text is allowed)")
		return
	}
	if err := h.app.WriteFile(c.Request.Context(), c.Param("id"), path, *req.Content); err != nil {
		fileError(c, err)
		return
	}

	c.JSON(http.StatusOK, gin.H{"path": path, "status": "written"})
}

// deleteFile handles DELETE /v1/sandboxes/:id/files?path=<path>.
// @Summary      Delete a file
// @Description  Remove a file or directory (recursive) inside the sandbox.
// @Tags         files
// @Param        id    path      string  true  "Sandbox ID"
// @Param        path  query     string  true  "File path inside the sandbox"
// @Success      204  "No Content"
// @Failure      400   {object}  ErrorResponse
// @Failure      404   {object}  ErrorResponse
// @Failure      409   {object}  ErrorResponse "Sandbox is not running"
// @Failure      500   {object}  ErrorResponse
// @Security     ApiKeyAuth
// @Router       /sandboxes/{id}/files [delete]
func (h *Handler) deleteFile(c *gin.Context) {
	path := c.Query("path")
	if path == "" {
		badRequest(c, "path query param is required")
		return
	}

	if err := h.app.DeleteFile(c.Request.Context(), c.Param("id"), path); err != nil {
		fileError(c, err)
		return
	}

	c.Status(http.StatusNoContent)
}

// listDir handles GET /v1/sandboxes/:id/files/list?path=<path>.
// @Summary      List a directory
// @Description  Returns the output of ls -la for the given directory. Defaults to root (/).
// @Tags         files
// @Produce      json
// @Param        id    path      string  true   "Sandbox ID"
// @Param        path  query     string  false  "Directory path (default: /)"
// @Success      200   {object}  models.FileListResponse
// @Failure      422   {object}  ErrorResponse "Directory listing is not UTF-8"
// @Failure      400   {object}  ErrorResponse
// @Failure      404   {object}  ErrorResponse
// @Failure      409   {object}  ErrorResponse "Sandbox is not running"
// @Failure      500   {object}  ErrorResponse
// @Security     ApiKeyAuth
// @Router       /sandboxes/{id}/files/list [get]
func (h *Handler) listDir(c *gin.Context) {
	path := c.DefaultQuery("path", "/")

	output, err := h.app.ListDir(c.Request.Context(), c.Param("id"), path)
	if err != nil {
		fileError(c, err)
		return
	}

	c.JSON(http.StatusOK, models.FileListResponse{Path: path, Output: output})
}
