package api

import (
	"errors"
	"net/http"
	"strings"

	"opensbx/internal/sandbox"
	"opensbx/models"

	"github.com/gin-gonic/gin"
)

// pullImage handles POST /v1/images/pull.
// @Summary      Pull an OCI image
// @Description  Explicitly prepare the native platform in the OpenSBX-owned OCI catalog.
// @Tags         images
// @Accept       json
// @Produce      json
// @Param        body  body      models.ImagePullRequest  true  "Image to pull"
// @Success      200   {object}  models.ImagePullResponse
// @Failure      400   {object}  ErrorResponse
// @Failure      500   {object}  ErrorResponse
// @Security     ApiKeyAuth
// @Router       /images/pull [post]
func (h *Handler) pullImage(c *gin.Context) {
	var req models.ImagePullRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		badRequest(c, err.Error())
		return
	}

	if err := h.app.PullImage(c.Request.Context(), req.Image); err != nil {
		internalError(c, err)
		return
	}

	c.JSON(http.StatusOK, models.ImagePullResponse{Status: "pulled", Image: req.Image})
}

// deleteImage handles DELETE /v1/images/*id.
// @Summary      Delete a local image
// @Description  Unreference a managed image without deleting native images or pinned blobs. Force ignores a missing reference.
// @Tags         images
// @Param        id     path      string  true   "Image ID or OCI reference, including registry and repository path"
// @Param        force  query     bool    false  "Ignore a missing catalog reference; retain native images and pinned blobs"
// @Success      204  "No Content"
// @Failure      404  {object}  ErrorResponse
// @Failure      500  {object}  ErrorResponse
// @Security     ApiKeyAuth
// @Router       /images/{id} [delete]
func (h *Handler) deleteImage(c *gin.Context) {
	ref := strings.TrimPrefix(c.Param("id"), "/")
	if ref == "" {
		notFound(c, "image")
		return
	}
	force := c.Query("force") == "true"
	if err := h.app.RemoveImage(c.Request.Context(), ref, force); err != nil {
		if errors.Is(err, sandbox.ErrImageNotFound) {
			if force {
				c.Status(http.StatusNoContent)
			} else {
				notFound(c, "image")
			}
			return
		}
		internalError(c, err)
		return
	}

	c.Status(http.StatusNoContent)
}

// getImage handles GET /v1/images/*id.
// @Summary      Inspect an image
// @Description  Returns a managed image with its canonical OCI root descriptor digest as ID.
// @Tags         images
// @Produce      json
// @Param        id   path      string  true  "Image ID or OCI reference, including registry and repository path"
// @Success      200  {object}  models.ImageDetail
// @Failure      404  {object}  ErrorResponse
// @Failure      500  {object}  ErrorResponse
// @Security     ApiKeyAuth
// @Router       /images/{id} [get]
func (h *Handler) getImage(c *gin.Context) {
	ref := strings.TrimPrefix(c.Param("id"), "/")
	if ref == "" {
		h.listImages(c)
		return
	}
	detail, err := h.app.InspectImage(c.Request.Context(), ref)
	if err != nil {
		if errors.Is(err, sandbox.ErrImageNotFound) {
			notFound(c, "image")
			return
		}
		internalError(c, err)
		return
	}

	c.JSON(http.StatusOK, detail)
}

// listImages handles GET /v1/images.
// @Summary      List local images
// @Description  Returns OpenSBX-managed images, not the native runtime inventory.
// @Tags         images
// @Produce      json
// @Success      200  {object}  map[string]interface{}  "List of images"
// @Failure      500  {object}  ErrorResponse
// @Security     ApiKeyAuth
// @Router       /images [get]
func (h *Handler) listImages(c *gin.Context) {
	images, err := h.app.ListImages(c.Request.Context())
	if err != nil {
		internalError(c, err)
		return
	}

	if len(images) == 0 {
		c.JSON(http.StatusOK, gin.H{"images": images, "message": "no images found"})
		return
	}

	c.JSON(http.StatusOK, gin.H{"images": images})
}
