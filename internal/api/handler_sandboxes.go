package api

import (
	"encoding/json"
	"io"
	"net/http"

	"opensbx/models"

	"github.com/gin-gonic/gin"
)

// listSandboxes handles GET /v1/sandboxes.
// @Summary      List sandboxes
// @Param        display query bool false "Include original image references"
// @Description  List all sandboxes (running and stopped).
// @Tags         sandboxes
// @Produce      json
// @Success      200  {object}  map[string]interface{}  "List of sandboxes"
// @Failure      500  {object}  ErrorResponse
// @Security     ApiKeyAuth
// @Router       /sandboxes [get]
func (h *Handler) listSandboxes(c *gin.Context) {
	items, err := h.app.list(c.Request.Context(), c.Query("display") == "true")
	if err != nil {
		internalError(c, err)
		return
	}

	if len(items) == 0 {
		c.JSON(http.StatusOK, gin.H{"sandboxes": items, "message": "no sandboxes found"})
		return
	}

	c.JSON(http.StatusOK, gin.H{"sandboxes": items})
}

// createSandbox handles POST /v1/sandboxes.
// @Summary      Create a sandbox
// @Description  Create from a prepared local OCI image. Use /sandboxes/secure with an explicit policy to reject older servers without security support.
// @Tags         sandboxes
// @Accept       json
// @Produce      json
// @Param        body  body      models.CreateSandboxRequest  true  "Sandbox configuration"
// @Success      201   {object}  models.CreateSandboxResponse
// @Failure      400   {object}  ErrorResponse
// @Failure      408   {object}  ErrorResponse
// @Failure      413   {object}  ErrorResponse
// @Failure      500   {object}  ErrorResponse
// @Security     ApiKeyAuth
// @Router       /sandboxes [post]
// @Router       /sandboxes/secure [post]
func (h *Handler) createSandbox(c *gin.Context) {
	var req models.CreateSandboxRequest
	decoder := json.NewDecoder(c.Request.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&req); err != nil || req.Image == "" || decoder.Decode(new(any)) != io.EOF {
		badRequest(c, "expected one sandbox request with an image and recognized fields")
		return
	}
	if c.FullPath() == "/v1/sandboxes/secure" && !req.HasSecurityOptions() {
		badRequest(c, "explicit security options or resource limits required")
		return
	}

	if violation := checkCreateLimits(req.Timeout, req.Resources); violation != nil {
		badRequest(c, violation.rest)
		return
	}

	result, err := h.app.Create(c.Request.Context(), req)
	if err != nil {
		internalError(c, err)
		return
	}

	c.JSON(http.StatusCreated, result)
}

// getSandbox handles GET /v1/sandboxes/:id.
// @Summary      Inspect a sandbox
// @Description  Returns detailed info about the sandbox including ports, resources, and expiration.
// @Tags         sandboxes
// @Produce      json
// @Param        id   path      string  true  "Sandbox ID"
// @Success      200  {object}  models.SandboxDetail
// @Failure      404  {object}  ErrorResponse
// @Failure      500  {object}  ErrorResponse
// @Security     ApiKeyAuth
// @Router       /sandboxes/{id} [get]
func (h *Handler) getSandbox(c *gin.Context) {
	info, err := h.app.Inspect(c.Request.Context(), c.Param("id"))
	if err != nil {
		internalError(c, err)
		return
	}

	c.JSON(http.StatusOK, info)
}

// startSandbox handles POST /v1/sandboxes/:id/start.
// @Summary      Start a sandbox
// @Description  Start a stopped sandbox. Returns the port mappings and a fresh expiration timer.
// @Tags         sandboxes
// @Produce      json
// @Param        id   path      string  true  "Sandbox ID"
// @Success      200  {object}  models.RestartResponse
// @Failure      404  {object}  ErrorResponse
// @Failure      500  {object}  ErrorResponse
// @Security     ApiKeyAuth
// @Router       /sandboxes/{id}/start [post]
func (h *Handler) startSandbox(c *gin.Context) {
	result, err := h.app.Start(c.Request.Context(), c.Param("id"))
	if err != nil {
		internalError(c, err)
		return
	}

	c.JSON(http.StatusOK, result)
}

// stopSandbox handles POST /v1/sandboxes/:id/stop.
// @Summary      Stop a sandbox
// @Description  Gracefully stop a running sandbox.
// @Tags         sandboxes
// @Produce      json
// @Param        id   path      string  true  "Sandbox ID"
// @Success      200  {object}  map[string]string  "status: stopped"
// @Failure      404  {object}  ErrorResponse
// @Failure      500  {object}  ErrorResponse
// @Security     ApiKeyAuth
// @Router       /sandboxes/{id}/stop [post]
func (h *Handler) stopSandbox(c *gin.Context) {
	if err := h.app.Stop(c.Request.Context(), c.Param("id")); err != nil {
		internalError(c, err)
		return
	}

	c.JSON(http.StatusOK, gin.H{"status": "stopped"})
}

// restartSandbox handles POST /v1/sandboxes/:id/restart.
// @Summary      Restart a sandbox
// @Description  Restart a sandbox (stop + start). Returns the new port mappings and a fresh expiration timer.
// @Tags         sandboxes
// @Produce      json
// @Param        id   path      string  true  "Sandbox ID"
// @Success      200  {object}  models.RestartResponse
// @Failure      404  {object}  ErrorResponse
// @Failure      500  {object}  ErrorResponse
// @Security     ApiKeyAuth
// @Router       /sandboxes/{id}/restart [post]
func (h *Handler) restartSandbox(c *gin.Context) {
	result, err := h.app.Restart(c.Request.Context(), c.Param("id"))
	if err != nil {
		internalError(c, err)
		return
	}

	c.JSON(http.StatusOK, result)
}

// deleteSandbox handles DELETE /v1/sandboxes/:id.
// @Summary      Delete a sandbox
// @Description  Force-remove a sandbox regardless of its state.
// @Tags         sandboxes
// @Param        id   path      string  true  "Sandbox ID"
// @Success      204  "No Content"
// @Failure      404  {object}  ErrorResponse
// @Failure      500  {object}  ErrorResponse
// @Security     ApiKeyAuth
// @Router       /sandboxes/{id} [delete]
func (h *Handler) deleteSandbox(c *gin.Context) {
	if err := h.app.Remove(c.Request.Context(), c.Param("id")); err != nil {
		internalError(c, err)
		return
	}

	c.Status(http.StatusNoContent)
}

// getStats handles GET /v1/sandboxes/:id/stats.
// @Summary      Get container stats
// @Description  Returns a snapshot of CPU, memory and process usage for the sandbox.
// @Tags         sandboxes
// @Produce      json
// @Param        id   path      string  true  "Sandbox ID"
// @Success      200  {object}  models.SandboxStats
// @Failure      404  {object}  ErrorResponse
// @Failure      500  {object}  ErrorResponse
// @Security     ApiKeyAuth
// @Router       /sandboxes/{id}/stats [get]
func (h *Handler) getStats(c *gin.Context) {
	stats, err := h.app.Stats(c.Request.Context(), c.Param("id"))
	if err != nil {
		internalError(c, err)
		return
	}

	c.JSON(http.StatusOK, stats)
}

// pauseSandbox handles POST /v1/sandboxes/:id/pause.
// @Summary      Pause a sandbox
// @Description  Freeze all processes inside the sandbox.
// @Tags         sandboxes
// @Produce      json
// @Param        id   path      string  true  "Sandbox ID"
// @Success      200  {object}  map[string]string  "status: paused"
// @Failure      404  {object}  ErrorResponse
// @Failure      500  {object}  ErrorResponse
// @Security     ApiKeyAuth
// @Router       /sandboxes/{id}/pause [post]
func (h *Handler) pauseSandbox(c *gin.Context) {
	if err := h.app.Pause(c.Request.Context(), c.Param("id")); err != nil {
		internalError(c, err)
		return
	}

	c.JSON(http.StatusOK, gin.H{"status": "paused"})
}

// resumeSandbox handles POST /v1/sandboxes/:id/resume.
// @Summary      Resume a sandbox
// @Description  Resume a paused sandbox.
// @Tags         sandboxes
// @Produce      json
// @Param        id   path      string  true  "Sandbox ID"
// @Success      200  {object}  map[string]string  "status: resumed"
// @Failure      404  {object}  ErrorResponse
// @Failure      500  {object}  ErrorResponse
// @Security     ApiKeyAuth
// @Router       /sandboxes/{id}/resume [post]
func (h *Handler) resumeSandbox(c *gin.Context) {
	if err := h.app.Resume(c.Request.Context(), c.Param("id")); err != nil {
		internalError(c, err)
		return
	}

	c.JSON(http.StatusOK, gin.H{"status": "resumed"})
}

// renewExpiration handles POST /v1/sandboxes/:id/renew-expiration.
// @Summary      Renew sandbox expiration
// @Description  Reset the auto-stop timer for a sandbox.
// @Tags         sandboxes
// @Accept       json
// @Produce      json
// @Param        id    path      string                          true  "Sandbox ID"
// @Param        body  body      models.RenewExpirationRequest   true  "New timeout"
// @Success      200   {object}  models.RenewExpirationResponse
// @Failure      409   {object}  ErrorResponse "Sandbox is stopped"
// @Failure      400   {object}  ErrorResponse
// @Failure      404   {object}  ErrorResponse
// @Failure      500   {object}  ErrorResponse
// @Security     ApiKeyAuth
// @Router       /sandboxes/{id}/renew-expiration [post]
func (h *Handler) renewExpiration(c *gin.Context) {
	var req models.RenewExpirationRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		badRequest(c, err.Error())
		return
	}

	if req.Timeout <= 0 {
		badRequest(c, "timeout must be > 0")
		return
	}

	if err := h.app.RenewExpiration(c.Request.Context(), c.Param("id"), req.Timeout); err != nil {
		internalError(c, err)
		return
	}

	c.JSON(http.StatusOK, models.RenewExpirationResponse{Status: "renewed", Timeout: req.Timeout})
}

// getSandboxNetwork handles GET /v1/sandboxes/:id/network.
// @Summary      Get sandbox network routing
// @Description  Returns the selected main proxy port and current container-to-host port mapping.
// @Tags         sandboxes
// @Produce      json
// @Param        id   path      string  true  "Sandbox ID"
// @Success      200  {object}  models.SandboxNetwork
// @Failure      404  {object}  ErrorResponse
// @Failure      500  {object}  ErrorResponse
// @Security     ApiKeyAuth
// @Router       /sandboxes/{id}/network [get]
func (h *Handler) getSandboxNetwork(c *gin.Context) {
	network, err := h.app.GetNetwork(c.Request.Context(), c.Param("id"))
	if err != nil {
		internalError(c, err)
		return
	}

	c.JSON(http.StatusOK, network)
}
