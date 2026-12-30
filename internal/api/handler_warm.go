package api

import (
	"encoding/json"
	"io"
	"net/http"

	"opensbx/internal/sandbox"
	"opensbx/models"

	"github.com/gin-gonic/gin"
)

func warmDTO(x sandbox.WarmStatus) models.WarmStatus {
	item := models.WarmStatus{Image: x.Image, Network: x.Network, Ready: x.Ready, Target: x.Target, Mode: "auto", Paused: x.Paused}
	if x.Manual {
		item.Mode = "manual"
	}
	if !x.LastUsed.IsZero() {
		item.LastUsed = &x.LastUsed
	}
	return item
}

func warmBody(c *gin.Context, dst any) bool {
	decoder := json.NewDecoder(c.Request.Body)
	decoder.DisallowUnknownFields()
	if decoder.Decode(dst) != nil || decoder.Decode(new(any)) != io.EOF {
		badRequest(c, "expected one JSON object with recognized warm options")
		return false
	}
	return true
}

// @Summary Set a manual reserve and wait until ready
// @Tags prewarming
// @Accept json
// @Produce json
// @Param body body models.WarmRequest true "Local image, target count (1-8) and optional matching security settings"
// @Success 200 {object} models.WarmStatus
// @Failure 400,408,500 {object} ErrorResponse
// @Security ApiKeyAuth
// @Router /warm [post]
func (h *Handler) warm(c *gin.Context) {
	var req models.WarmRequest
	if !warmBody(c, &req) {
		return
	}
	item, err := h.app.app.(sandbox.WarmService).WarmWithSecurity(c.Request.Context(), req.Image, req.Count, securityOptions(req.Security))
	if err != nil {
		internalError(c, err)
		return
	}
	c.JSON(http.StatusOK, warmDTO(item))
}

// @Summary List prewarm targets
// @Tags prewarming
// @Produce json
// @Success 200 {array} models.WarmStatus
// @Security ApiKeyAuth
// @Router /warm [get]
func (h *Handler) listWarm(c *gin.Context) {
	items := h.app.app.(sandbox.WarmService).ListWarm()
	result := make([]models.WarmStatus, 0, len(items))
	for _, item := range items {
		result = append(result, warmDTO(item))
	}
	c.JSON(http.StatusOK, result)
}

// @Summary List provisioning times and prewarm hits and misses by image digest
// @Tags prewarming
// @Produce json
// @Success 200 {array} models.ImageMetrics
// @Failure 500 {object} ErrorResponse
// @Security ApiKeyAuth
// @Router /warm/metrics [get]
func (h *Handler) imageMetrics(c *gin.Context) {
	items, err := h.app.app.(sandbox.WarmService).ImageMetrics(c.Request.Context())
	if err != nil {
		internalError(c, err)
		return
	}
	result := make([]models.ImageMetrics, 0, len(items))
	for _, item := range items {
		result = append(result, models.ImageMetrics{Runtime: item.Runtime, Image: item.ImageRoot,
			Creations: item.Creations, AverageMS: item.AverageMS, WarmHits: item.WarmHits,
			WarmMisses: item.WarmMisses, LastUsed: item.LastUsed})
	}
	c.JSON(http.StatusOK, result)
}

// @Summary Remove a reserve or all reserves
// @Tags prewarming
// @Accept json
// @Param body body models.RemoveWarmRequest true "Specify image or all=true"
// @Success 204
// @Failure 400,500 {object} ErrorResponse
// @Security ApiKeyAuth
// @Router /warm [delete]
func (h *Handler) removeWarm(c *gin.Context) {
	var req models.RemoveWarmRequest
	if !warmBody(c, &req) {
		return
	}
	if (req.Image != "") == req.All {
		badRequest(c, "specify either image or all=true")
		return
	}
	if err := h.app.app.(sandbox.WarmService).RemoveWarm(c.Request.Context(), req.Image); err != nil {
		internalError(c, err)
		return
	}
	c.Status(http.StatusNoContent)
}

// @Summary Show prewarm history and preference
// @Tags prewarming
// @Produce json
// @Success 200 {object} models.WarmHistory
// @Security ApiKeyAuth
// @Router /warm/history [get]
func (h *Handler) warmHistory(c *gin.Context) {
	h.historyResult(c, "ls")
}

// @Summary Change prewarm history preference or clear remembered images
// @Tags prewarming
// @Produce json
// @Param action path string true "History operation" Enums(on,off,clear)
// @Success 200 {object} models.WarmHistory
// @Failure 400,500 {object} ErrorResponse
// @Security ApiKeyAuth
// @Router /warm/history/{action} [post]
func (h *Handler) updateWarmHistory(c *gin.Context) {
	switch action := c.Param("action"); action {
	case "on", "off", "clear":
		h.historyResult(c, action)
	default:
		badRequest(c, "expected on, off or clear")
	}
}

func (h *Handler) historyResult(c *gin.Context, action string) {
	enabled, entries, err := h.app.app.(sandbox.WarmService).WarmHistory(c.Request.Context(), action)
	if err != nil {
		internalError(c, err)
		return
	}
	result := models.WarmHistory{Enabled: enabled, Images: make([]models.WarmHistoryEntry, 0, len(entries))}
	for _, entry := range entries {
		result.Images = append(result.Images, models.WarmHistoryEntry{Image: entry.Image.Ref, LastUsed: entry.LastUsed})
	}
	c.JSON(http.StatusOK, result)
}
