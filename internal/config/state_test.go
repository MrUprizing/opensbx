package config

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"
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

func TestExecutionPathIgnoresWorkingDirectoryDatabases(t *testing.T) {
	t.Chdir(t.TempDir())
	files := []string{"sandbox.db", "sandbox-container.db"}
	for _, file := range files {
		require.NoError(t, os.WriteFile(file, []byte("untouched"), 0600))
	}
	cfg := Config{DataDir: t.TempDir()}
	for _, name := range []string{"docker", "container", "firecracker"} {
		path, err := cfg.ExecutionPath(name)
		require.NoError(t, err)
		require.Equal(t, filepath.Join(cfg.DataDir, "runtimes", name, "sandbox.db"), path)
	}
	for _, file := range files {
		data, err := os.ReadFile(file)
		require.NoError(t, err)
		require.Equal(t, "untouched", string(data))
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
}
