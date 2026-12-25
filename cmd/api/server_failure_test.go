package main

import (
	"bytes"
	"context"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"opensbx/internal/api"
	"opensbx/internal/database"
	"opensbx/internal/firecracker/probe"
	"opensbx/internal/processctl"
	"opensbx/internal/sandbox"

	"github.com/stretchr/testify/require"
)

// Keep Docker's process-wide client, signal handlers and log writers isolated.
func mainCommand(t *testing.T, dir string, engine *httptest.Server, args ...string) *exec.Cmd {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	t.Cleanup(cancel)
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestMainProcessHelper$")
	cmd.Dir = dir
	cmd.Env = []string{
		"OPENSBX_MAIN_HELPER=1", "PATH=" + dir, "HOME=" + dir, "USERPROFILE=" + dir,
		"OPENSBX_DATA_DIR=" + filepath.Join(dir, "data"), "GIN_MODE=release",
		"DOCKER_HOST=tcp://" + engine.Listener.Addr().String(),
	}
	// main can exit before the testing package flushes the subprocess counters.
	if coverageDir := flagValue("test.gocoverdir"); coverageDir != "" {
		cmd.Args = append(cmd.Args, "-test.gocoverdir="+coverageDir)
		cmd.Env = append(cmd.Env, "GOCOVERDIR="+coverageDir)
	}
	cmd.Args = append(cmd.Args, "--")
	cmd.Args = append(cmd.Args, args...)
	return cmd
}

func TestDoctorFailureExitsWithoutExtraRuntimeError(t *testing.T) {
	engine := dockerFixture(t, "linux")
	cmd := mainCommand(t, t.TempDir(), engine, "doctor", "--runtime", "invalid", "--addr", engine.Listener.Addr().String())
	out, err := cmd.Output()
	var exit *exec.ExitError
	require.ErrorAs(t, err, &exit)
	require.Equal(t, 1, exit.ExitCode())
	require.Contains(t, string(out), "unsupported runtime invalid")
	require.NotContains(t, string(exit.Stderr), "opensbx:")
}

func TestServerStartupFailures(t *testing.T) {
	engine := dockerFixture(t, "linux")
	const db = "runtimes/docker/sandbox.db"
	for _, tc := range []struct {
		name, problemPath, want string
		args                    []string
	}{
		{"unknown runtime", "", "runtime selection failed", []string{"--runtime", "invalid"}},
		{"state directory", "", "local state:", []string{"--data-dir", "server.log"}},
		{"database lock", db + ".lock", "could not lock execution database", nil},
		{"control lock", "opensbx.lock", "open server control lock", nil},
		{"management key", "api.key", "management authentication", nil},
		{"database", db, "database: open", nil},
		{"isolation", "", "runtime validation failed", []string{"--isolation", "gvisor"}},
		{"catalog", "images/catalog.json", "image store:", nil},
		{"foreign platform", "", "application setup:", nil},
		{"snapshots", "", "snapshot recovery:", nil},
		{"pending intent", "", "sandbox recovery incomplete", nil},
		{"egress drift", "", "egress recovery:", nil},
		{"minimum profile", "", "minimum isolation profile:", []string{"--minimum-profile", "restricted"}},
		{"busy address", "", "api listen: address", nil},
		{"endpoint lock", "", "management endpoint:", nil},
		{"corrupt history", "", "prewarm setup:", nil},
		{"publish", "opensbx.pid", "record server process:", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			data := filepath.Join(dir, "data")
			logPath := filepath.Join(dir, "server.log")
			dbPath := filepath.Join(data, db)
			require.NoError(t, os.MkdirAll(filepath.Dir(dbPath), 0700))
			addr := "127.0.0.1:0"
			daemon := engine
			path := filepath.Join(data, tc.problemPath)
			switch tc.name {
			case "database lock":
				if runtime.GOOS == "windows" {
					require.NoError(t, os.Mkdir(path, 0700))
				} else {
					require.NoError(t, os.Symlink(filepath.Join(dir, "missing", "lock"), path))
				}
			case "foreign platform":
				daemon = dockerFixture(t, "windows")
			case "pending intent", "corrupt history", "snapshots", "egress drift":
				state := database.New(dbPath)
				pool, err := state.DB()
				require.NoError(t, err)
				defer pool.Close()
				switch tc.name {
				case "egress drift":
					// A committed allowlist guest with a live NIC must never
					// reach proxy attachment or public admission.
					daemon = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						w.Header().Set("Content-Type", "application/json")
						switch {
						case strings.HasSuffix(r.URL.Path, "/info"):
							_, _ = w.Write([]byte(`{"OSType":"linux","Architecture":"x86_64","ServerVersion":"27.1.0","DefaultRuntime":"runc"}`))
						case strings.HasSuffix(r.URL.Path, "/containers/native/json"):
							_, _ = w.Write([]byte(`{"Id":"native","Config":{"Labels":{"io.opensbx.attempt":"attempt"}},"State":{"Running":true},"HostConfig":{"Runtime":"runc","NetworkMode":"bridge"},"NetworkSettings":{}}`))
						default:
							engine.Config.Handler.ServeHTTP(w, r)
						}
					}))
					defer daemon.Close()
					p := sandbox.SecurityPolicy{Version: 1, Profile: "compatible", Network: "allowlist", Egress: sandbox.RuleSet{AllowDomains: "packages.example"}}
					require.NoError(t, state.Create(&database.Sandbox{ID: "public", NativeID: "native", AttemptToken: "attempt", RuntimeKind: "docker", Isolation: "default", Security: &p, ExpiresAt: new(time.Now().Add(time.Hour))}).Error)
				case "pending intent":
					require.NoError(t, state.Create(&database.Operation{ID: "pending", RuntimeKind: "docker", Kind: "delete", PublicID: "public", Token: "attempt"}).Error)
				case "snapshots":
					require.NoError(t, state.Create(&database.Snapshot{ID: "invalid", Name: "pending"}).Error)
				case "corrupt history":
					require.NoError(t, state.Exec(`INSERT INTO warm_histories (runtime, recent) VALUES ('docker', '{')`).Error)
				}
				require.NoError(t, pool.Close())
			case "busy address":
				addr = engine.Listener.Addr().String()
			case "endpoint lock":
				addr = reserveTCPAddress(t)
				require.NoError(t, os.Mkdir(filepath.Join(data, "api-"+strings.ReplaceAll(addr, ":", "_")+".lock"), 0700))
			case "publish":
				// Acquire removes stale PID files, but cannot remove a nonempty directory.
				require.NoError(t, os.MkdirAll(filepath.Join(path, "occupied"), 0700))
			default:
				if tc.problemPath != "" {
					require.NoError(t, os.MkdirAll(path, 0700))
				}
			}
			args := []string{"--runtime", "docker", "--addr", addr, "--log-file", logPath}
			out, err := mainCommand(t, dir, daemon, append(args, tc.args...)...).CombinedOutput()
			require.Error(t, err)
			require.Contains(t, string(out), tc.want)
			require.Contains(t, startupLog(logPath, 0), "server failed: "+tc.want)
			if tc.name != "control lock" {
				_, active, err := processctl.Running(data)
				require.NoError(t, err)
				require.False(t, active)
			}
			if tc.name == "endpoint lock" {
				assertListenerReleased(t, addr)
			}
			if tc.name == "publish" {
				require.Contains(t, string(out), "server stopped")
				endpoint, err := filepath.Glob(filepath.Join(data, "api-*.lock"))
				require.NoError(t, err)
				require.Empty(t, endpoint)
			}
			if tc.name == "pending intent" {
				state := database.New(dbPath)
				pool, err := state.DB()
				require.NoError(t, err)
				defer pool.Close()
				op, err := database.NewRepository(state).FindOperation("pending")
				require.NoError(t, err)
				require.NotNil(t, op)
			}
		})
	}
}

func TestFirecrackerRejectsUnavailableHostWithoutDockerFallback(t *testing.T) {
	if _, err := probe.Check(t.Context()); err == nil {
		t.Skip("Firecracker prerequisites are installed")
	}
	engine := dockerFixture(t, "linux")
	for _, prefix := range [][]string{nil, {"start"}} {
		dir := t.TempDir()
		addr := reserveTCPAddress(t)
		args := append(prefix, "--runtime", "firecracker", "--addr", addr)
		out, err := mainCommand(t, dir, engine, args...).CombinedOutput()
		require.Error(t, err)
		if runtime.GOOS != "linux" || runtime.GOARCH != "amd64" && runtime.GOARCH != "arm64" {
			require.Contains(t, string(out), "Firecracker requires Linux")
			require.NoDirExists(t, filepath.Join(dir, "data", "runtimes"))
		} else if len(prefix) == 0 {
			require.Contains(t, string(out), "runtime validation failed")
		} else {
			require.Contains(t, string(out), "Firecracker is not ready")
		}
		require.NoDirExists(t, filepath.Join(dir, "data", "runtimes", "docker"))
		assertListenerReleased(t, addr)
	}
}

func TestAppleServerValidatesServiceBeforeOpeningListener(t *testing.T) {
	if runtime.GOOS != "darwin" || runtime.GOARCH != "arm64" {
		t.Skip("Apple container requires Apple Silicon")
	}
	engine := dockerFixture(t, "linux")
	for _, tc := range []struct{ status, want string }{
		{`{"status":"stopped"}`, "service is not running"},
		{`{"status":"running","client":{"version":"1.7.1"},"server":{"version":"1.7.1"}}`, "minimum isolation profile:"},
	} {
		dir := t.TempDir()
		script := "#!/bin/sh\ntest \"$*\" = 'system status --format json' || exit 1\necho '" + tc.status + "'\n"
		require.NoError(t, os.WriteFile(filepath.Join(dir, "container"), []byte(script), 0700))
		cmd := mainCommand(t, dir, engine, "--runtime", "container", "--addr", "127.0.0.1:0", "--minimum-profile", "restricted")
		out, err := cmd.CombinedOutput()
		require.Error(t, err)
		if strings.Contains(string(out), "requires macOS 26 or later") {
			t.Skip("Apple container requires macOS 26+")
		}
		require.Contains(t, string(out), tc.want)
		require.NotContains(t, string(out), "listening on")
	}
}

func TestServerReadinessAndUnexpectedListenerFailure(t *testing.T) {
	require.ErrorContains(t, waitForAPIReady(t.Context(), "[broken"), "prepare API readiness check")
	for _, name := range []string{"canceled readiness", "lost listener"} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			lock, err := processctl.Acquire(dir)
			require.NoError(t, err)
			defer lock.Close()
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			require.NoError(t, err)
			defer listener.Close()
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if name == "canceled readiness" {
					cancel()
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				// The accepted connection can finish, but no further requests are possible.
				_ = listener.Close()
				w.WriteHeader(http.StatusOK)
			})}
			defer srv.Close()
			err = serveAPI(ctx, listener, srv, lock, func() {}, api.New(nil))
			if name == "canceled readiness" {
				require.ErrorIs(t, err, context.Canceled)
				require.NoFileExists(t, filepath.Join(dir, "opensbx.pid"))
			} else {
				require.ErrorContains(t, err, "api server stopped unexpectedly")
				require.ErrorIs(t, err, net.ErrClosed)
				require.FileExists(t, filepath.Join(dir, "opensbx.pid"))
			}
		})
	}
}

func TestShutdownForcesActiveConnectionsClosed(t *testing.T) {
	for _, reason := range []string{"timeout reached", "context canceled"} {
		t.Run(reason, func(t *testing.T) {
			started := make(chan struct{})
			release := make(chan struct{})
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				close(started)
				select {
				case <-r.Context().Done():
				case <-release:
				}
			}))
			defer srv.Close()
			defer close(release)
			result := make(chan error, 1)
			go func() {
				res, err := srv.Client().Get(srv.URL)
				if res != nil {
					res.Body.Close()
				}
				result <- err
			}()
			select {
			case <-started:
			case <-time.After(3 * time.Second):
				t.Fatal("request did not reach server")
			}
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			if reason == "timeout reached" {
				ctx, cancel = context.WithTimeout(t.Context(), 0)
				defer cancel()
			}
			var logs bytes.Buffer
			defer log.SetOutput(log.Writer())
			log.SetOutput(&logs)
			shutdownHTTP(ctx, srv.Config)
			require.Contains(t, logs.String(), "api shutdown: "+reason)
			select {
			case err := <-result:
				require.Error(t, err)
			case <-time.After(3 * time.Second):
				t.Fatal("client still connected after forced shutdown")
			}
		})
	}
}
