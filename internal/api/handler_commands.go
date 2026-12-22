package api

import (
	"net/http"

	"opensbx/models"

	"github.com/gin-gonic/gin"
)

// execCommand handles POST /v1/sandboxes/:id/cmd.
// @Summary      Execute a command
// @Description  Execute a command asynchronously inside the sandbox. Returns a command ID immediately. Use ?wait=true to stream ND-JSON until completion.
// @Description  Command metadata must fit a 1 MiB encoded wait record including terminal fields, even for detached execution.
// @Tags         commands
// @Accept       json
// @Produce      json
// @Param        id    path      string                       true  "Sandbox ID"
// @Param        body  body      models.ExecCommandRequest    true  "Command to execute"
// @Param        wait  query     bool                         false "Block until command finishes (ND-JSON stream)"
// @Success      200   {object}  models.CommandResponse
// @Failure      400   {object}  ErrorResponse
// @Failure      404   {object}  ErrorResponse
// @Failure      409   {object}  ErrorResponse
// @Failure      500   {object}  ErrorResponse
// @Security     ApiKeyAuth
// @Router       /sandboxes/{id}/cmd [post]
func (h *Handler) execCommand(c *gin.Context) {
	var req models.ExecCommandRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		badRequest(c, err.Error())
		return
	}

	cmd, err := h.app.ExecCommand(c.Request.Context(), c.Param("id"), req)
	if err != nil {
		internalError(c, err)
		return
	}

	// If ?wait=true, stream ND-JSON until command finishes.
	if c.Query("wait") == "true" {
		h.streamWait(c, c.Param("id"), cmd.ID)
		return
	}

	c.JSON(http.StatusOK, models.CommandResponse{Command: cmd})
}

// listCommands handles GET /v1/sandboxes/:id/cmd.
// @Summary      List commands
// @Description  Returns all commands executed in the sandbox.
// @Tags         commands
// @Produce      json
// @Param        id   path      string  true  "Sandbox ID"
// @Success      200  {object}  models.CommandListResponse
// @Failure      404  {object}  ErrorResponse
// @Failure      500  {object}  ErrorResponse
// @Security     ApiKeyAuth
// @Router       /sandboxes/{id}/cmd [get]
func (h *Handler) listCommands(c *gin.Context) {
	cmds, err := h.app.ListCommands(c.Request.Context(), c.Param("id"))
	if err != nil {
		internalError(c, err)
		return
	}
	c.JSON(http.StatusOK, models.CommandListResponse{Commands: cmds})
}

// getCommand handles GET /v1/sandboxes/:id/cmd/:cmdId.
// @Summary      Get command status
// @Description  Returns the status of a command. Use ?wait=true to block until the command finishes (ND-JSON stream).
// @Tags         commands
// @Produce      json
// @Param        id      path      string  true  "Sandbox ID"
// @Param        cmdId   path      string  true  "Command ID"
// @Param        wait    query     bool    false "Block until command finishes (ND-JSON stream)"
// @Success      200  {object}  models.CommandResponse
// @Failure      404  {object}  ErrorResponse
// @Failure      500  {object}  ErrorResponse
// @Security     ApiKeyAuth
// @Router       /sandboxes/{id}/cmd/{cmdId} [get]
func (h *Handler) getCommand(c *gin.Context) {
	cmd, err := h.app.GetCommand(c.Request.Context(), c.Param("id"), c.Param("cmdId"))
	if err != nil {
		internalError(c, err)
		return
	}

	// If ?wait=true, block until command finishes.
	if c.Query("wait") == "true" {
		h.streamWait(c, c.Param("id"), c.Param("cmdId"))
		return
	}

	c.JSON(http.StatusOK, models.CommandResponse{Command: cmd})
}

// killCommand handles POST /v1/sandboxes/:id/cmd/:cmdId/kill.
// @Summary      Kill a command
// @Description  Send a POSIX signal to a running command.
// @Tags         commands
// @Accept       json
// @Produce      json
// @Param        id      path      string                     true  "Sandbox ID"
// @Param        cmdId   path      string                     true  "Command ID"
// @Param        body    body      models.KillCommandRequest  true  "Signal to send"
// @Success      200  {object}  models.CommandResponse
// @Failure      400  {object}  ErrorResponse
// @Failure      404  {object}  ErrorResponse
// @Failure      409  {object}  ErrorResponse
// @Failure      500  {object}  ErrorResponse
// @Security     ApiKeyAuth
// @Router       /sandboxes/{id}/cmd/{cmdId}/kill [post]
func (h *Handler) killCommand(c *gin.Context) {
	var req models.KillCommandRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		badRequest(c, err.Error())
		return
	}

	cmd, err := h.app.KillCommand(c.Request.Context(), c.Param("id"), c.Param("cmdId"), req.Signal)
	if err != nil {
		internalError(c, err)
		return
	}

	c.JSON(http.StatusOK, models.CommandResponse{Command: cmd})
}

// getCommandLogs handles GET /v1/sandboxes/:id/cmd/:cmdId/logs.
// @Summary      Get command logs
// @Description  Returns stdout and stderr of a command. By default returns a JSON snapshot. Use ?stream=true to stream as ND-JSON lines in real time.
// @Tags         commands
// @Produce      json
// @Produce      application/x-ndjson
// @Param        id      path      string  true  "Sandbox ID"
// @Param        cmdId   path      string  true  "Command ID"
// @Param        stream  query     bool    false "Stream logs as ND-JSON (default: false)"
// @Success      200  {object}  models.CommandLogsResponse  "JSON snapshot (default)"
// @Failure      404  {object}  ErrorResponse
// @Failure      500  {object}  ErrorResponse
// @Security     ApiKeyAuth
// @Failure      422  {object}  ErrorResponse "Log snapshot is not UTF-8"
// @Router       /sandboxes/{id}/cmd/{cmdId}/logs [get]
func (h *Handler) getCommandLogs(c *gin.Context) {
	sandboxID := c.Param("id")
	cmdID := c.Param("cmdId")

	// Stream mode: ND-JSON real-time logs.
	if c.Query("stream") == "true" {
		h.streamLogs(c, sandboxID, cmdID)
		return
	}

	// Default: JSON snapshot.
	logs, err := h.app.GetCommandLogs(c.Request.Context(), sandboxID, cmdID)
	if err != nil {
		internalError(c, err)
		return
	}

	c.JSON(http.StatusOK, logs)
}
