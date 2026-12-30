package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestValidateAddrRequiresLoopbackIPAndValidPort(t *testing.T) {
	for _, tc := range []struct {
		addr  string
		valid bool
	}{
		{"127.0.0.1:8080", true}, {"[::1]:0", true}, {"localhost:8080", false},
		{"0.0.0.0:8080", false}, {"192.168.1.2:8080", false}, {"127.0.0.1:65536", false},
		{"127.0.0.1", false},
	} {
		t.Run(tc.addr, func(t *testing.T) {
			cfg := Defaults()
			cfg.Addr = tc.addr
			err := cfg.Validate()
			if (err == nil) != tc.valid {
				t.Fatalf("Validate(%q) error = %v, want valid=%v", tc.addr, err, tc.valid)
			}
		})
	}
}

func TestDefaultDataDirUsesExplicitLocalOverride(t *testing.T) {
	custom := filepath.Join(t.TempDir(), "user-owned-state")
	t.Setenv("OPENSBX_DATA_DIR", custom)
	require.Equal(t, custom, Defaults().DataDir)
}

func TestDefaultDataDirRequiresHomeOrOverride(t *testing.T) {
	t.Setenv("HOME", "")
	t.Setenv("USERPROFILE", "")
	t.Setenv("OPENSBX_DATA_DIR", "")
	if _, err := os.UserHomeDir(); err == nil {
		t.Skip("platform provides a home directory without environment variables")
	}
	require.Panics(t, func() { DefaultDataDir() })
}

func TestDefaultsUseLoopbackAndNormalizeLogFile(t *testing.T) {
	for _, key := range []string{"ADDR", "API_KEY", "OPENSBX_DATA_DIR"} {
		t.Setenv(key, "")
	}
	home, err := os.UserHomeDir()
	require.NoError(t, err)
	for _, tc := range []struct{ in, want string }{{"", "opensbx.log"}, {"   ", "opensbx.log"}, {" logs/server.log ", "logs/server.log"}} {
		t.Setenv("LOG_FILE", tc.in)
		cfg := Defaults()
		require.NoError(t, cfg.Validate())
		require.Equal(t, Config{
			SnapshotBudgetMiB: 10240,
			Addr:              "127.0.0.1:18089", LogFile: tc.want, DataDir: filepath.Join(home, ".local", "share", "opensbx"),
			Isolation: "default", MinimumProfile: "compatible",
		}, *cfg)
	}
}

func TestValidateIsolation(t *testing.T) {
	t.Setenv("ADDR", DefaultAddr)
	cfg := Defaults()
	cfg.Isolation = "gvisor"
	require.NoError(t, cfg.Validate())
	require.Equal(t, "docker", cfg.Runtime)
	for _, tc := range []struct{ runtime, isolation string }{
		{"", "runsc"}, {"", ""}, {"container", "gvisor"}, {"firecracker", "gvisor"},
	} {
		cfg := Defaults()
		cfg.Runtime, cfg.Isolation = tc.runtime, tc.isolation
		require.ErrorContains(t, cfg.Validate(), "--isolation")
	}
	cfg.MinimumProfile = "unknown"
	require.ErrorContains(t, cfg.Validate(), "compatible or restricted")
}
