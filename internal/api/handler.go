package api

import (
	"context"
	"net/http"
	"sync"

	"opensbx/internal/sandbox"

	"github.com/gin-gonic/gin"
)

// Handler holds dependencies for all API handlers.
type Handler struct {
	app           *facade
	terminalCtx   context.Context
	stopTerminals context.CancelFunc
	terminalMu    sync.Mutex
	terminals     sync.WaitGroup
}

// New creates a transport backed by the application facade.
func New(d sandbox.Application) *Handler {
	ctx, cancel := context.WithCancel(context.Background())
	return &Handler{app: &facade{app: d}, terminalCtx: ctx, stopTerminals: cancel}
}

// ShutdownTerminals also drains upgraded connections, which http.Server
// does not own after the WebSocket handshake.
func (h *Handler) ShutdownTerminals(ctx context.Context) {
	h.terminalMu.Lock()
	h.stopTerminals()
	h.terminalMu.Unlock()
	done := make(chan struct{})
	go func() { h.terminals.Wait(); close(done) }()
	select {
	case <-ctx.Done():
	case <-done:
	}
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
