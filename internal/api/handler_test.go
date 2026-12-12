package api_test

import (
	"errors"
	"testing"

	"opensbx/internal/sandbox"
	"opensbx/models"

	"github.com/stretchr/testify/assert"
)

func TestInternalError(t *testing.T) {
	r := newRouter(&stub{
		list: func() ([]models.SandboxSummary, error) {
			return nil, errors.New("daemon unreachable")
		},
	})

	w := do(r, "GET", "/v1/sandboxes", nil)
	assert.Equal(t, 500, w.Code)
	assert.Contains(t, w.Body.String(), "INTERNAL_ERROR")
}

// ── API Key Auth Tests ──────────────────────────────────────────────────────

func TestApiKeyAuth_NoHeader(t *testing.T) {
	r := newAuthRouter(&stub{
		list: func() ([]models.SandboxSummary, error) {
			return []models.SandboxSummary{}, nil
		},
	}, "sk-test-123")

	w := do(r, "GET", "/v1/sandboxes", nil)
	assert.Equal(t, 401, w.Code)
	assert.Contains(t, w.Body.String(), "UNAUTHORIZED")
}

func TestApiKeyAuth_WrongKey(t *testing.T) {
	r := newAuthRouter(&stub{
		list: func() ([]models.SandboxSummary, error) {
			return []models.SandboxSummary{}, nil
		},
	}, "sk-test-123")

	w := doWithAuth(r, "GET", "/v1/sandboxes", nil, "sk-wrong")
	assert.Equal(t, 401, w.Code)
	assert.Contains(t, w.Body.String(), "UNAUTHORIZED")
}

func TestApiKeyAuth_CorrectKey(t *testing.T) {
	r := newAuthRouter(&stub{
		list: func() ([]models.SandboxSummary, error) {
			return []models.SandboxSummary{{ID: "abc123"}}, nil
		},
	}, "sk-test-123")

	w := doWithAuth(r, "GET", "/v1/sandboxes", nil, "sk-test-123")
	assert.Equal(t, 200, w.Code)
	assert.Contains(t, w.Body.String(), "abc123")
}

func TestNoAuth_WorksWithoutMiddleware(t *testing.T) {
	r := newRouter(&stub{
		list: func() ([]models.SandboxSummary, error) {
			return []models.SandboxSummary{{ID: "abc123"}}, nil
		},
	})

	w := do(r, "GET", "/v1/sandboxes", nil)
	assert.Equal(t, 200, w.Code)
	assert.Contains(t, w.Body.String(), "abc123")
}

// ── Health Check Tests ──────────────────────────────────────────────────────

func TestHealthCheck_Healthy(t *testing.T) {
	r := newRouter(&stub{
		ping: func() error { return nil },
	})

	w := do(r, "GET", "/v1/health", nil)
	assert.Equal(t, 200, w.Code)
	assert.Contains(t, w.Body.String(), "healthy")
}

func TestHealthCheck_Unhealthy(t *testing.T) {
	r := newRouter(&stub{
		ping: func() error { return errors.New("daemon unreachable") },
	})

	w := do(r, "GET", "/v1/health", nil)
	assert.Equal(t, 503, w.Code)
	assert.Contains(t, w.Body.String(), "unhealthy")
	assert.Contains(t, w.Body.String(), "daemon unreachable")
}

func TestHealthCheck_NoAuthRequired(t *testing.T) {
	r := newAuthRouter(&stub{
		ping: func() error { return nil },
	}, "sk-test-123")

	// Health check should work without auth header.
	w := do(r, "GET", "/v1/health", nil)
	assert.Equal(t, 200, w.Code)
	assert.Contains(t, w.Body.String(), "healthy")
}

// ── Stats Tests ─────────────────────────────────────────────────────────────

func TestGetStats_OK(t *testing.T) {
	r := newRouter(&stub{
		stats: func(id string) (models.SandboxStats, error) {
			return models.SandboxStats{
				CPU: 25.5,
				Memory: models.MemoryUsage{
					Usage:   512 * 1024 * 1024,
					Limit:   1024 * 1024 * 1024,
					Percent: 50.0,
				},
				PIDs: 12,
			}, nil
		},
	})

	w := do(r, "GET", "/v1/sandboxes/abc123/stats", nil)
	assert.Equal(t, 200, w.Code)
	body := w.Body.String()
	assert.Contains(t, body, "25.5")
	assert.Contains(t, body, "50")
	assert.Contains(t, body, `"pids":12`)
}

func TestGetStats_NotFound(t *testing.T) {
	r := newRouter(&stub{
		stats: func(string) (models.SandboxStats, error) {
			return models.SandboxStats{}, sandbox.ErrNotFound
		},
	})

	w := do(r, "GET", "/v1/sandboxes/nope/stats", nil)
	assert.Equal(t, 404, w.Code)
	assert.Contains(t, w.Body.String(), "NOT_FOUND")
}

func TestGetStats_Error(t *testing.T) {
	r := newRouter(&stub{
		stats: func(string) (models.SandboxStats, error) {
			return models.SandboxStats{}, errors.New("daemon error")
		},
	})

	w := do(r, "GET", "/v1/sandboxes/abc123/stats", nil)
	assert.Equal(t, 500, w.Code)
	assert.Contains(t, w.Body.String(), "INTERNAL_ERROR")
}
