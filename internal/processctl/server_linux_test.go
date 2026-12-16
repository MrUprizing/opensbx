package processctl

import (
	"os"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRelativeControlDirectoryRequiresWorkingDirectory(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	require.NoError(t, os.Remove(dir))

	lock, err := Acquire("data")
	require.ErrorIs(t, err, os.ErrNotExist)
	require.Nil(t, lock)
	pid, running, err := Running("data")
	require.ErrorIs(t, err, os.ErrNotExist)
	require.Zero(t, pid)
	require.False(t, running)
}
