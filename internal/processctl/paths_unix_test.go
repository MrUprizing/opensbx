//go:build darwin || linux

package processctl

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRunningPreservesPIDWhenLockCannotBeInspected(t *testing.T) {
	dir := t.TempDir()
	lock := filepath.Join(dir, lockFileName)
	require.NoError(t, os.Symlink(lock, lock))
	record := filepath.Join(dir, pidFileName)
	require.NoError(t, os.WriteFile(record, []byte("123\n"), 0600))
	_, _, err := Running(dir)
	require.ErrorContains(t, err, "check server process")
	require.FileExists(t, record)
}
