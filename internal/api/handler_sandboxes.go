package api

import (
	"context"
	"net/http"
	"net/url"

	"opensbx/internal/sandbox"
	"opensbx/models"

	"github.com/gin-gonic/gin"
)

// listSandboxes handles GET /v1/sandboxes.
// @Summary      List sandboxes
// @Param        display query bool false "Include original image references"
// @Param        tag query []string false "KEY=VALUE filter. Repeat to match all tags; keys must be unique." collectionFormat(multi)
// @Description  List all sandboxes (running and stopped).
// @Tags         sandboxes
// @Produce      json
// @Success      200  {object}  sandboxList  "List of sandboxes"
// @Failure      400  {object}  ErrorResponse
// @Failure      500  {object}  ErrorResponse
// @Security     ApiKeyAuth
// @Router       /sandboxes [get]
func (h *Handler) listSandboxes(c *gin.Context) {
	query, err := url.ParseQuery(c.Request.URL.RawQuery)
	display := query.Get("display")
	if err != nil || len(query["display"]) > 1 || query.Has("display") && display != "true" && display != "false" {
		badRequest(c, "invalid sandbox query")
		return
	}
	for key := range query {
		if key != "tag" && key != "display" {
			badRequest(c, "expected only tag and display query parameters")
			return
		}
	}
	filters, err := sandbox.ParseTags(query["tag"])
	if err != nil {
		internalError(c, err)
		return
	}
	items, err := h.app.list(c.Request.Context(), display == "true", filters)
	if err != nil {
		internalError(c, err)
		return
	}

	result := sandboxList{Sandboxes: items}
	if len(items) == 0 {
		result.Message = "no sandboxes found"
	}
	c.JSON(http.StatusOK, result)
}

type sandboxList struct {
	Sandboxes []models.SandboxSummary `json:"sandboxes"`
	Message   string                  `json:"message,omitempty"`
}

// @Summary Resolve a sandbox name, public ID or ID prefix
// @Description Return up to two published identities. Exact matches take precedence. Zero means missing and two means ambiguous.
// @Tags sandboxes
// @Param target query string true "Exact name, public ID or public ID prefix"
// @Produce json
// @Success 200 {object} models.SandboxMatches
// @Failure 400,500 {object} ErrorResponse
// @Security ApiKeyAuth
// @Router /sandboxes/resolve [get]
func (h *Handler) resolveSandbox(c *gin.Context) {
	query, err := url.ParseQuery(c.Request.URL.RawQuery)
	if err != nil || len(query) != 1 || len(query["target"]) != 1 || query.Get("target") == "" {
		badRequest(c, "expected one nonempty target")
		return
	}
	result, err := h.app.ResolveTarget(c.Request.Context(), query.Get("target"))
	if err != nil {
		internalError(c, err)
		return
	}
	c.JSON(http.StatusOK, result)
}

// createSandbox handles POST /v1/sandboxes.
// @Summary      Create a sandbox
// @Description  Create from a prepared local OCI image, with optional name, tags and isolation controls.
// @Tags         sandboxes
// @Accept       json
// @Produce      json
// @Param        body  body      models.CreateSandboxRequest  true  "Sandbox configuration"
// @Success      201   {object}  models.CreateSandboxResponse
// @Failure      400   {object}  ErrorResponse
// @Failure      408   {object}  ErrorResponse
// @Failure      409   {object}  ErrorResponse
// @Failure      413   {object}  ErrorResponse
// @Failure      500   {object}  ErrorResponse
// @Security     ApiKeyAuth
// @Router       /sandboxes [post]
func (h *Handler) createSandbox(c *gin.Context) {
	var req models.CreateSandboxRequest
	if decodeSandboxJSON(c.Request.Body, &req) != nil {
		badRequest(c, "expected one sandbox request with recognized fields")
		return
	}
	result, err := h.app.Create(c.Request.Context(), req)
	if err != nil {
		internalError(c, err)
		return
	}
	c.JSON(http.StatusCreated, result)
}

// @Summary      Ensure a named sandbox exists
// @Description  Requires name and image. Creates a missing sandbox, reuses a match or starts a stopped match when start is true. Existing tags are preserved. Image, isolation, mount or snapshot policy mismatches return 409.
// @Tags         sandboxes
// @Accept       json
// @Produce      json
// @Param        body  body      models.EnsureSandboxRequest  true  "Named sandbox configuration"
// @Success      201   {object}  models.CreateSandboxResponse "Created"
// @Success      200   {object}  models.CreateSandboxResponse "Reused or started"
// @Failure      400,404,408,409,413,500 {object} ErrorResponse
// @Security     ApiKeyAuth
// @Router       /sandboxes/ensure [post]
func (h *Handler) ensureSandbox(c *gin.Context) {
	var req models.EnsureSandboxRequest
	if decodeSandboxJSON(c.Request.Body, &req) != nil {
		badRequest(c, "expected one ensure request with recognized fields")
		return
	}
	result, err := h.app.Ensure(c.Request.Context(), req)
	if err != nil {
		internalError(c, err)
		return
	}
	status := http.StatusOK
	if result.Action == "created" {
		status = http.StatusCreated
	}
	c.JSON(status, result)
}

// @Summary      Replace all sandbox tags
// @Description  Send {"tags":{}} to clear the tag set.
// @Tags         sandboxes
// @Accept       json
// @Produce      json
// @Param        id path string true "Sandbox ID"
// @Param        body body models.SandboxTags true "Complete tag set"
// @Success      200 {object} models.SandboxTags
// @Failure      400,404,408,409,413,500 {object} ErrorResponse
// @Security     ApiKeyAuth
// @Router       /sandboxes/{id}/tags [put]
func (h *Handler) setSandboxTags(c *gin.Context) {
	var req models.SandboxTags
	if decodeSandboxJSON(c.Request.Body, &req) != nil {
		badRequest(c, "expected one tags object with unique keys and string values")
		return
	}
	result, err := h.app.SetTags(c.Request.Context(), c.Param("id"), req)
	if err != nil {
		internalError(c, err)
		return
	}
	c.JSON(http.StatusOK, result)
}

// getSandbox handles GET /v1/sandboxes/:id.
// @Summary      Inspect a sandbox
// @Description  Returns detailed info about the sandbox including tags, ports, resources, and expiration.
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
	if !bindOneJSON(c, &req) {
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

// @Summary List the latest 128 sandbox events, sessions and pending work
// @Tags sandboxes
// @Produce json
// @Param id path string true "Sandbox ID"
// @Success 200 {object} models.SandboxEvents
// @Failure 404,500 {object} ErrorResponse
// @Security ApiKeyAuth
// @Router /sandboxes/{id}/events [get]
func (h *Handler) getSandboxEvents(c *gin.Context) {
	history, err := h.app.Events(c.Request.Context(), c.Param("id"))
	if err != nil {
		internalError(c, err)
		return
	}
	c.JSON(http.StatusOK, history)
}

func (f *facade) Events(ctx context.Context, id string) (models.SandboxEvents, error) {
	app, ok := f.app.(sandbox.Diagnostics)
	if !ok {
		return models.SandboxEvents{}, sandbox.ErrUnsupported
	}
	history, err := app.Events(ctx, sandbox.SandboxID(id))
	if err != nil {
		return models.SandboxEvents{}, err
	}
	out := models.SandboxEvents{Events: eventDTOs(history.Events), Sessions: make([]models.SessionRecord, len(history.Sessions))}
	for i, s := range history.Sessions {
		out.Sessions[i] = models.SessionRecord(s)
	}
	if p := history.Pending; p != nil {
		out.Pending = &models.PendingOperation{Kind: p.Kind, CreatedAt: p.CreatedAt, LastAttemptAt: p.LastAttemptAt, LastErrorCode: p.LastErrorCode, RetryCount: p.RetryCount}
	}
	return out, nil
}

func eventDTOs(events []sandbox.Event) []models.SandboxEvent {
	out := make([]models.SandboxEvent, len(events))
	for i, e := range events {
		kind := "sandbox." + e.Type
		switch e.Type {
		case "snapshot":
			kind = "snapshot.created"
		case "command.completed":
			kind = e.Type
		}
		out[i] = models.SandboxEvent{ID: e.ID, SandboxID: e.SandboxID, Name: e.Name, SessionID: e.SessionID, CommandID: e.CommandID,
			ExitCode: e.ExitCode, ExpiresAt: e.ExpiresAt, Type: kind, Reason: e.Reason, OccurredAt: e.OccurredAt, DurationMS: e.DurationMS, SnapshotID: e.SnapshotID}
	}
	return out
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
