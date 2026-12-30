package config

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

const DefaultAddr = "127.0.0.1:18089"

type Config struct {
	SnapshotBudgetMiB int64
	Prewarm           bool
	MinimumProfile    string
	Isolation         string
	Runtime           string
	Addr              string
	APIKey            string
	LogFile           string
	DataDir           string
}

func DefaultDataDir() string {
	if v := os.Getenv("OPENSBX_DATA_DIR"); v != "" {
		return v
	}
	home, err := os.UserHomeDir()
	if err != nil {
		panic(err)
	}
	return filepath.Join(home, ".local", "share", "opensbx")
}

func Defaults() *Config {
	return &Config{
		SnapshotBudgetMiB: 10 << 10,
		Addr:              envOrDefault("ADDR", DefaultAddr),
		APIKey:            os.Getenv("API_KEY"),
		LogFile:           envOrDefault("LOG_FILE", "opensbx.log"),
		DataDir:           DefaultDataDir(),
		Isolation:         "default",
		MinimumProfile:    "compatible",
	}
}

// Validate checks the parsed server options and normalizes the log path and runtime.
func (c *Config) Validate() error {
	if err := ValidateAddr(c.Addr); err != nil {
		return err
	}
	if c.MinimumProfile != "compatible" && c.MinimumProfile != "restricted" {
		return fmt.Errorf("--minimum-profile must be compatible or restricted")
	}
	switch c.Isolation {
	case "default":
	case "gvisor":
		if c.Runtime != "" && c.Runtime != "docker" {
			return fmt.Errorf("--isolation gvisor requires --runtime docker")
		}
		// Docker is the only possible choice, including on interactive macOS.
		c.Runtime = "docker"
	default:
		return fmt.Errorf("--isolation must be default or gvisor")
	}
	c.LogFile = normalizeLogFile(c.LogFile)
	return nil
}

func ValidateAddr(addr string) error {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("listen address must be a loopback IP and port: %w", err)
	}
	ip := net.ParseIP(host)
	n, err := strconv.Atoi(port)
	if ip == nil || (host != "127.0.0.1" && host != "::1") || err != nil || n < 0 || n > 65535 {
		return fmt.Errorf("listen address %q must use 127.0.0.1 or ::1 and port 0..65535 for localhost routing", addr)
	}
	return nil
}

func envOrDefault(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func normalizeLogFile(raw string) string {
	if v := strings.TrimSpace(raw); v != "" {
		return v
	}
	return "opensbx.log"
}
