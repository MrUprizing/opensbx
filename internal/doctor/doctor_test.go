package doctor

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestLocalIsReadOnlyAndReportsMissingState(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "not-created")
	report := Local(context.Background(), Options{Runtime: "invalid", DataDir: dir, Version: "test"})
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("Local created data directory: stat err=%v", err)
	}
	if !report.Failed() {
		t.Fatal("unsupported runtime should fail")
	}
	foundDir, foundCatalog := false, false
	for _, check := range report.Checks {
		if check.Name == "data-dir" && check.Status == Warning {
			foundDir = true
		}
		if check.Name == "catalog" && check.Status == Warning {
			foundCatalog = true
		}
	}
	if !foundDir || !foundCatalog {
		t.Fatalf("missing offline diagnostics: %+v", report.Checks)
	}
}

func TestLegacyDatabaseAndStableJSON(t *testing.T) {
	work := t.TempDir()
	legacy := filepath.Join(work, "sandbox.db")
	if err := os.WriteFile(legacy, []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	oldDir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(work); err != nil {
		t.Fatal(err)
	}
	defer os.Chdir(oldDir)

	report := Local(context.Background(), Options{Runtime: "invalid", DataDir: filepath.Join(work, "missing")})
	var legacyCheck *Check
	for i := range report.Checks {
		if report.Checks[i].Name == "legacy-db" {
			legacyCheck = &report.Checks[i]
		}
	}
	if legacyCheck == nil || legacyCheck.Status != Warning {
		t.Fatalf("legacy database diagnostic = %+v", legacyCheck)
	}
	var first, second bytes.Buffer
	if err := report.WriteJSON(&first); err != nil {
		t.Fatal(err)
	}
	if err := report.WriteJSON(&second); err != nil {
		t.Fatal(err)
	}
	if first.String() != second.String() || !json.Valid(first.Bytes()) || !strings.Contains(first.String(), `"status": "warning"`) {
		t.Fatalf("unstable/unexpected JSON: %s", first.String())
	}
}

func TestFailedOnlyForFailStatus(t *testing.T) {
	r := Report{Checks: []Check{{Name: "offline", Status: Skipped}, {Name: "weak", Status: Warning}}}
	if r.Failed() {
		t.Fatal("skipped/warning checks should not count as failures")
	}
	r.Add("broken", Fail, "unavailable", "fix")
	if !r.Failed() {
		t.Fatal("fail check was ignored")
	}
}

func TestRunscRegistrationDoesNotImplySelection(t *testing.T) {
	for _, tc := range []struct {
		registered, isDefault bool
		status                Status
		message               string
	}{
		{false, false, Skipped, "not registered"},
		{true, false, Pass, "not Docker's default"},
		{true, true, Pass, "is Docker's default"},
		{false, true, Fail, "does not list"},
	} {
		var r Report
		runscCheck(&r, tc.registered, tc.isDefault)
		if len(r.Checks) != 1 || r.Checks[0].Status != tc.status || !strings.Contains(r.Checks[0].Message, tc.message) {
			t.Fatalf("runscCheck(%v, %v): %+v", tc.registered, tc.isDefault, r.Checks)
		}
	}
}

func TestExplicitLegacyDatabaseMustMatchRuntime(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sandbox-container.db")
	if err := os.WriteFile(path, []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	var report Report
	legacyCheck(&report, "docker", path)
	for _, check := range report.Checks {
		if check.Name == "legacy-db" {
			if check.Status != Fail {
				t.Fatalf("legacy diagnostic = %+v", check)
			}
			return
		}
	}
	t.Fatal("legacy database check missing")
}

func TestCatalogProbeUsesImagesStoreCatalogPath(t *testing.T) {
	dataDir := t.TempDir()
	catalog := filepath.Join(dataDir, "images", "catalog.json")
	if err := os.MkdirAll(filepath.Dir(catalog), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(catalog, []byte(`{"references":{}}`), 0600); err != nil {
		t.Fatal(err)
	}
	report := Local(context.Background(), Options{Runtime: "invalid", DataDir: dataDir})
	for _, check := range report.Checks {
		if check.Name == "catalog" {
			if check.Status != Pass {
				t.Fatalf("catalog check = %+v", check)
			}
			return
		}
	}
	t.Fatal("catalog check missing")
}

func TestHumanReportEscapesUntrustedControlCharacters(t *testing.T) {
	report := Report{Checks: []Check{{
		Name: "runtime", Status: Warning, Message: "bad\x1b[31m\ninjected", Fix: "fix\tme",
	}}}
	var output strings.Builder
	if err := report.WriteText(&output); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(output.String(), "\x1b") || strings.Contains(output.String(), "\ninjected") || strings.Contains(output.String(), "\t") {
		t.Fatalf("human report contains raw control characters: %q", output.String())
	}
	if !strings.Contains(output.String(), `\x1b`) || !strings.Contains(output.String(), `\n`) {
		t.Fatalf("escaped controls not visible: %q", output.String())
	}
}

func TestProbeEnvironmentExcludesSecrets(t *testing.T) {
	t.Setenv("API_KEY", "must-not-leak")
	t.Setenv("DOCKER_HOST", "tcp://example.invalid:2375")
	env := strings.Join(probeEnvironment(), "\n")
	if strings.Contains(env, "API_KEY") || strings.Contains(env, "must-not-leak") || strings.Contains(env, "DOCKER_HOST") {
		t.Fatalf("probe environment includes a secret or runtime endpoint: %q", env)
	}
}

func TestDockerEndpointValidationRejectsRemoteContexts(t *testing.T) {
	for _, endpoint := range []string{"tcp://docker.example:2375", "https://203.0.113.2:2376", "tcp://127.0.0.1:2375/path"} {
		if err := validateLocalDockerEndpoint(endpoint); err == nil {
			t.Errorf("accepted non-local Docker endpoint %q", endpoint)
		}
	}
	socket := "unix:///var/run/docker.sock"
	if runtime.GOOS == "windows" {
		socket = "npipe:////./pipe/docker_engine"
	}
	for _, endpoint := range []string{socket, "tcp://127.0.0.1:2375", "tcp://localhost:2375"} {
		if err := validateLocalDockerEndpoint(endpoint); err != nil {
			t.Errorf("rejected local Docker endpoint %q: %v", endpoint, err)
		}
	}
}
