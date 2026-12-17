package api_test

import (
	"errors"
	"net/http"
	"testing"

	"opensbx/internal/sandbox"
	"opensbx/models"

	"github.com/stretchr/testify/assert"
)

func TestPullImage(t *testing.T) {
	var capturedImage string
	r := newRouter(&stub{
		pullImage: func(image string) error {
			capturedImage = image
			return nil
		},
	})

	w := do(r, "POST", "/v1/images/pull", map[string]any{
		"image": "nginx:latest",
	})
	assert.Equal(t, 200, w.Code)
	assert.Contains(t, w.Body.String(), "pulled")
	assert.Contains(t, w.Body.String(), "nginx:latest")
	assert.Equal(t, "nginx:latest", capturedImage)
}

func TestPullImage_MissingImage(t *testing.T) {
	r := newRouter(&stub{})

	w := do(r, "POST", "/v1/images/pull", map[string]any{})
	assert.Equal(t, 400, w.Code)
	assert.Contains(t, w.Body.String(), "BAD_REQUEST")
}

func TestPullImage_Error(t *testing.T) {
	r := newRouter(&stub{
		pullImage: func(string) error {
			return errors.New("registry unreachable")
		},
	})

	w := do(r, "POST", "/v1/images/pull", map[string]any{
		"image": "nginx:latest",
	})
	assert.Equal(t, 500, w.Code)
	assert.Contains(t, w.Body.String(), "INTERNAL_ERROR")
	assert.Contains(t, w.Body.String(), "registry unreachable")
}

// ── Delete Image Tests ──────────────────────────────────────────────────────

func TestDeleteImage(t *testing.T) {
	var capturedID string
	var capturedForce bool
	r := newRouter(&stub{
		removeImage: func(id string, force bool) error {
			capturedID = id
			capturedForce = force
			return nil
		},
	})

	w := do(r, "DELETE", "/v1/images/nginx:latest", nil)
	assert.Equal(t, 204, w.Code)
	assert.Equal(t, "nginx:latest", capturedID)
	assert.False(t, capturedForce)
}

func TestDeleteImage_Force(t *testing.T) {
	var capturedForce bool
	r := newRouter(&stub{
		removeImage: func(_ string, force bool) error {
			capturedForce = force
			return nil
		},
	})

	w := do(r, "DELETE", "/v1/images/nginx:latest?force=true", nil)
	assert.Equal(t, 204, w.Code)
	assert.True(t, capturedForce)
}

func TestDeleteImage_NotFound(t *testing.T) {
	r := newRouter(&stub{
		removeImage: func(string, bool) error {
			return sandbox.ErrNotFound
		},
	})

	w := do(r, "DELETE", "/v1/images/nope", nil)
	assert.Equal(t, 404, w.Code)
	assert.Contains(t, w.Body.String(), "NOT_FOUND")
}

func TestDeleteImage_MissingCatalogReference(t *testing.T) {
	r := newRouter(&stub{
		removeImage: func(_ string, force bool) error {
			if force {
				return nil
			}
			return sandbox.ErrImageNotFound
		},
	})

	w := do(r, "DELETE", "/v1/images/missing:tag", nil)
	assert.Equal(t, http.StatusNotFound, w.Code)
	assert.JSONEq(t, `{"code":"NOT_FOUND","message":"image not found"}`, w.Body.String())
}

func TestDeleteImage_MissingCatalogReferenceWithForceIsIdempotent(t *testing.T) {
	r := newRouter(&stub{
		removeImage: func(string, bool) error {
			return sandbox.ErrImageNotFound
		},
	})

	w := do(r, "DELETE", "/v1/images/missing:tag?force=true", nil)
	assert.Equal(t, http.StatusNoContent, w.Code)
	assert.Empty(t, w.Body.String())
}

// ── Inspect Image Tests ─────────────────────────────────────────────────────

func TestImageRoutesPreserveReferences(t *testing.T) {
	r := newRouter(&stub{listImages: func() ([]models.ImageSummary, error) { return nil, nil }})
	assert.Equal(t, 200, do(r, "GET", "/v1/images/", nil).Code)
	assert.Equal(t, 404, do(r, "DELETE", "/v1/images/?force=true", nil).Code)
	for path, want := range map[string]string{
		"team/nginx:latest":                  "team/nginx:latest",
		"team%2Fnginx:latest":                "team/nginx:latest",
		"localhost:5000/org/project/app:dev": "localhost:5000/org/project/app:dev",
		"team%252Fnginx":                     "team%2Fnginx",
	} {
		t.Run(path, func(t *testing.T) {
			var inspected, deleted string
			r := newRouter(&stub{
				inspectImage: func(ref string) (models.ImageDetail, error) {
					inspected = ref
					return models.ImageDetail{}, nil
				},
				removeImage: func(ref string, force bool) error {
					assert.True(t, force)
					deleted = ref
					return nil
				},
			})
			assert.Equal(t, 200, do(r, "GET", "/v1/images/"+path, nil).Code)
			assert.Equal(t, 204, do(r, "DELETE", "/v1/images/"+path+"?force=true", nil).Code)
			assert.Equal(t, want, inspected)
			assert.Equal(t, want, deleted)
		})
	}
}

func TestGetImage(t *testing.T) {
	r := newRouter(&stub{
		inspectImage: func(id string) (models.ImageDetail, error) {
			return models.ImageDetail{
				ID:           "sha256:abc123",
				Tags:         []string{"nginx:latest"},
				Size:         142000000,
				Created:      "2026-01-15T10:00:00Z",
				Architecture: "amd64",
				OS:           "linux",
			}, nil
		},
	})

	w := do(r, "GET", "/v1/images/nginx:latest", nil)
	assert.Equal(t, 200, w.Code)
	body := w.Body.String()
	assert.Contains(t, body, "sha256:abc123")
	assert.Contains(t, body, "amd64")
	assert.Contains(t, body, "linux")
}

func TestGetImage_NotFound(t *testing.T) {
	r := newRouter(&stub{
		inspectImage: func(string) (models.ImageDetail, error) {
			return models.ImageDetail{}, sandbox.ErrNotFound
		},
	})

	w := do(r, "GET", "/v1/images/nope", nil)
	assert.Equal(t, 404, w.Code)
	assert.Contains(t, w.Body.String(), "NOT_FOUND")
}

func TestGetImage_MissingCatalogReference(t *testing.T) {
	r := newRouter(&stub{
		inspectImage: func(string) (models.ImageDetail, error) {
			return models.ImageDetail{}, sandbox.ErrImageNotFound
		},
	})

	w := do(r, "GET", "/v1/images/missing:tag", nil)
	assert.Equal(t, http.StatusNotFound, w.Code)
	assert.JSONEq(t, `{"code":"NOT_FOUND","message":"image not found"}`, w.Body.String())
}
