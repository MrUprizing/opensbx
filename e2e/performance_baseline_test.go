//go:build e2e && performance

package e2e_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"opensbx/internal/client"
	"opensbx/models"
)

// Record only hardware identifiers, not hostnames, paths or environment variables.
func recordMachine(t *testing.T, h *harness, env *performanceEnvironment) {
	t.Helper()
	f, err := os.Open(h.bin)
	require.NoError(t, err)
	defer f.Close()
	hash := sha256.New()
	_, err = io.Copy(hash, f)
	require.NoError(t, err)
	env.BinarySHA256 = fmt.Sprintf("%x", hash.Sum(nil))
	env.LogicalCPUs = runtime.NumCPU()
	value := func(command string, args ...string) string {
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		defer cancel()
		b, _ := exec.CommandContext(ctx, command, args...).Output()
		return strings.TrimSpace(string(b))
	}
	switch runtime.GOOS {
	case "darwin":
		env.CPU = value("sysctl", "-n", "machdep.cpu.brand_string")
		env.MemoryBytes, _ = strconv.ParseInt(value("sysctl", "-n", "hw.memsize"), 10, 64)
		env.OSVersion = value("sw_vers", "-productVersion")
	case "linux":
		env.OSVersion = value("uname", "-r")
		data, _ := os.ReadFile("/proc/cpuinfo")
		for line := range strings.Lines(string(data)) {
			key, v, _ := strings.Cut(line, ":")
			if strings.TrimSpace(key) == "model name" {
				env.CPU = strings.TrimSpace(v)
				break
			}
		}
		mem, _ := os.ReadFile("/proc/meminfo")
		var kb int64
		if _, err := fmt.Sscanf(string(mem), "MemTotal: %d kB", &kb); err == nil {
			env.MemoryBytes = kb * 1024
		}
	}
	if h.runtime == "docker" {
		info, err := h.native("info", "--format", "{{.NCPU}} vCPUs, {{.MemTotal}} bytes")
		require.NoError(t, err)
		env.RuntimeLimits = strings.TrimSpace(string(info))
	}
}

func observeDaemon(h *harness, report *performanceReport, phase string, work func()) {
	sampler := startProcessSampler(h.cmd.Process.Pid)
	defer func() { report.Phases[phase] = sampler.stop() }()
	work()
}

type firstOutput struct {
	bytes.Buffer
	first time.Time
}

func (w *firstOutput) Write(b []byte) (int, error) {
	if w.first.IsZero() && len(b) > 0 {
		w.first = time.Now()
	}
	return w.Buffer.Write(b)
}

func measureDirectCommands(t *testing.T, h *harness, id string, settings performanceSettings, report *performanceReport) {
	t.Helper()
	c, err := client.New(strings.TrimPrefix(h.endpoint, "http://"), h.key)
	require.NoError(t, err)
	defer c.Close()
	for range settings.iterations {
		var stdout firstOutput
		req := models.RunRequest{Sandbox: performanceRequest(nil).SandboxOptions, Exec: models.ExecCommandRequest{Command: "echo", Args: []string{"ok"}}}
		ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
		start := time.Now()
		code, err := c.Run(ctx, req, &stdout, io.Discard)
		elapsed := time.Since(start)
		cancel()
		require.NoError(t, err)
		require.Zero(t, code)
		require.Equal(t, "ok\n", stdout.String())
		require.False(t, stdout.first.IsZero())
		seriesByName(report, "run/first_result").add(stdout.first.Sub(start))
		seriesByName(report, "run/total").add(elapsed)
		for _, cmd := range []struct {
			name, command string
			args          []string
		}{
			{"true", "true", nil}, {"node_version", "node", []string{"--version"}},
		} {
			var out bytes.Buffer
			req := models.TerminalRequest{Exec: models.ExecCommandRequest{Command: cmd.command, Args: cmd.args}}
			req.Type = "start"
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			start := time.Now()
			code, err := c.Terminal(ctx, id, req, nil, &out, io.Discard, nil)
			elapsed := time.Since(start)
			cancel()
			require.NoError(t, err)
			require.Zero(t, code)
			if cmd.command == "node" {
				require.True(t, strings.HasPrefix(out.String(), "v25."))
			}
			seriesByName(report, "exec/"+cmd.name).add(elapsed)
		}
	}
}
