package applecontainer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"sync"
	"time"

	"opensbx/internal/runtimeio"
	"opensbx/internal/sandbox"
)

func (c *Client) running(ctx context.Context, id string) error {
	_, err := c.runningInfo(ctx, id)
	return err
}

func (c *Client) runningInfo(ctx context.Context, id string) (containerInfo, error) {
	info, err := c.lookup(ctx, id)
	if err != nil {
		return containerInfo{}, err
	}
	if info.Status.State != "running" {
		return containerInfo{}, sandbox.ErrNotRunning
	}
	return info, nil
}
func (c *Client) file(ctx context.Context, id, path, script, content string) (string, error) {
	if err := runtimeio.ValidateGuestPath(path); err != nil {
		return "", err
	}
	unlock, err := c.lifecycle.Lock(ctx, id)
	if err != nil {
		return "", err
	}
	release := sync.OnceFunc(unlock)
	defer release()
	if err := c.repo.WithContext(ctx).RequireIdle("container", id); err != nil {
		return "", err
	}
	if err := c.running(ctx, id); err != nil {
		return "", err
	}
	// Only the fixed script is shell source, and only inside the guest. A path
	// beginning with '-' is made explicitly relative by the fixed script.
	args := []string{"exec", "--interactive", id, "/bin/sh", "-c", runtimeio.FilePath + script, "opensbx-file", path}
	b, err := c.runWithStart(ctx, strings.NewReader(content), release, args...)
	var status cliExitStatus
	if errors.As(err, &status) {
		if classified := runtimeio.FileExitError(script, int(status)); classified != nil {
			return "", classified
		}
	}
	return string(b), err
}
func (c *Client) ReadFile(ctx context.Context, id, path string) (string, error) {
	return c.file(ctx, id, path, runtimeio.ReadFileScript, "")
}
func (c *Client) WriteFile(ctx context.Context, id, path, content string) error {
	if strings.HasSuffix(path, "/") {
		return fmt.Errorf("%w: guest file path cannot end in /", sandbox.ErrInvalidInput)
	}
	if len(content) > outputLimit {
		return fmt.Errorf("%w: file content exceeds 4 MiB", sandbox.ErrInvalidInput)
	}
	_, err := c.file(ctx, id, path, runtimeio.MakeParentsScript+` && cat > "$1"`, content)
	return err
}
func (c *Client) DeleteFile(ctx context.Context, id, path string) error {
	_, err := c.file(ctx, id, path, `exec rm -rf -- "$1"`, "")
	return err
}
func (c *Client) ListDir(ctx context.Context, id, path string) (string, error) {
	return c.file(ctx, id, path, runtimeio.ListDirScript, "")
}

type statsSample struct {
	ID             string   `json:"id"`
	CPU            *uint64  `json:"cpuUsageUsec"`
	RX             *uint64  `json:"networkRxBytes"`
	TX             *uint64  `json:"networkTxBytes"`
	CPUUtilization *float64 `json:"cpuUtilization"`
	Memory         *uint64  `json:"memoryUsageBytes"`
	Limit          *uint64  `json:"memoryLimitBytes"`
	PIDs           *uint64  `json:"numProcesses"`
}

func (c *Client) sample(ctx context.Context, id string) (statsSample, time.Time, error) {
	b, err := c.run(ctx, nil, "stats", "--no-stream", "--format", "json", id)
	at := c.now()
	if err != nil {
		return statsSample{}, at, err
	}
	var samples []statsSample
	if err := json.Unmarshal(b, &samples); err != nil || len(samples) != 1 {
		return statsSample{}, at, errors.New("runtime: Apple stats sample is missing or invalid")
	}
	s := samples[0]
	return s, at, s.validate(id)
}

func (s statsSample) validate(id string) error {
	if s.ID != id || s.CPU == nil || s.Memory == nil || s.Limit == nil || s.PIDs == nil || *s.Limit == 0 {
		return errors.New("runtime: Apple stats sample is incomplete")
	}
	return nil
}

func (s statsSample) stats() runtimeio.SandboxStats {
	counters := sandbox.Counters{RXBytes: s.RX, TXBytes: s.TX}
	if *s.CPU <= math.MaxUint64/1000 {
		counters.CPUNS = new(*s.CPU * 1000)
	}
	return runtimeio.SandboxStats{Counters: counters, PIDs: *s.PIDs,
		Memory: runtimeio.MemoryUsage{Usage: *s.Memory, Limit: *s.Limit, Percent: float64(*s.Memory) / float64(*s.Limit) * 100}}
}

func (c *Client) usage(ctx context.Context, id string) (runtimeio.SandboxStats, error) {
	// The native runner can read cumulative counters directly. Never retry a
	// failed observation through the two-second CLI while holding a native lock.
	if reader, ok := c.runner.(interface {
		counters(context.Context, string) (statsSample, error)
	}); ok {
		s, err := reader.counters(ctx, id)
		if err != nil {
			return runtimeio.SandboxStats{}, err
		}
		if err := s.validate(id); err != nil {
			return runtimeio.SandboxStats{}, err
		}
		return s.stats(), nil
	}
	s, _, err := c.sample(ctx, id)
	if err != nil {
		return runtimeio.SandboxStats{}, err
	}
	return s.stats(), nil
}

func (c *Client) Stats(ctx context.Context, id string) (runtimeio.SandboxStats, error) {
	var result runtimeio.SandboxStats
	initial, err := c.lookup(ctx, id)
	if err != nil {
		return result, err
	}
	if initial.Status.State != "running" {
		return result, sandbox.ErrNotRunning
	}
	latest, t1, err := c.sample(ctx, id)
	if err != nil {
		return result, err
	}
	var cpuPercent float64
	if latest.CPUUtilization != nil {
		// 1.7.1 already measures two samples per call. One full core is 1.0.
		cpuPercent = *latest.CPUUtilization * 100
		if cpuPercent < 0 || math.IsInf(cpuPercent, 0) {
			return result, errors.New("runtime: invalid Apple CPU utilization")
		}
	} else {
		// 1.4.1 and partial reports expose only the cumulative CPU counter.
		firstCPU := *latest.CPU
		var t2 time.Time
		latest, t2, err = c.sample(ctx, id)
		if err != nil {
			return result, err
		}
		elapsed := t2.Sub(t1).Seconds() * 1e6
		if elapsed <= 0 || *latest.CPU < firstCPU {
			return result, errors.New("runtime: Apple CPU counters reset or sampling clock did not advance")
		}
		cpuPercent = float64(*latest.CPU-firstCPU) / elapsed * 100
	}
	// Sampling is read-only and holds no lifecycle lock. Reject a result if
	// ownership disappeared or the sandbox stopped/restarted during sampling.
	current, err := c.lookup(ctx, id)
	if err != nil {
		return result, err
	}
	if current.Status.State != "running" {
		return result, sandbox.ErrNotRunning
	}
	if string(current.Status.StartedDate) != string(initial.Status.StartedDate) {
		return result, errors.New("sandbox restarted during Apple stats sampling")
	}
	result = latest.stats()
	result.CPU = cpuPercent
	return result, nil
}
