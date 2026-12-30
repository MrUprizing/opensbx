//go:build e2e && performance

package e2e_test

import (
	"context"
	"encoding/json"
	"io"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"opensbx/internal/client"
	"opensbx/internal/database"
	"opensbx/models"

	"github.com/stretchr/testify/require"
)

// Compare the same local image and daemon, with materialization primed in both
// cases. Keep preparation outside the hit timer and report refill separately.
func TestPrewarmPerformance(t *testing.T) {
	measurePrewarming(t, nil)
}

func TestOfflinePrewarmPerformance(t *testing.T) {
	measurePrewarming(t, &models.SecurityOptions{Network: "none"})
}

// Keep refill out of the lifecycle timings and verify that a fast result
// didn't come from a cold fallback or dropping the final observations.
func TestWarmLifecyclePerformance(t *testing.T) {
	h := newHarness(t)
	h.images(t)
	ready := func() {
		var target models.WarmStatus
		h.api(t, "POST", "/v1/warm", models.WarmRequest{Image: importedImage, Count: 1}, 200, &target)
		require.Equal(t, 1, target.Ready)
	}
	ready()
	var create, refill, restart, stop []time.Duration
	for range 9 {
		var created models.CreateSandboxResponse
		start := time.Now()
		h.api(t, "POST", "/v1/sandboxes", models.SandboxOptions{Image: importedImage}, 201, &created)
		create = append(create, time.Since(start))
		start = time.Now()
		ready()
		refill = append(refill, time.Since(start))
		require.NoError(t, h.captureOwnership())
		path := "/v1/sandboxes/" + created.ID
		var detail models.SandboxDetail
		h.api(t, "GET", path, nil, 200, &detail)
		require.True(t, detail.Prewarmed)

		start = time.Now()
		h.api(t, "POST", path+"/restart", nil, 200, nil)
		restart = append(restart, time.Since(start))
		start = time.Now()
		h.api(t, "POST", path+"/stop", nil, 200, nil)
		stop = append(stop, time.Since(start))
		var history models.SandboxEvents
		h.api(t, "GET", path+"/events", nil, 200, &history)
		require.Len(t, history.Sessions, 2)
		for _, session := range history.Sessions {
			require.NotNil(t, session.SampledAt)
			if h.runtime != "firecracker" {
				// Older guest kits can report memory only.
				require.NotNil(t, session.CPUNS)
			}
		}
		h.remove(t, created.ID)
	}
	h.api(t, "DELETE", "/v1/warm", models.RemoveWarmRequest{All: true}, 204, nil)
	require.NoError(t, h.emptyDB())
	for name, samples := range map[string][]time.Duration{"claim": create, "refill": refill, "restart": restart, "stop": stop} {
		slices.Sort(samples)
		t.Logf("%s p50=%v max=%v", name, samples[len(samples)/2], samples[len(samples)-1])
	}
}

func measurePrewarming(t *testing.T, security *models.SecurityOptions) {
	h := newHarness(t)
	h.images(t)
	c, err := client.New(strings.TrimPrefix(h.endpoint, "http://"), h.key)
	require.NoError(t, err)
	defer c.Close()
	type sample struct {
		first, total time.Duration
	}
	run := func() sample {
		ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
		defer cancel()
		var stdout firstOutput
		request := models.RunRequest{Sandbox: models.SandboxOptions{Image: importedImage, Security: security},
			Exec: models.ExecCommandRequest{Command: "echo", Args: []string{"ok"}}}
		start := time.Now()
		code, err := c.Run(ctx, request, &stdout, io.Discard)
		elapsed := time.Since(start)
		if err != nil || code != 0 || stdout.String() != "ok\n" {
			t.Errorf("run: code=%d stdout=%q error=%v", code, stdout.String(), err)
		}
		return sample{stdout.first.Sub(start), elapsed}
	}
	ready := func(count int) time.Duration {
		start := time.Now()
		var target models.WarmStatus
		h.api(t, "POST", "/v1/warm", models.WarmRequest{Image: importedImage, Count: count, Security: security}, 200, &target)
		require.Equal(t, count, target.Ready)
		if security != nil {
			require.Equal(t, security.Network, target.Network)
		}
		return time.Since(start)
	}
	run()
	for _, count := range []int{0, 1} {
		if count > 0 {
			t.Logf("initial fill: %v", ready(count))
			db, closeDB, err := h.database()
			require.NoError(t, err)
			var row database.Sandbox
			err = db.Where("warm = ?", true).First(&row).Error
			closeDB()
			require.NoError(t, err)
			require.NoError(t, h.captureOwnership())
			if h.runtime == "firecracker" {
				states, err := h.inventory()
				require.NoError(t, err)
				require.Equal(t, "running", states[row.NativeID])
			} else {
				stats, err := h.native("stats", "--no-stream", "--format", "json", row.NativeID)
				require.NoError(t, err)
				if h.runtime == "docker" {
					var usage struct{ MemUsage, CPUPerc string }
					require.NoError(t, json.Unmarshal(stats, &usage))
					t.Logf("idle guest memory=%s cpu=%s", usage.MemUsage, usage.CPUPerc)
				} else {
					var usage []struct{ MemoryUsageBytes uint64 }
					require.NoError(t, json.Unmarshal(stats, &usage))
					require.Len(t, usage, 1)
					t.Logf("idle guest memory=%d bytes", usage[0].MemoryUsageBytes)
				}
			}
		}
		var create, first, total, refill []time.Duration
		for range 9 {
			var created models.CreateSandboxResponse
			start := time.Now()
			h.api(t, "POST", "/v1/sandboxes", models.SandboxOptions{Image: importedImage, Security: security}, 201, &created)
			create = append(create, time.Since(start))
			require.NoError(t, h.captureOwnership())
			require.Contains(t, h.owned, created.ID)
			h.remove(t, created.ID)
			if count > 0 {
				ready(count)
			}
		}
		for range 9 {
			result := run()
			first = append(first, result.first)
			total = append(total, result.total)
			if count > 0 {
				refill = append(refill, ready(count))
			}
		}
		for name, values := range map[string][]time.Duration{"create": create, "first": first, "total": total, "remaining refill": refill} {
			if len(values) > 0 {
				slices.Sort(values)
				t.Logf("ready=%d %s p50=%v max=%v", count, name, values[len(values)/2], values[len(values)-1])
			}
		}
		if count > 0 {
			ready(2)
		}
		var burst [4]sample
		var wg sync.WaitGroup
		for i := range burst {
			wg.Go(func() { burst[i] = run() })
		}
		wg.Wait()
		for _, result := range burst {
			t.Logf("ready=%d burst first=%v total=%v", count*2, result.first, result.total)
		}
		if count > 0 {
			t.Logf("remaining burst refill: %v", ready(2))
			h.api(t, "DELETE", "/v1/warm", models.RemoveWarmRequest{All: true}, 204, nil)
		}
		require.NoError(t, h.emptyDB())
	}
}
