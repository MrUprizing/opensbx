package api_test

import (
	"testing"

	"opensbx/internal/sandbox"
	"opensbx/models"

	"github.com/stretchr/testify/assert"
)

// ── Conflict (409) Tests ────────────────────────────────────────────────────

func TestStartSandbox_AlreadyRunning(t *testing.T) {
	r := newRouter(&stub{
		start: func(string) (models.RestartResponse, error) {
			return models.RestartResponse{}, sandbox.ErrAlreadyRunning
		},
	})

	w := do(r, "POST", "/v1/sandboxes/abc123/start", nil)
	assert.Equal(t, 409, w.Code)
	assert.Contains(t, w.Body.String(), "CONFLICT")
	assert.Contains(t, w.Body.String(), "already running")
}

func TestStopSandbox_AlreadyStopped(t *testing.T) {
	r := newRouter(&stub{
		stop: func(string) error { return sandbox.ErrAlreadyStopped },
	})

	w := do(r, "POST", "/v1/sandboxes/abc123/stop", nil)
	assert.Equal(t, 409, w.Code)
	assert.Contains(t, w.Body.String(), "CONFLICT")
	assert.Contains(t, w.Body.String(), "already stopped")
}

func TestPauseSandbox_AlreadyPaused(t *testing.T) {
	r := newRouter(&stub{
		pause: func(string) error { return sandbox.ErrAlreadyPaused },
	})

	w := do(r, "POST", "/v1/sandboxes/abc123/pause", nil)
	assert.Equal(t, 409, w.Code)
	assert.Contains(t, w.Body.String(), "CONFLICT")
	assert.Contains(t, w.Body.String(), "already paused")
}

func TestPauseSandbox_NotRunning(t *testing.T) {
	r := newRouter(&stub{
		pause: func(string) error { return sandbox.ErrNotRunning },
	})

	w := do(r, "POST", "/v1/sandboxes/abc123/pause", nil)
	assert.Equal(t, 409, w.Code)
	assert.Contains(t, w.Body.String(), "CONFLICT")
	assert.Contains(t, w.Body.String(), "not running")
}

func TestResumeSandbox_NotPaused(t *testing.T) {
	r := newRouter(&stub{
		resume: func(string) error { return sandbox.ErrNotPaused },
	})

	w := do(r, "POST", "/v1/sandboxes/abc123/resume", nil)
	assert.Equal(t, 409, w.Code)
	assert.Contains(t, w.Body.String(), "CONFLICT")
	assert.Contains(t, w.Body.String(), "not paused")
}
