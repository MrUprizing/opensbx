package api

import (
	"net/http"

	"opensbx/internal/sandbox"
	"opensbx/models"

	"github.com/gin-gonic/gin"
)

type capabilityProvider interface {
	DoctorCapabilities() (sandbox.Capabilities, string)
}

// capabilities returns the selected runtime's non-secret feature snapshot.
// This route is registered inside the authenticated /v1 group.
// @Summary      Runtime capabilities
// @Description  Returns runtime, platform, security and availability details for diagnostics.
// @Tags         system
// @Produce      json
// @Security     ApiKeyAuth
// @Success      200  {object}  models.CapabilitiesResponse
// @Failure      503  {object}  map[string]string
// @Router       /capabilities [get]
func (h *Handler) capabilities(c *gin.Context) {
	provider, ok := h.app.app.(capabilityProvider)
	if !ok {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "runtime capabilities unavailable"})
		return
	}
	caps, minimum := provider.DoctorCapabilities()
	c.JSON(http.StatusOK, models.CapabilitiesResponse{
		Runtime: caps.Runtime, Version: caps.Version,
		Platform: models.CapabilityPlatform{
			OS: caps.Platform.OS, Architecture: caps.Platform.Architecture, Variant: caps.Platform.Variant,
		},
		Profile: minimum,
		Security: models.CapabilitySecurity{
			NetworkNone: caps.Security.NetworkNone, ReadOnly: caps.Security.ReadOnly,
			DropAllCapabilities: caps.Security.DropAllCapabilities,
			NoNewPrivileges:     caps.Security.NoNewPrivileges, PIDs: caps.Security.PIDs,
			Storage: caps.Security.Storage, BoundedTmp: caps.Security.BoundedTmp,
		},
		Availability: models.CapabilityAvailability{Pause: caps.Pause, FractionalCPU: caps.FractionalCPU},
	})
}
