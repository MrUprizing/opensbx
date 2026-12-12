//go:build e2e && performance

package e2e_test

import (
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"opensbx/models"
)

// TestParallelLifecycle measures complete batches against a real daemon.
// Keep native load small enough for a two-core Docker Desktop installation.
func TestParallelLifecycle(t *testing.T) {
	h := newHarness(t)
	h.images(t)
	h.remove(t, h.create(t, nil).ID)
	for _, n := range []int{1, 2, 4} {
		ids := make([]string, n)
		type response struct {
			status int
			body   []byte
			err    error
		}
		batch := func(operation string, args any, want int) {
			t.Helper()
			start := make(chan struct{})
			results := make([]response, n)
			var wg sync.WaitGroup
			for i, id := range ids {
				wg.Go(func() {
					path := "/v1/sandboxes"
					if id != "" {
						path += "/" + id + "/" + operation
					}
					<-start
					r := &results[i]
					r.status, r.body, r.err = h.request("POST", path, args, h.key, nil)
				})
			}
			at := time.Now()
			close(start)
			wg.Wait()
			elapsed := time.Since(at)
			for i, r := range results {
				require.NoError(t, r.err)
				require.Equal(t, want, r.status, "%s: %s", operation, r.body)
				switch operation {
				case "create":
					var sb models.CreateSandboxResponse
					require.NoError(t, json.Unmarshal(r.body, &sb))
					require.NotEmpty(t, sb.ID)
					ids[i] = sb.ID
				case "cmd":
					var cmd models.CommandResponse
					require.NoError(t, json.Unmarshal(r.body, &cmd))
					require.NotEmpty(t, cmd.Command.ID)
				}
			}
			t.Logf("%s workers=%d elapsed=%s ops/s=%.2f", operation, n, elapsed, float64(n)/elapsed.Seconds())
		}
		batch("create", models.CreateSandboxRequest{Image: importedImage, Timeout: 300}, 201)
		require.NoError(t, h.captureOwnership())
		for _, id := range ids {
			require.Contains(t, h.owned, id)
		}
		batch("restart", nil, 200)
		batch("stop", nil, 200)
		batch("start", nil, 200)
		for range 3 {
			batch("renew-expiration", map[string]int{"timeout": 300}, 200)
			batch("cmd", models.ExecCommandRequest{Command: "echo", Args: []string{"ok"}}, 200)
		}
		for _, id := range ids {
			require.True(t, h.inspect(t, id).Running)
			h.remove(t, id)
		}
	}
}
