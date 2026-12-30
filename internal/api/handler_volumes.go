package api

import (
	"context"
	"errors"
	"net/http"

	"github.com/gin-gonic/gin"
	"opensbx/internal/sandbox"
	"opensbx/models"
)

func volumeDTO(v sandbox.Volume) models.Volume {
	return models.Volume{ID: v.ID, Name: v.Name, ParentID: v.ParentID, Runtime: v.Runtime, CreatedAt: v.CreatedAt,
		SizeMiB: v.SizeMiB, CapacityMiB: v.CapacityMiB, Attachments: append([]string{}, v.Attachments...)}
}

func (f *facade) createVolume(ctx context.Context, parent string, req models.CreateVolumeRequest) (models.Volume, error) {
	app, ok := f.app.(sandbox.Volumes)
	if !ok {
		return models.Volume{}, sandbox.ErrUnsupported
	}
	var size int64
	if req.SizeMiB != nil {
		size = *req.SizeMiB
		if size <= 0 {
			return models.Volume{}, sandbox.ErrInvalidInput
		}
	}
	v, err := app.CreateVolume(ctx, parent, req.Name, size)
	return volumeDTO(v), err
}

func (f *facade) getVolume(ctx context.Context, parent, ref string) (models.Volume, error) {
	app, ok := f.app.(sandbox.Volumes)
	if !ok {
		return models.Volume{}, sandbox.ErrUnsupported
	}
	v, err := app.GetVolume(ctx, parent, ref)
	return volumeDTO(v), err
}

func (f *facade) listVolumes(ctx context.Context, parent string) ([]models.Volume, error) {
	app, ok := f.app.(sandbox.Volumes)
	if !ok {
		return nil, sandbox.ErrUnsupported
	}
	vs, err := app.ListVolumes(ctx, parent)
	out := make([]models.Volume, len(vs))
	for i, v := range vs {
		out[i] = volumeDTO(v)
	}
	return out, err
}

func (f *facade) deleteVolume(ctx context.Context, parent, ref string) error {
	app, ok := f.app.(sandbox.Volumes)
	if !ok {
		return sandbox.ErrUnsupported
	}
	return app.DeleteVolume(ctx, parent, ref)
}

func volumeResult(c *gin.Context, status int, result any, err error) {
	if err == nil {
		c.JSON(status, result)
		return
	}
	// Native errors may contain private disk paths or ownership metadata.
	if errors.Is(err, sandbox.ErrConflict) {
		conflict(c, "volume conflict: check names, attachments, versions and writer state")
		return
	}
	for _, public := range []error{sandbox.ErrVolumeNotFound, sandbox.ErrInvalidInput, sandbox.ErrUnsupported, context.DeadlineExceeded} {
		if errors.Is(err, public) {
			internalError(c, public)
			return
		}
	}
	internalError(c, errors.New("volume operation failed"))
}

// @Summary Create an independent managed volume
// @Tags volumes
// @Security ApiKeyAuth
// @Accept json
// @Produce json
// @Param body body models.CreateVolumeRequest true "Unique name and optional enforced size"
// @Success 201 {object} models.Volume
// @Failure 400,409 {object} ErrorResponse
// @Router /volumes [post]
func (h *Handler) createVolume(c *gin.Context) {
	var req models.CreateVolumeRequest
	if decodeSandboxJSON(c.Request.Body, &req) != nil || req.Name == "" {
		badRequest(c, "expected a volume name and optional size_mib")
		return
	}
	v, err := h.app.createVolume(c.Request.Context(), "", req)
	volumeResult(c, http.StatusCreated, v, err)
}

// @Summary List managed volumes
// @Tags volumes
// @Security ApiKeyAuth
// @Produce json
// @Success 200 {array} models.Volume
// @Router /volumes [get]
func (h *Handler) listVolumes(c *gin.Context) {
	vs, err := h.app.listVolumes(c.Request.Context(), "")
	volumeResult(c, http.StatusOK, vs, err)
}

// @Summary Inspect a managed volume
// @Tags volumes
// @Security ApiKeyAuth
// @Produce json
// @Param id path string true "Volume ID or name"
// @Success 200 {object} models.Volume
// @Failure 404 {object} ErrorResponse
// @Router /volumes/{id} [get]
func (h *Handler) getVolume(c *gin.Context) {
	v, err := h.app.getVolume(c.Request.Context(), "", c.Param("id"))
	volumeResult(c, http.StatusOK, v, err)
}

// @Summary Delete an unattached volume without versions
// @Tags volumes
// @Security ApiKeyAuth
// @Param id path string true "Volume ID or name"
// @Success 204
// @Failure 404,409 {object} ErrorResponse
// @Router /volumes/{id} [delete]
func (h *Handler) deleteVolume(c *gin.Context) {
	volumeResult(c, http.StatusNoContent, nil, h.app.deleteVolume(c.Request.Context(), "", c.Param("id")))
}

// @Summary Copy a volume with no active writer into an immutable version
// @Tags volumes
// @Security ApiKeyAuth
// @Accept json
// @Produce json
// @Param id path string true "Volume ID or name"
// @Param body body models.CreateVolumeVersionRequest true "Version name"
// @Success 201 {object} models.Volume
// @Failure 400,404,409 {object} ErrorResponse
// @Router /volumes/{id}/versions [post]
func (h *Handler) createVolumeVersion(c *gin.Context) {
	var req models.CreateVolumeVersionRequest
	if decodeSandboxJSON(c.Request.Body, &req) != nil || req.Name == "" {
		badRequest(c, "expected a version name")
		return
	}
	v, err := h.app.createVolume(c.Request.Context(), c.Param("id"), models.CreateVolumeRequest{Name: req.Name})
	volumeResult(c, http.StatusCreated, v, err)
}

// @Summary List immutable versions
// @Tags volumes
// @Security ApiKeyAuth
// @Produce json
// @Param id path string true "Volume ID or name"
// @Success 200 {array} models.Volume
// @Failure 404 {object} ErrorResponse
// @Router /volumes/{id}/versions [get]
func (h *Handler) listVolumeVersions(c *gin.Context) {
	vs, err := h.app.listVolumes(c.Request.Context(), c.Param("id"))
	volumeResult(c, http.StatusOK, vs, err)
}

// @Summary Inspect an immutable version
// @Tags volumes
// @Security ApiKeyAuth
// @Produce json
// @Param id path string true "Volume ID or name"
// @Param version path string true "Version ID or name"
// @Success 200 {object} models.Volume
// @Failure 404 {object} ErrorResponse
// @Router /volumes/{id}/versions/{version} [get]
func (h *Handler) getVolumeVersion(c *gin.Context) {
	v, err := h.app.getVolume(c.Request.Context(), c.Param("id"), c.Param("version"))
	volumeResult(c, http.StatusOK, v, err)
}

// @Summary Delete an unused immutable version
// @Tags volumes
// @Security ApiKeyAuth
// @Param id path string true "Volume ID or name"
// @Param version path string true "Version ID or name"
// @Success 204
// @Failure 404,409 {object} ErrorResponse
// @Router /volumes/{id}/versions/{version} [delete]
func (h *Handler) deleteVolumeVersion(c *gin.Context) {
	volumeResult(c, http.StatusNoContent, nil, h.app.deleteVolume(c.Request.Context(), c.Param("id"), c.Param("version")))
}
