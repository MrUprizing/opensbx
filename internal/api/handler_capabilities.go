package api

import (
	"context"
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
	response, err := h.app.capabilities(c.Request.Context())
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "runtime capabilities unavailable"})
		return
	}
	c.JSON(http.StatusOK, response)
}

func (f *facade) capabilities(ctx context.Context) (models.CapabilitiesResponse, error) {
	provider, ok := f.app.(capabilityProvider)
	if !ok {
		return models.CapabilitiesResponse{}, sandbox.ErrUnsupported
	}
	response := capabilityResponse(provider.DoctorCapabilities())
	if diagnostics, ok := f.app.(sandbox.Diagnostics); ok {
		summary, err := diagnostics.RecoverySummary(ctx)
		if err != nil {
			return models.CapabilitiesResponse{}, err
		}
		response.Recovery = &models.RecoverySummary{Pending: summary.Pending, Retrying: summary.Retrying, OldestAgeSeconds: summary.OldestAgeSeconds}
	}
	return response, nil
}

func capabilityResponse(caps sandbox.Capabilities, minimum string) models.CapabilitiesResponse {
	if caps.Isolation == "" {
		caps.Isolation = "default"
	}
	return models.CapabilitiesResponse{
		Runtime: caps.Runtime, Version: caps.Version, Isolation: caps.Isolation,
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
		Availability: models.CapabilityAvailability{
			Pause: caps.Pause, FractionalCPU: caps.FractionalCPU, Snapshots: caps.Snapshots, Workspace: caps.Workspace && minimum != "restricted",
			Volumes: caps.Volumes.Enabled, VolumeQuota: caps.Volumes.Quota, VolumeVersions: caps.Volumes.Versions,
		},
	}
}
