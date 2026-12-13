package config

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestExecutionPathSeparatesRuntimeDatabases(t *testing.T) {
	dataDir := t.TempDir()
	cfg := &Config{DataDir: dataDir}
	for _, name := range []string{"docker", "container", "firecracker"} {
		db, err := cfg.ExecutionPath(name)
		path := filepath.Join(dataDir, "runtimes", name)
		if err != nil || db != filepath.Join(path, "sandbox.db") {
			t.Fatalf("ExecutionPath(%q) = %q, %v", name, db, err)
		}
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		// Windows synthesizes mode permissions instead of preserving Unix ACLs;
		// the per-runtime path and existence contract still applies there.
		if runtime.GOOS != "windows" && info.Mode().Perm()&0077 != 0 {
			t.Errorf("runtime state directory %q mode=%#o exposes owner data", path, info.Mode().Perm())
		}
	}
}

func TestExecutionPathDetectsLegacyDatabaseWithoutMovingIt(t *testing.T) {
	work := t.TempDir()
	previous, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(work); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(previous) })
	legacy := filepath.Join(work, "sandbox.db")
	if err := os.WriteFile(legacy, []byte("legacy-db-fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	got, err := (&Config{DataDir: filepath.Join(work, "new-data")}).ExecutionPath("docker")
	if err == nil || !strings.Contains(err.Error(), "explicitly use -runtime docker -legacy-db") {
		t.Fatalf("legacy detection result path=%q err=%v", got, err)
	}
	if got, err := os.ReadFile(legacy); err != nil || string(got) != "legacy-db-fixture" {
		t.Fatalf("legacy file moved or changed: contents=%q err=%v", got, err)
	}
}

func TestExecutionPathRequiresExistingRuntimeMatchedRegularLegacyFile(t *testing.T) {
	work := t.TempDir()
	dockerDB := filepath.Join(work, "sandbox.db")
	if err := os.WriteFile(dockerDB, []byte("legacy"), 0600); err != nil {
		t.Fatal(err)
	}
	path, err := (&Config{LegacyDB: dockerDB}).ExecutionPath("docker")
	if err != nil || path != dockerDB {
		t.Fatalf("explicit legacy path=%q err=%v", path, err)
	}
	if _, err := (&Config{LegacyDB: dockerDB}).ExecutionPath("container"); err == nil {
		t.Fatal("Docker database accepted for container runtime")
	}
	if cfg, err := Parse([]string{"--runtime", "firecracker", "--legacy-db", dockerDB}); cfg != nil || err == nil || !strings.Contains(err.Error(), "--legacy-db") {
		t.Fatalf("Firecracker legacy options: %+v, %v", cfg, err)
	}
	if path, err := (&Config{LegacyDB: dockerDB}).ExecutionPath("firecracker"); path != "" || err == nil {
		t.Fatalf("Firecracker accepted Docker database: %q, %v", path, err)
	}
	if _, err := (&Config{LegacyDB: filepath.Join(work, "missing", "sandbox.db")}).ExecutionPath("docker"); !os.IsNotExist(err) {
		t.Fatal("missing legacy database accepted")
	}
	dir := filepath.Join(work, "sandbox-container.db")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := (&Config{LegacyDB: dir}).ExecutionPath("container"); err == nil {
		t.Fatal("directory accepted as legacy database file")
	}
}

func TestExecutionPathFailsClosedWhenStorageIsUnavailable(t *testing.T) {
	t.Chdir(t.TempDir())
	cfg := Config{DataDir: "state"}
	if err := os.WriteFile(cfg.DataDir, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if path, err := cfg.ExecutionPath("docker"); path != "" || err == nil {
		t.Fatalf("accepted a file as data directory: %q, %v", path, err)
	}
	if err := os.WriteFile("sandbox-container.db", nil, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := cfg.ExecutionPath("docker"); err == nil || !strings.Contains(err.Error(), "-runtime container -legacy-db") {
		t.Fatalf("expected recovery instructions for original Apple runtime: %v", err)
	}
	if runtime.GOOS != "windows" {
		if err := os.Symlink("sandbox.db", "sandbox.db"); err != nil {
			t.Fatal(err)
		}
		if _, err := cfg.ExecutionPath("docker"); err == nil || !strings.Contains(err.Error(), "sandbox.db") {
			t.Fatalf("expected failure inspecting legacy database: %v", err)
		}
	}
}
