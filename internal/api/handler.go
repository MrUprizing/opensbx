package api

import (
	"net/http"

	"opensbx/internal/sandbox"

	"github.com/gin-gonic/gin"
)

// Handler holds dependencies for all API handlers.
type Handler struct {
	app *facade
}

// New creates a transport backed by the application facade.
func New(d sandbox.Application) *Handler {
	return &Handler{app: &facade{app: d}}
}

// healthCheck handles GET /health.
// @Summary      Health check
// @Description  Returns the health status of the API and its selected local runtime.
// @Tags         system
// @Produce      json
// @Success      200  {object}  map[string]string  "status: healthy"
// @Failure      503  {object}  map[string]string  "status: unhealthy"
// @Router       /health [get]
func (h *Handler) healthCheck(c *gin.Context) {
	if err := h.app.Ping(c.Request.Context()); err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{
			"status": "unhealthy",
			"error":  err.Error(),
		})
		return
	}
	c.JSON(http.StatusOK, gin.H{"status": "healthy"})
}
