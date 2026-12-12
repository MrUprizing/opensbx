package cli

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
	"opensbx/internal/doctor"
)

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
	appendServerChecks(t.Context(), &report, addr, key, "docker")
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
