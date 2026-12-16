package doctor

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestLocalDockerDiagnostics(t *testing.T) {
	home := t.TempDir()
	t.Chdir(home)
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	for _, key := range []string{"DOCKER_CERT_PATH", "DOCKER_TLS_VERIFY", "DOCKER_API_VERSION"} {
		t.Setenv(key, "")
	}
	data := filepath.Join(home, ".local", "share", "opensbx")
	require.NoError(t, os.MkdirAll(data, 0700))
	for _, tc := range []struct {
		name, host, failedPath, message string
	}{
		{"invalid configuration", "invalid", "", "configuration is invalid"},
		{"remote daemon", "tcp://192.0.2.1:2375", "", "endpoint is not local"},
		{"ping failure", "", "_ping", "daemon is unavailable"},
		{"info failure", "", "info", "information is unavailable"},
		{"healthy daemon", "", "", "27.1.0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			host := tc.host
			if host == "" {
				engine := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					path := filepath.Base(r.URL.Path)
					if path == tc.failedPath {
						http.Error(w, "private daemon error", http.StatusServiceUnavailable)
						return
					}
					switch path {
					case "_ping":
						w.Header().Set("API-Version", "1.54")
						_, _ = io.WriteString(w, "OK")
					case "info":
						_, _ = io.WriteString(w, `{"ServerVersion":"27.1.0","DefaultRuntime":"runsc","Runtimes":{"runsc":{}}}`)
					default:
						t.Errorf("unexpected Docker request: %s", r.URL.Path)
						http.NotFound(w, r)
					}
				}))
				defer engine.Close()
				host = "tcp://" + engine.Listener.Addr().String()
			}
			t.Setenv("DOCKER_HOST", host)
			r := Local(t.Context(), Options{})
			require.Equal(t, "docker", r.Runtime)
			require.Equal(t, "runtime", r.Checks[1].Name)
			require.Contains(t, r.Checks[1].Message, tc.message)
			require.NotContains(t, r.Checks[1].Message, "private daemon error")
			if tc.host != "" || tc.failedPath != "" {
				require.Equal(t, Fail, r.Checks[1].Status)
				require.NotEmpty(t, r.Checks[1].Fix)
				require.Equal(t, "data-dir", r.Checks[2].Name)
				return
			}
			require.False(t, r.Failed())
			require.Equal(t, Pass, r.Checks[1].Status)
			require.Equal(t, "docker-runsc", r.Checks[2].Name)
			require.Equal(t, Pass, r.Checks[2].Status)
			require.Contains(t, r.Checks[2].Message, "is Docker's default")
			require.Equal(t, "data-dir", r.Checks[3].Name)
			require.Equal(t, Pass, r.Checks[3].Status)
		})
	}
}

func TestDockerEndpointMetadataAndPipes(t *testing.T) {
	for _, endpoint := range []string{"tcp://user@localhost:1", "tcp://localhost:1?x", "http://localhost:1#x", "npipe:////remote/pipe/docker_engine"} {
		require.Error(t, validateLocalDockerEndpoint(endpoint), endpoint)
	}
	require.NoError(t, validateLocalDockerEndpoint("npipe:////./PIPE/docker_engine"))
}

func TestAppleUnsupportedHostStopsBeforeCLIProbes(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	r := Report{Runtime: "container", Platform: "darwin/amd64"}
	runtimeCheck(t.Context(), &r)
	require.Len(t, r.Checks, 1)
	require.Equal(t, "runtime-host", r.Checks[0].Name)
	require.Equal(t, Fail, r.Checks[0].Status)
}

func TestFirecrackerDiagnostics(t *testing.T) {
	for _, platform := range []string{"darwin/arm64", "linux/386"} {
		r := Report{Runtime: "firecracker", Platform: platform}
		runtimeCheck(t.Context(), &r)
		require.Len(t, r.Checks, 1)
		require.Equal(t, "runtime-host", r.Checks[0].Name)
		require.Equal(t, Fail, r.Checks[0].Status)
	}
	for _, tc := range []struct {
		platform string
		err      error
		want     Status
		message  string
	}{
		{"linux/amd64", nil, Pass, "1.2.3"},
		{"linux/arm64", os.ErrPermission, Fail, os.ErrPermission.Error()},
	} {
		r := Report{Runtime: "firecracker", Platform: tc.platform}
		firecrackerCheck(t.Context(), &r, func(ctx context.Context) (string, error) {
			_, bounded := ctx.Deadline()
			require.True(t, bounded)
			return "1.2.3", tc.err
		})
		require.Len(t, r.Checks, 1)
		require.Equal(t, tc.want, r.Checks[0].Status)
		require.Contains(t, r.Checks[0].Message, tc.message)
	}
	var r Report
	legacyCheck(&r, "firecracker", filepath.Join(t.TempDir(), "sandbox.db"))
	require.True(t, r.Failed())
	require.Contains(t, r.Checks[0].Message, "does not support --legacy-db")
}

func TestDirectoryAndLegacyDiagnostics(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "sandbox-container.db")
	require.NoError(t, os.WriteFile(path, []byte("unopened"), 0600))
	var r Report
	legacyCheck(&r, "container", dir)
	legacyCheck(&r, "container", path)
	dataDirCheck(&r, path)
	dataDirCheck(&r, path+"\x00")
	catalogCheck(&r, path+"\x00")
	require.Len(t, r.Checks, 5)
	require.Equal(t, Fail, r.Checks[0].Status)
	require.Equal(t, Warning, r.Checks[1].Status)
	require.Contains(t, r.Checks[1].Message, "not opened")
	require.Contains(t, r.Checks[2].Message, "not a directory")
	require.Contains(t, r.Checks[3].Message, "cannot inspect")
	require.Contains(t, r.Checks[4].Message, "cannot be inspected")
	if runtime.GOOS != "windows" {
		t.Setenv("HOME", "")
		require.Equal(t, ".", homeDir())
		require.NoError(t, os.Chmod(dir, 0750))
		var shared Report
		dataDirCheck(&shared, dir)
		require.Equal(t, Warning, shared.Checks[0].Status)
		require.Contains(t, shared.Checks[0].Fix, "0700")
	}
}

func TestDiskSpaceThresholdAndUnavailableVolume(t *testing.T) {
	// An invalid path must not be truncated to an existing volume.
	available, err := freeDisk(t.TempDir() + "\x00other")
	require.Error(t, err)
	require.Zero(t, available)
	free, err := freeDisk(filepath.Join(t.TempDir(), "missing"))
	require.Error(t, err)
	var r Report
	diskCheck(&r, free, err)
	diskCheck(&r, (512<<20)-1, nil)
	diskCheck(&r, 512<<20, nil)
	require.Equal(t, Warning, r.Checks[0].Status)
	require.Contains(t, r.Checks[0].Message, "unavailable")
	require.Equal(t, Warning, r.Checks[1].Status)
	require.Contains(t, r.Checks[1].Message, "511 MiB")
	require.Contains(t, r.Checks[1].Fix, "512 MiB")
	require.Equal(t, Pass, r.Checks[2].Status)
}

type failingWriter struct{ remaining int }

func (w *failingWriter) Write(p []byte) (int, error) {
	if w.remaining == 0 {
		return 0, io.ErrClosedPipe
	}
	w.remaining--
	return len(p), nil
}

func TestReportPropagatesWriteErrors(t *testing.T) {
	var r Report
	r.Add("runtime", Fail, "offline", "start the service")
	for _, n := range []int{0, 1} {
		require.ErrorIs(t, r.WriteText(&failingWriter{n}), io.ErrClosedPipe)
	}
	require.ErrorIs(t, r.WriteJSON(&failingWriter{}), io.ErrClosedPipe)
}
