package config

import (
	"os"
	"path/filepath"
)

// ExecutionPath keeps execution state private to the selected runtime.
func (c *Config) ExecutionPath(runtime string) (string, error) {
	dir := filepath.Join(c.DataDir, "runtimes", runtime)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", err
	}
	return filepath.Join(dir, "sandbox.db"), nil
}
