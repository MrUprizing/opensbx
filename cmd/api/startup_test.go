package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"opensbx/internal/cli"
	"opensbx/internal/config"
	"opensbx/internal/processctl"

	"github.com/stretchr/testify/require"
)

func TestStartupReadsOnlyCurrentChildDiagnostics(t *testing.T) {
	path := filepath.Join(t.TempDir(), "server.log")
	old := "OpenSBX ready (PID 42): 127.0.0.1:1234\n"
	current := "OpenSBX ready (PID 99): 127.0.0.1:1235\nOpenSBX ready (PID 42): [::1]:5678\nserver failed: migration error\n"
	require.NoError(t, os.WriteFile(path, []byte(old+current), 0600))
	require.Equal(t, "[::1]:5678", readyAddress(path, int64(len(old)), 42))
	require.ErrorContains(t, startupError(path, int64(len(old)), nil), "migration error")
	require.ErrorIs(t, startupError(path, int64(len(old+current)), os.ErrPermission), os.ErrPermission)
}

func TestStartupLogRejectsStaleAndInvalidEndpoints(t *testing.T) {
	path := filepath.Join(t.TempDir(), "server.log")
	require.ErrorContains(t, startupError(path, 0, nil), "exited before becoming ready")
	text := "OpenSBX ready (PID 42): 127.0.0.1:8888\n" + strings.Repeat("x", 64<<10) +
		"\nOpenSBX ready (PID 42): 127.0.0.1:0\nOpenSBX ready (PID 42): 192.0.2.1:1234\n"
	require.NoError(t, os.WriteFile(path, []byte(text), 0600))
	require.Empty(t, readyAddress(path, 0, 42))
	require.Empty(t, startupLog(filepath.Dir(path), 0))
}

func isolatedConfig(t *testing.T) *config.Config {
	t.Helper()
	dir := t.TempDir()
	t.Chdir(dir)
	for _, key := range []string{"BASE_DOMAIN", "PROXY_ADDR"} {
		t.Setenv(key, "")
		require.NoError(t, os.Unsetenv(key))
	}
	t.Setenv("ADDR", "127.0.0.1:0")
	t.Setenv("LOG_FILE", filepath.Join(dir, "server.log"))
	t.Setenv("OPENSBX_DATA_DIR", filepath.Join(dir, "data"))
	cfg, err := config.Parse(nil)
	require.NoError(t, err)
	return cfg
}

func TestServerCommandPreflight(t *testing.T) {
	cfg := isolatedConfig(t)
	t.Setenv("PATH", t.TempDir())
	invalid := []string{"-addr", "0.0.0.0:1234"}
	require.ErrorContains(t, startServer(t.Context(), invalid, io.Discard), "invalid start options")
	require.ErrorContains(t, stopServer(invalid, io.Discard), "invalid stop options")
	require.ErrorContains(t, runServer(invalid), "listen address")
	require.ErrorContains(t, runServer([]string{"-log-file", t.TempDir()}), "logging setup failed")
	require.ErrorContains(t, startServer(t.Context(), []string{"-runtime", "unknown"}, io.Discard), "could not select a runtime")
	require.ErrorContains(t, startServer(t.Context(), []string{"-runtime", "container"}, io.Discard), "Apple Container is not ready")
	require.ErrorContains(t, stopServer(nil, io.Discard), "not running")

	args := []string{"-runtime", "docker"}
	engine := dockerFixture(t, "linux")
	require.ErrorContains(t, startServer(t.Context(), append(args, "-addr", engine.Listener.Addr().String()), io.Discard), "already in use")
	file := filepath.Join(t.TempDir(), "file")
	require.NoError(t, os.WriteFile(file, nil, 0600))
	require.ErrorContains(t, startServer(t.Context(), append(args, "-data-dir", file), io.Discard), "not a directory")
	require.ErrorContains(t, startServer(t.Context(), append(args, "-log-file", filepath.Join(file, "log")), io.Discard), "prepare log directory")
	require.ErrorContains(t, startServer(t.Context(), append(args, "-log-file", t.TempDir()), io.Discard), "open log file")
	lock, err := processctl.Acquire(cfg.DataDir)
	require.NoError(t, err)
	defer lock.Close()
	require.ErrorContains(t, startServer(t.Context(), args, io.Discard), "already starting")
	require.ErrorContains(t, stopServer(nil, io.Discard), "is starting")
	require.NoError(t, lock.Publish(os.Getpid()))
	require.ErrorContains(t, startServer(t.Context(), args, io.Discard), fmt.Sprintf("already running (PID %d)", os.Getpid()))
	require.NoFileExists(t, cfg.LogFile)
}

func TestInterruptedCLIReportsExitStatus(t *testing.T) {
	cfg := isolatedConfig(t)
	engine := dockerFixture(t, "linux")
	t.Setenv("ADDR", engine.Listener.Addr().String())
	t.Setenv("API_KEY", "test-key")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	var exit *cli.ExitError
	require.ErrorAs(t, runCLIContext(ctx, []string{"health"}, io.Discard), &exit)
	require.Equal(t, 130, exit.Code)
	require.ErrorAs(t, runCLIContext(ctx, []string{"doctor", "--runtime", "invalid"}, io.Discard), &exit)
	require.Equal(t, 1, exit.Code)
	require.ErrorAs(t, runCLIContext(ctx, []string{"start", "--runtime", "docker", "--addr", "127.0.0.1:0"}, io.Discard), &exit)
	require.Equal(t, 130, exit.Code)
	require.NoFileExists(t, cfg.LogFile)
}

func TestCanceledBackgroundStartReapsChildBeforeReadiness(t *testing.T) {
	cfg := isolatedConfig(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	engine := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Interrupt after the child has taken the server lock, before readiness.
		cancel()
		select {
		case <-r.Context().Done():
		case <-time.After(10 * time.Second):
			t.Error("child did not close the runtime request")
		}
	}))
	defer engine.Close()
	cmd := mainCommand(t, filepath.Dir(cfg.LogFile), engine, "-runtime", "docker", "-addr", cfg.Addr, "-log-file", cfg.LogFile)
	var out bytes.Buffer
	err := startBackground(ctx, cmd, cfg, &out, 12*time.Second)
	require.ErrorIs(t, err, context.Canceled)
	require.Empty(t, out.String())
	require.NotNil(t, cmd.ProcessState)
	_, running, err := processctl.Running(cfg.DataDir)
	require.NoError(t, err)
	require.False(t, running)
}

func TestBackgroundServerLifecycle(t *testing.T) {
	cfg := isolatedConfig(t)
	engine := dockerFixture(t, "linux")
	dir := filepath.Dir(cfg.LogFile)
	cmd := mainCommand(t, dir, engine, "-runtime", "docker", "-addr", cfg.Addr, "-log-file", cfg.LogFile)
	var out bytes.Buffer
	err := startBackground(t.Context(), cmd, cfg, &out, 10*time.Second)
	if cmd.Process != nil {
		defer cmd.Process.Kill()
	}
	require.NoError(t, err)
	pid, running, err := processctl.Running(cfg.DataDir)
	require.NoError(t, err)
	require.True(t, running)
	require.Equal(t, cmd.Process.Pid, pid)
	addr := readyAddress(cfg.LogFile, 0, pid)
	require.NotEmpty(t, addr)
	require.Equal(t, fmt.Sprintf("OpenSBX started (PID %d). API: http://%s\nLogs: %s\n", pid, addr, cfg.LogFile), out.String())
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	require.NoError(t, waitForAPIReady(ctx, addr))
	out.Reset()
	require.NoError(t, stopServer(nil, &out))
	require.Equal(t, fmt.Sprintf("OpenSBX stopped (PID %d).\n", pid), out.String())
	assertListenerReleased(t, addr)
	require.NoFileExists(t, filepath.Join(cfg.DataDir, "opensbx.pid"))
	require.Contains(t, startupLog(cfg.LogFile, 0), "server stopped")
}

func TestBackgroundLaunchFailures(t *testing.T) {
	cfg := isolatedConfig(t)
	dir := filepath.Dir(cfg.LogFile)
	engine := dockerFixture(t, "linux")
	require.NoError(t, os.WriteFile(cfg.LogFile, []byte("server failed: stale error\n"), 0600))
	launch := func(cmd *exec.Cmd, timeout time.Duration) error {
		t.Helper()
		err := startBackground(t.Context(), cmd, cfg, io.Discard, timeout)
		if cmd.Process != nil {
			t.Cleanup(func() { _ = cmd.Process.Kill() })
		}
		return err
	}
	require.ErrorContains(t, launch(exec.Command(filepath.Join(dir, "missing")), time.Second), "start OpenSBX process")
	cmd := mainCommand(t, dir, engine, "-runtime", "docker", "--isolation", "gvisor", "-addr", cfg.Addr, "-log-file", cfg.LogFile)
	err := launch(cmd, 10*time.Second)
	require.ErrorContains(t, err, "runsc")
	require.NotContains(t, err.Error(), "stale error")

	// A different process won the lock between the preflight and the fork.
	lock, err := processctl.Acquire(cfg.DataDir)
	require.NoError(t, err)
	defer lock.Close()
	require.NoError(t, lock.Publish(os.Getpid()))
	err = launch(mainCommand(t, dir, engine, "-runtime", "docker", "-addr", cfg.Addr), 10*time.Second)
	require.NoError(t, lock.Close())
	require.ErrorContains(t, err, fmt.Sprintf("already running (PID %d)", os.Getpid()))

	// Expire the deadline immediately, before the child can report readiness.
	cmd = mainCommand(t, dir, engine, "-runtime", "docker", "-addr", cfg.Addr)
	require.ErrorContains(t, launch(cmd, 0), "did not become ready")
	cfg.DataDir = cfg.LogFile
	require.ErrorContains(t, launch(mainCommand(t, dir, engine, "-h"), time.Second), "not a directory")
}
