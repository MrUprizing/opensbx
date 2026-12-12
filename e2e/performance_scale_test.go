//go:build e2e && performance

package e2e_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"opensbx/internal/client"
	"opensbx/models"
)

func (r *performanceReport) record(name, scope string, elapsed time.Duration) {
	for _, s := range r.Measurements {
		if s.Name == name {
			s.add(elapsed)
			return
		}
	}
	s := newPerformanceSeries(name, "ms", scope)
	s.add(elapsed)
	r.Measurements = append(r.Measurements, s)
}

func measureLoadSteps(t *testing.T, h *harness, main models.CreateSandboxResponse, settings performanceSettings, r *performanceReport) {
	rates := []int{5, 50, 100}
	if settings.profile == "stress" {
		rates = append(rates, 200)
	}
	for _, rate := range rates {
		if rate == settings.rate {
			continue
		}
		step := settings
		step.rate = rate
		load := &performanceReport{Measurements: []*performanceSeries{newPerformanceSeries("http/load", "ms", "HTTP load window including drain")}}
		prefix := fmt.Sprintf("load_%d", rate)
		observeDaemon(h, r, prefix, func() {
			measureHTTPPerformance(t, h, main.ID, main.URL, r.Dataset.CommandHistory, step, load)
		})
		require.False(t, t.Failed(), "load collector failed")
		r.LoadSteps = append(r.LoadSteps, *load.HTTP)
		for _, s := range load.Measurements {
			s.Name = prefix + "/" + s.Name
			r.Measurements = append(r.Measurements, s)
		}
	}
}

// The coordinator owns all testing.T failures, report updates and ownership
// bookkeeping. Always join native calls, including after partial batch failure.
func simultaneous(n int, work func(int)) time.Duration {
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			<-start
			work(i)
		})
	}
	at := time.Now()
	close(start)
	wg.Wait()
	return time.Since(at)
}

type capacityObservation struct {
	Guests     int     `json:"guests"`
	GuestCPU   float64 `json:"guest_cpu_percent_sum"`
	GuestBytes uint64  `json:"guest_memory_bytes_sum"`
	StateBytes int64   `json:"execution_state_bytes"`
}

// Query the sandbox API outside the batch timers. Guest samples are staggered,
// not a simultaneous reading of the runtime's total footprint.
func measureCapacity(t *testing.T, h *harness, items []models.CreateSandboxResponse) capacityObservation {
	result := capacityObservation{Guests: len(items)}
	for _, item := range items {
		var stats models.SandboxStats
		h.api(t, "GET", "/v1/sandboxes/"+item.ID+"/stats", nil, 200, &stats)
		require.Positive(t, stats.Memory.Limit)
		result.GuestCPU += stats.CPU
		result.GuestBytes += stats.Memory.Usage
	}
	err := filepath.WalkDir(filepath.Join(h.data, "runtimes", h.runtime), func(_ string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.Type().IsRegular() {
			info, err := d.Info()
			if err != nil {
				return err
			}
			result.StateBytes += info.Size()
		}
		return nil
	})
	require.NoError(t, err)
	return result
}

func measureSandboxBatches(t *testing.T, h *harness, settings performanceSettings, r *performanceReport) {
	r.Capacity = map[string]capacityObservation{}
	levels := []int{1, 2, 4, 5, 8, 10, 16, 32, 50, 100}
	if !slices.Contains(levels, settings.maxSandboxes) {
		levels = append(levels, settings.maxSandboxes)
		slices.Sort(levels)
	}
	for _, n := range levels {
		if n > settings.maxSandboxes {
			break
		}
		r.Dataset.ConcurrentRuntimeSandboxes = max(r.Dataset.ConcurrentRuntimeSandboxes, n)
		results := make([]models.CreateSandboxResponse, n)
		errs := make([]error, n)
		label := fmt.Sprintf("sandboxes/%d", n)
		observeDaemon(h, r, label, func() {
			elapsed := simultaneous(n, func(i int) {
				_, body, err := timedPerformanceRequest(h, "POST", "/v1/sandboxes", performanceRequest(nil), 201)
				if err == nil {
					err = json.Unmarshal(body, &results[i])
				}
				errs[i] = err
			})
			require.NoError(t, h.captureOwnership())
			states, err := h.inventory()
			require.NoError(t, err)
			ids := map[string]bool{}
			for i, item := range results {
				require.NoError(t, errs[i])
				require.False(t, ids[item.ID])
				ids[item.ID] = true
				require.Equal(t, "running", states[h.owned[item.ID]])
			}
			r.record(label+"/create", "wall time of simultaneous create requests, excluding verification", elapsed)
			time.Sleep(3 * time.Second)
			r.Capacity[label] = measureCapacity(t, h, results)
			elapsed = simultaneous(n, func(i int) {
				_, _, errs[i] = timedPerformanceRequest(h, "DELETE", "/v1/sandboxes/"+results[i].ID, nil, 204)
			})
			states, err = h.inventory()
			require.NoError(t, err)
			for i, item := range results {
				require.NoError(t, errs[i])
				require.NotContains(t, states, h.owned[item.ID])
			}
			r.record(label+"/delete", "wall time of simultaneous deletes", elapsed)
		})
	}
}

func measureCommandBatches(t *testing.T, h *harness, id string, r *performanceReport) {
	c, err := client.New(strings.TrimPrefix(h.endpoint, "http://"), h.key)
	require.NoError(t, err)
	defer c.Close()
	run := func(command string, args []string, expected string) error {
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		req := models.TerminalRequest{Exec: models.ExecCommandRequest{Command: command, Args: args}}
		req.Type = "start"
		var out bytes.Buffer
		code, err := c.Terminal(ctx, id, req, nil, &out, io.Discard, nil)
		if err != nil {
			return err
		}
		if code != 0 || out.String() != expected {
			return fmt.Errorf("unexpected %s exit or output", command)
		}
		return nil
	}
	for _, n := range []int{1 << 10, 100 << 10, 1 << 20} {
		expected := strings.Repeat("x", n)
		script := fmt.Sprintf("process.stdout.write('x'.repeat(%d))", n)
		start := time.Now()
		require.NoError(t, run("node", []string{"-e", script}, expected))
		r.record(fmt.Sprintf("output/%d_bytes", n), "WebSocket command and validated output", time.Since(start))
	}
	start := time.Now()
	for range 100 {
		require.NoError(t, run("true", nil, ""))
	}
	r.record("commands/100_sequential", "100 complete WebSocket sessions in sequence", time.Since(start))
	for _, n := range []int{2, 4, 8, 16} {
		errs := make([]error, n)
		elapsed := simultaneous(n, func(i int) { errs[i] = run("true", nil, "") })
		for _, err := range errs {
			require.NoError(t, err)
		}
		r.record(fmt.Sprintf("commands/%d_parallel", n), "batch of WebSocket sessions through exit", elapsed)
	}
}
