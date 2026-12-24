package api_test

import (
	"testing"

	"opensbx/internal/sandbox"
	"opensbx/models"

	"github.com/stretchr/testify/assert"
)

func TestListSandboxes(t *testing.T) {
	r := newRouter(&stub{
		list: func() ([]models.SandboxSummary, error) {
			return []models.SandboxSummary{{ID: "abc123", Name: "test", Image: "nginx", Status: "running", State: "running"}}, nil
		},
	})

	w := do(r, "GET", "/v1/sandboxes", nil)
	assert.Equal(t, 200, w.Code)
	assert.Contains(t, w.Body.String(), "abc123")
}

func TestCreateSandbox(t *testing.T) {
	r := newRouter(&stub{
		create: func(req models.CreateSandboxRequest) (models.CreateSandboxResponse, error) {
			return models.CreateSandboxResponse{Action: "created", CreatedSandbox: models.CreatedSandbox{
				ID:    "abc123",
				Name:  "eager-turing",
				Image: req.Image,
				State: "running",
				URL:   "http://eager-turing.localhost:9090",
				Ports: []string{"3000/tcp"},
			}}, nil
		},
	})

	w := do(r, "POST", "/v1/sandboxes", map[string]any{"image": "nextjs-docker:latest"})
	assert.Equal(t, 201, w.Code)
	assert.JSONEq(t, `{"action":"created","sandbox":{
		"id":"abc123","name":"eager-turing","image":"nextjs-docker:latest","state":"running",
		"url":"http://eager-turing.localhost:9090","ports":["3000/tcp"],"tags":{}
	}}`, w.Body.String())
}

func TestCreateSandbox_MissingImage(t *testing.T) {
	r := newRouter(&stub{})

	w := do(r, "POST", "/v1/sandboxes", map[string]any{"ports": []string{"3000"}})
	assert.Equal(t, 400, w.Code)
	assert.Contains(t, w.Body.String(), "BAD_REQUEST")
}

func TestGetSandbox_NotFound(t *testing.T) {
	r := newRouter(&stub{
		inspect: func(string) (models.SandboxDetail, error) {
			return models.SandboxDetail{}, sandbox.ErrNotFound
		},
	})

	w := do(r, "GET", "/v1/sandboxes/nope", nil)
	assert.Equal(t, 404, w.Code)
	assert.Contains(t, w.Body.String(), "NOT_FOUND")
}

func TestGetSandbox_ReturnsDetail(t *testing.T) {
	r := newRouter(&stub{
		inspect: func(id string) (models.SandboxDetail, error) {
			return models.SandboxDetail{
				ID:      id,
				Name:    "my-sandbox",
				Image:   "nginx:latest",
				Status:  "running",
				Running: true,
				Ports:   []string{"80/tcp"},
				Resources: models.ResourceLimits{
					Memory: 1024,
					CPUs:   1.0,
				},
				StartedAt: "2026-02-21T02:00:18Z",
			}, nil
		},
	})

	w := do(r, "GET", "/v1/sandboxes/abc123", nil)
	assert.Equal(t, 200, w.Code)
	body := w.Body.String()
	assert.Contains(t, body, "my-sandbox")
	assert.Contains(t, body, "80/tcp")
	assert.Contains(t, body, "running")
	assert.NotContains(t, body, "32770") // host ports should not be exposed
	// Should NOT contain raw Docker inspect noise
	assert.NotContains(t, body, "HostConfig")
	assert.NotContains(t, body, "GraphDriver")
}

func TestDeleteSandbox(t *testing.T) {
	r := newRouter(&stub{
		remove: func(string) error { return nil },
	})

	w := do(r, "DELETE", "/v1/sandboxes/abc123", nil)
	assert.Equal(t, 204, w.Code)
}

func TestStopSandbox(t *testing.T) {
	r := newRouter(&stub{
		stop: func(string) error { return nil },
	})

	w := do(r, "POST", "/v1/sandboxes/abc123/stop", nil)
	assert.Equal(t, 200, w.Code)
	assert.Contains(t, w.Body.String(), "stopped")
}

func TestRestartSandbox(t *testing.T) {
	r := newRouter(&stub{
		restart: func(string) (models.RestartResponse, error) {
			return models.RestartResponse{
				Status: "restarted",
				Ports:  []string{"3000/tcp"},
			}, nil
		},
	})

	w := do(r, "POST", "/v1/sandboxes/abc123/restart", nil)
	assert.Equal(t, 200, w.Code)
	body := w.Body.String()
	assert.Contains(t, body, "restarted")
	assert.Contains(t, body, "3000/tcp")
}

func TestRestartSandbox_NotFound(t *testing.T) {
	r := newRouter(&stub{
		restart: func(string) (models.RestartResponse, error) {
			return models.RestartResponse{}, sandbox.ErrNotFound
		},
	})

	w := do(r, "POST", "/v1/sandboxes/nope/restart", nil)
	assert.Equal(t, 404, w.Code)
	assert.Contains(t, w.Body.String(), "NOT_FOUND")
}

func TestCreateSandbox_WithResourcesAndTimeout(t *testing.T) {
	var captured models.CreateSandboxRequest
	r := newRouter(&stub{
		create: func(req models.CreateSandboxRequest) (models.CreateSandboxResponse, error) {
			captured = req
			return models.CreateSandboxResponse{Action: "created", CreatedSandbox: models.CreatedSandbox{ID: "abc123", Ports: []string{"3000/tcp"}}}, nil
		},
	})

	w := do(r, "POST", "/v1/sandboxes", map[string]any{
		"image":   "nextjs-docker:latest",
		"timeout": 3600,
		"resources": map[string]any{
			"memory": 512,
			"cpus":   1.5,
		},
	})
	assert.Equal(t, 201, w.Code)
	assert.Equal(t, 3600, captured.Timeout)
	assert.NotNil(t, captured.Resources)
	assert.Equal(t, int64(512), captured.Resources.Memory)
	assert.Equal(t, 1.5, captured.Resources.CPUs)
}

func TestCreateSandbox_NegativeTimeout(t *testing.T) {
	r := newRouter(&stub{})

	w := do(r, "POST", "/v1/sandboxes", map[string]any{
		"image":   "nextjs-docker:latest",
		"timeout": -1,
	})
	assert.Equal(t, 400, w.Code)
	assert.Contains(t, w.Body.String(), "BAD_REQUEST")
}

func TestCreateSandbox_NegativeMemory(t *testing.T) {
	r := newRouter(&stub{})

	w := do(r, "POST", "/v1/sandboxes", map[string]any{
		"image":     "nextjs-docker:latest",
		"resources": map[string]any{"memory": -1, "cpus": 1.0},
	})
	assert.Equal(t, 400, w.Code)
	assert.Contains(t, w.Body.String(), "BAD_REQUEST")
}

func TestCreateSandbox_NegativeCPUs(t *testing.T) {
	r := newRouter(&stub{})

	w := do(r, "POST", "/v1/sandboxes", map[string]any{
		"image":     "nextjs-docker:latest",
		"resources": map[string]any{"memory": 512, "cpus": -0.5},
	})
	assert.Equal(t, 400, w.Code)
	assert.Contains(t, w.Body.String(), "BAD_REQUEST")
}

func TestCreateSandbox_ExceedsMaxMemory(t *testing.T) {
	r := newRouter(&stub{})

	w := do(r, "POST", "/v1/sandboxes", map[string]any{
		"image":     "nextjs-docker:latest",
		"resources": map[string]any{"memory": 9000, "cpus": 1.0},
	})
	assert.Equal(t, 400, w.Code)
	assert.Contains(t, w.Body.String(), "BAD_REQUEST")
	assert.Contains(t, w.Body.String(), "8192")
}

func TestCreateSandbox_ExceedsMaxCPUs(t *testing.T) {
	r := newRouter(&stub{})

	w := do(r, "POST", "/v1/sandboxes", map[string]any{
		"image":     "nextjs-docker:latest",
		"resources": map[string]any{"memory": 1024, "cpus": 5.0},
	})
	assert.Equal(t, 400, w.Code)
	assert.Contains(t, w.Body.String(), "BAD_REQUEST")
	assert.Contains(t, w.Body.String(), "4.0")
}

func TestCreateSandbox_DefaultResources(t *testing.T) {
	var captured models.CreateSandboxRequest
	r := newRouter(&stub{
		create: func(req models.CreateSandboxRequest) (models.CreateSandboxResponse, error) {
			captured = req
			return models.CreateSandboxResponse{Action: "created", CreatedSandbox: models.CreatedSandbox{ID: "test123"}}, nil
		},
	})

	// Create without specifying resources
	w := do(r, "POST", "/v1/sandboxes", map[string]any{
		"image": "nextjs-docker:latest",
	})
	assert.Equal(t, 201, w.Code)
	// Resources should be nil in the request (defaults applied in Docker client)
	assert.Nil(t, captured.Resources)
}

func TestPauseSandbox(t *testing.T) {
	r := newRouter(&stub{
		pause: func(string) error { return nil },
	})

	w := do(r, "POST", "/v1/sandboxes/abc123/pause", nil)
	assert.Equal(t, 200, w.Code)
	assert.Contains(t, w.Body.String(), "paused")
}

func TestPauseSandbox_NotFound(t *testing.T) {
	r := newRouter(&stub{
		pause: func(string) error { return sandbox.ErrNotFound },
	})

	w := do(r, "POST", "/v1/sandboxes/nope/pause", nil)
	assert.Equal(t, 404, w.Code)
	assert.Contains(t, w.Body.String(), "NOT_FOUND")
}

func TestResumeSandbox(t *testing.T) {
	r := newRouter(&stub{
		resume: func(string) error { return nil },
	})

	w := do(r, "POST", "/v1/sandboxes/abc123/resume", nil)
	assert.Equal(t, 200, w.Code)
	assert.Contains(t, w.Body.String(), "resumed")
}

func TestResumeSandbox_NotFound(t *testing.T) {
	r := newRouter(&stub{
		resume: func(string) error { return sandbox.ErrNotFound },
	})

	w := do(r, "POST", "/v1/sandboxes/nope/resume", nil)
	assert.Equal(t, 404, w.Code)
	assert.Contains(t, w.Body.String(), "NOT_FOUND")
}

func TestRenewExpiration(t *testing.T) {
	var capturedID string
	var capturedTimeout int
	r := newRouter(&stub{
		renewExpiration: func(id string, timeout int) error {
			capturedID = id
			capturedTimeout = timeout
			return nil
		},
	})

	w := do(r, "POST", "/v1/sandboxes/abc123/renew-expiration", map[string]any{"timeout": 7200})
	assert.Equal(t, 200, w.Code)
	assert.Contains(t, w.Body.String(), "renewed")
	assert.Contains(t, w.Body.String(), "7200")
	assert.Equal(t, "abc123", capturedID)
	assert.Equal(t, 7200, capturedTimeout)
}

func TestRenewExpiration_NotFound(t *testing.T) {
	r := newRouter(&stub{
		renewExpiration: func(string, int) error { return sandbox.ErrNotFound },
	})

	w := do(r, "POST", "/v1/sandboxes/nope/renew-expiration", map[string]any{"timeout": 3600})
	assert.Equal(t, 404, w.Code)
	assert.Contains(t, w.Body.String(), "NOT_FOUND")
}

func TestRenewExpiration_MissingTimeout(t *testing.T) {
	r := newRouter(&stub{})

	w := do(r, "POST", "/v1/sandboxes/abc123/renew-expiration", map[string]any{})
	assert.Equal(t, 400, w.Code)
	assert.Contains(t, w.Body.String(), "BAD_REQUEST")
}

func TestRenewExpiration_NegativeTimeout(t *testing.T) {
	r := newRouter(&stub{})

	w := do(r, "POST", "/v1/sandboxes/abc123/renew-expiration", map[string]any{"timeout": -1})
	assert.Equal(t, 400, w.Code)
	assert.Contains(t, w.Body.String(), "BAD_REQUEST")
}

func TestRenewExpiration_ZeroTimeout(t *testing.T) {
	r := newRouter(&stub{})

	w := do(r, "POST", "/v1/sandboxes/abc123/renew-expiration", map[string]any{"timeout": 0})
	assert.Equal(t, 400, w.Code)
	assert.Contains(t, w.Body.String(), "BAD_REQUEST")
}

func TestGetSandboxNetwork(t *testing.T) {
	r := newRouter(&stub{
		getNetwork: func(id string) (models.SandboxNetwork, error) {
			assert.Equal(t, "abc123", id)
			return models.SandboxNetwork{
				MainPort: "3000/tcp",
				PortsMap: map[string]string{"3000/tcp": "32768", "5173/tcp": "32769"},
			}, nil
		},
	})

	w := do(r, "GET", "/v1/sandboxes/abc123/network", nil)
	assert.Equal(t, 200, w.Code)
	assert.Contains(t, w.Body.String(), "3000/tcp")
	assert.Contains(t, w.Body.String(), "32769")
}

func TestCreateSandbox_ImageNotFound(t *testing.T) {
	r := newRouter(&stub{
		create: func(models.CreateSandboxRequest) (models.CreateSandboxResponse, error) {
			return models.CreateSandboxResponse{}, sandbox.ErrImageNotFound
		},
	})

	w := do(r, "POST", "/v1/sandboxes", map[string]any{
		"image": "nonexistent:latest",
	})
	assert.Equal(t, 400, w.Code)
	assert.Contains(t, w.Body.String(), "BAD_REQUEST")
	assert.Contains(t, w.Body.String(), "image not found locally")
	assert.Contains(t, w.Body.String(), "/v1/images/pull")
}

// ── Start Tests ─────────────────────────────────────────────────────────────

func TestStartSandbox(t *testing.T) {
	r := newRouter(&stub{
		start: func(id string) (models.RestartResponse, error) {
			return models.RestartResponse{
				Status: "started",
				Ports:  []string{"3000/tcp"},
			}, nil
		},
	})

	w := do(r, "POST", "/v1/sandboxes/abc123/start", nil)
	assert.Equal(t, 200, w.Code)
	body := w.Body.String()
	assert.Contains(t, body, "started")
	assert.Contains(t, body, "3000/tcp")
}

func TestStartSandbox_NotFound(t *testing.T) {
	r := newRouter(&stub{
		start: func(string) (models.RestartResponse, error) {
			return models.RestartResponse{}, sandbox.ErrNotFound
		},
	})

	w := do(r, "POST", "/v1/sandboxes/nope/start", nil)
	assert.Equal(t, 404, w.Code)
	assert.Contains(t, w.Body.String(), "NOT_FOUND")
}
