package api

import (
	"opensbx/internal/sandbox"

	"github.com/gin-gonic/gin"
)

// RegisterHealthCheck attaches the /v1/health endpoint directly to the engine (no auth).
func (h *Handler) RegisterHealthCheck(r *gin.Engine) {
	r.GET("/v1/health", limitRequestBody, h.healthCheck)
}

// RegisterRoutes attaches all sandbox routes to the given router group.
func (h *Handler) RegisterRoutes(v1 *gin.RouterGroup) {
	v1.POST("/sandboxes/workspace", h.createWorkspace)
	files := v1.Group("/sandboxes/:id/files", requireUTF8Path)
	files.PUT("/transfer", h.push) // Binary uploads have a separate streaming limit.
	files.Use(limitRequestBody)
	files.GET("/transfer", h.pull)
	files.GET("", h.readFile)
	files.PUT("", h.writeFile)
	files.DELETE("", h.deleteFile)
	files.GET("/list", h.listDir)

	v1 = v1.Group("", limitRequestBody)
	v1.GET("/capabilities", h.capabilities)
	v1.GET("/events", h.runtimeEvents)
	v1.POST("/volumes", h.createVolume)
	v1.GET("/volumes", h.listVolumes)
	v1.GET("/volumes/:id", h.getVolume)
	v1.DELETE("/volumes/:id", h.deleteVolume)
	v1.POST("/volumes/:id/versions", h.createVolumeVersion)
	v1.GET("/volumes/:id/versions", h.listVolumeVersions)
	v1.GET("/volumes/:id/versions/:version", h.getVolumeVersion)
	v1.DELETE("/volumes/:id/versions/:version", h.deleteVolumeVersion)
	if _, ok := h.app.app.(sandbox.WarmService); ok {
		v1.POST("/warm", h.warm)
		v1.GET("/warm", h.listWarm)
		v1.DELETE("/warm", h.removeWarm)
		v1.GET("/warm/history", h.warmHistory)
		v1.GET("/warm/metrics", h.imageMetrics)
		v1.POST("/warm/history/:action", h.updateWarmHistory)
	}
	v1.GET("/snapshots", h.listSnapshots)
	v1.POST("/snapshots/prune", h.pruneSnapshots)
	v1.GET("/snapshots/:id", h.getSnapshot)
	v1.DELETE("/snapshots/:id", h.deleteSnapshot)
	v1.POST("/snapshots/:id/restore", h.restoreSnapshot)
	v1.POST("/runs", h.run)
	v1.GET("/runs/terminal", h.runTerminal)
	sb := v1.Group("/sandboxes")
	sb.GET("/:id/terminal", h.terminal)
	sb.GET("", h.listSandboxes)
	sb.GET("/resolve", h.resolveSandbox)
	sb.POST("", h.createSandbox)
	sb.POST("/ensure", h.ensureSandbox)
	sb.PUT("/:id/tags", h.setSandboxTags)
	sb.GET("/:id", h.getSandbox)
	sb.DELETE("/:id", h.deleteSandbox)
	sb.POST("/:id/start", h.startSandbox)
	sb.POST("/:id/snapshots", h.createSnapshot)
	sb.POST("/:id/clone", h.cloneSandbox)
	sb.POST("/:id/stop", h.stopSandbox)
	sb.POST("/:id/restart", h.restartSandbox)
	sb.POST("/:id/pause", h.pauseSandbox)
	sb.POST("/:id/resume", h.resumeSandbox)
	sb.POST("/:id/renew-expiration", h.renewExpiration)
	sb.GET("/:id/network", h.getSandboxNetwork)
	sb.GET("/:id/events", h.getSandboxEvents)
	sb.POST("/:id/cmd", h.execCommand)
	sb.GET("/:id/cmd", h.listCommands)
	sb.GET("/:id/cmd/:cmdId", h.getCommand)
	sb.POST("/:id/cmd/:cmdId/kill", h.killCommand)
	sb.GET("/:id/cmd/:cmdId/logs", h.getCommandLogs)
	sb.GET("/:id/stats", h.getStats)

	img := v1.Group("/images")
	img.GET("", h.listImages)
	img.GET("/*id", h.getImage)
	img.POST("/pull", h.pullImage)
	img.DELETE("/*id", h.deleteImage)
}
