//go:build e2e

package e2e_test

import (
	"encoding/json"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	"opensbx/models"
)

func (h *harness) namedLifecycle(t *testing.T) {
	const path = "/v1/sandboxes/ensure"
	request := models.CreateSandboxRequest{SandboxOptions: models.SandboxOptions{Image: importedImage, Ports: []string{"3000"}}, Name: "frontend",
		Tags: map[string]string{"project": "demo", "env": "dev"}}
	var results [4]struct {
		status int
		raw    []byte
		err    error
	}
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range results {
		wg.Go(func() {
			<-start
			r := &results[i]
			r.status, r.raw, r.err = h.request("POST", path, request, h.key, nil)
		})
	}
	close(start)
	wg.Wait()
	require.NoError(t, h.captureOwnership())
	var first models.CreateSandboxResponse
	created := 0
	for _, result := range results {
		require.NoError(t, result.err)
		var response models.CreateSandboxResponse
		require.NoError(t, json.Unmarshal(result.raw, &response))
		switch result.status {
		case 200:
			require.Equal(t, "reused", response.Action)
		case 201:
			created++
			require.Equal(t, "created", response.Action)
		default:
			t.Fatalf("ensure returned HTTP %d: %s", result.status, result.raw)
		}
		require.Equal(t, request.Name, response.Name)
		require.Equal(t, request.Tags, response.Tags)
		require.Contains(t, h.owned, response.ID)
		if first.ID == "" {
			first = response
		}
		require.Equal(t, first.ID, response.ID)
	}
	require.Equal(t, 1, created)
	h.api(t, "POST", "/v1/sandboxes", request, 409, nil)
	h.api(t, "POST", path, map[string]any{"name": request.Name, "image": "e2e-missing:local"}, 400, nil)
	h.api(t, "GET", "/v1/images/e2e-missing:local", nil, 404, nil)
	h.api(t, "POST", path, map[string]any{"name": request.Name, "image": importedImage,
		"security": map[string]string{"network": "none"}}, 409, nil)
	cli := func(args ...string) string {
		t.Helper()
		out, stderr, err := h.commandCLI(t, nil, args...)
		require.NoError(t, err, "CLI %v: %s", args, stderr)
		return strings.TrimSpace(string(out))
	}
	require.Equal(t, first.ID, cli("ls", "--tag", "env=dev", "--tag", "project=demo", "-q"))
	require.Empty(t, cli("ls", "--tag", "env=prod", "--tag", "project=demo", "-q"))
	require.Equal(t, "hello", cli("exec", "frontend", "--", "echo", "hello"))
	cli("sandbox", "tags", "frontend", "--set", "env=test")
	require.Equal(t, map[string]string{"env": "test"}, h.inspect(t, first.ID).Tags)
	require.Contains(t, first.URL, "://frontend.localhost:")
	h.startApp(t, first.ID, "old")
	expectApp(t, first.URL+"/v1/mcp", "old|/v1/mcp")
	cli("sandbox", "stop", "frontend")
	var stopped models.CreateSandboxResponse
	h.api(t, "POST", path, request, 200, &stopped)
	require.Equal(t, "stopped", stopped.State)
	require.Equal(t, "test", stopped.Tags["env"])
	require.False(t, h.inspect(t, first.ID).Running)
	require.Equal(t, first.ID, cli("sandbox", "ensure", "frontend", "--image", importedImage, "--start", "-q"))
	require.True(t, h.inspect(t, first.ID).Running)
	h.remove(t, first.ID)
	expectUnavailable(t, first.URL)
	var next models.CreateSandboxResponse
	h.api(t, "POST", path, request, 201, &next)
	require.NoError(t, h.captureOwnership())
	require.NotEqual(t, first.ID, next.ID)
	require.Equal(t, first.URL, next.URL)
	h.startApp(t, next.ID, "new")
	expectApp(t, first.URL+"/swagger/", "new|/swagger/")
	h.remove(t, next.ID)
}
