package cli

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/netip"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"opensbx/internal/doctor"
	"opensbx/internal/localauth"
)

func TestDoctorClassifiesServerFailures(t *testing.T) {
	t.Setenv("API_KEY", "cli-fixture-key")
	for _, tc := range []struct {
		name                 string
		health, capabilities int
		body                 string
		wantHealth, wantNext doctor.Status
		message              string
	}{
		{"unhealthy and old daemon", 503, 404, "", doctor.Fail, doctor.Warning, "does not expose"},
		{"unavailable", 500, 500, "", doctor.Skipped, doctor.Warning, "capabilities unavailable"},
		{"degraded without runtime", 200, 200, `{}`, doctor.Fail, doctor.Warning, "did not report its runtime"},
		{"retrying stop", 200, 200, `{"runtime":"docker","recovery":{"pending":2,"retrying":1,"oldest_age_seconds":20}}`, doctor.Fail, doctor.Warning, "pending=2 retrying=1 oldest=20s"},
		{"different runtime", 200, 200, `{"runtime":"container"}`, doctor.Fail, doctor.Fail, "daemon uses container"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, addr := cliFixture(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.URL.Path == "/v1/health" {
					w.WriteHeader(tc.health)
					_, _ = io.WriteString(w, `{"status":"degraded"}`)
					return
				}
				w.WriteHeader(tc.capabilities)
				_, _ = io.WriteString(w, tc.body)
			})
			var report doctor.Report
			appendServerChecks(t.Context(), &report, addr, t.TempDir(), "docker")
			require.Equal(t, tc.wantHealth, report.Checks[0].Status)
			if tc.capabilities == 200 {
				require.Equal(t, "server reports degraded", report.Checks[0].Message)
				require.Equal(t, doctor.Pass, report.Checks[1].Status)
			}
			for _, check := range report.Checks {
				if strings.Contains(check.Message, tc.message) {
					require.Equal(t, tc.wantNext, check.Status)
					return
				}
			}
			t.Fatalf("missing %q in %+v", tc.message, report.Checks)
		})
	}
}

func TestDoctorTextWithLocalDockerFixture(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	for _, key := range []string{"DOCKER_TLS_VERIFY", "DOCKER_CERT_PATH", "DOCKER_API_VERSION"} {
		t.Setenv(key, "")
	}
	docker, _ := cliFixture(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/_ping"):
			w.Header().Set("API-Version", "1.52")
			_, _ = io.WriteString(w, "OK")
		case strings.HasSuffix(r.URL.Path, "/info"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"ServerVersion":"fixture"}`)
		default:
			t.Errorf("unexpected Docker request: %s", r.URL)
			w.WriteHeader(http.StatusNotFound)
		}
	})
	t.Setenv("DOCKER_HOST", "tcp://"+docker.Listener.Addr().String())
	useCLI(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/v1/health" {
			_, _ = io.WriteString(w, `{"status":"healthy"}`)
			return
		}
		_, _ = io.WriteString(w, `{"runtime":"docker","security":{"pids":true,"storage":true},"availability":{"volumes":true,"volume_versions":true}}`)
	})
	var out bytes.Buffer
	args := []string{"doctor", "--data-dir", dir}
	err := Run(t.Context(), args, nil, &out, io.Discard)
	require.NoError(t, err, out.String())
	require.Contains(t, out.String(), "Docker daemon version fixture")
	require.Contains(t, out.String(), "PID limits are supported")
	require.Contains(t, out.String(), "writable storage limits are supported")
	require.Contains(t, out.String(), "volumes=true volume_quota=false volume_versions=true")
	require.ErrorIs(t, Run(t.Context(), args, nil, closedOutput{}, io.Discard), io.ErrClosedPipe)
}

func TestDoctorAndCompletionDiscoverLocalKey(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("API_KEY", "")
	t.Setenv("OPENSBX_DATA_DIR", dir)
	key, err := localauth.EnsureKey(dir)
	require.NoError(t, err)
	_, addr := cliFixture(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/v1/health" {
			_, _ = io.WriteString(w, `{"status":"healthy"}`)
			return
		}
		if r.Header.Get("Authorization") != "Bearer "+key {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/v1/capabilities":
			_, _ = io.WriteString(w, `{"runtime":"docker"}`)
		case "/v1/sandboxes":
			_, _ = io.WriteString(w, `{"sandboxes":[{"id":"sbx-123","name":"demo"}]}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	t.Setenv("ADDR", addr)
	release, err := localauth.Bind(dir, netip.MustParseAddrPort(addr))
	require.NoError(t, err)
	defer release()
	var report doctor.Report
	appendServerChecks(t.Context(), &report, addr, dir, "docker")
	require.False(t, report.Failed())
	var out bytes.Buffer
	require.NoError(t, report.WriteJSON(&out))
	require.Contains(t, out.String(), "authenticated capabilities endpoint reachable")
	require.NoError(t, Complete([]string{"inspect", "dem"}, &out))
	require.Contains(t, out.String(), "demo")
	require.NotContains(t, out.String(), key)
}

func TestDoctorCommandManagementJSONAndFailureExit(t *testing.T) {
	var out, stderr bytes.Buffer
	if err := Run(context.Background(), []string{"--json", "doctor", "--runtime", "unsupported", "--data-dir", t.TempDir(), "--addr", "invalid"}, bytes.NewReader(nil), &out, &stderr); err == nil {
		t.Fatal("unsupported runtime should fail diagnostics")
	} else {
		var exit *ExitError
		if !errors.As(err, &exit) || exit.Code != 1 {
			t.Fatalf("doctor error = %v, want exit code 1", err)
		}
	}
	if !bytes.Contains(out.Bytes(), []byte(`"checks"`)) || !bytes.Contains(out.Bytes(), []byte(`"status": "fail"`)) {
		t.Fatalf("missing JSON report: %s", out.String())
	}
}

func TestDoctorRejectsInvalidCredentialsWithoutDisclosingThem(t *testing.T) {
	const key = "secret-test-key"
	_, addr := cliFixture(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/v1/health" {
			_, _ = io.WriteString(w, `{"status":"healthy"}`)
			return
		}
		if r.URL.Path != "/v1/capabilities" || r.Header.Get("Authorization") != "Bearer "+key {
			t.Error("expected authenticated capabilities request")
		}
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, `{"message":"secret-test-key"}`)
	})
	var report doctor.Report
	t.Setenv("API_KEY", key)
	appendServerChecks(t.Context(), &report, addr, t.TempDir(), "docker")
	require.True(t, report.Failed())
	var buf bytes.Buffer
	require.NoError(t, report.WriteJSON(&buf))
	require.NotContains(t, buf.String(), key)
	require.Contains(t, buf.String(), "rejected credentials")
}

func TestDoctorReportsSelectedIsolationSeparatelyFromProfile(t *testing.T) {
	_, addr := cliFixture(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/v1/health" {
			_, _ = io.WriteString(w, `{"status":"healthy"}`)
			return
		}
		_, _ = io.WriteString(w, `{"runtime":"docker","profile":"compatible","isolation":"gvisor"}`)
	})
	var report doctor.Report
	appendServerChecks(t.Context(), &report, addr, "", "docker")
	var output bytes.Buffer
	require.NoError(t, report.WriteText(&output))
	require.Contains(t, output.String(), "profile=compatible")
	require.Contains(t, output.String(), "daemon selected isolation=gvisor")
}
