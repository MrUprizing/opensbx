//go:build !linux

package firecracker

import (
	"os"
	"testing"

	"github.com/stretchr/testify/require"

	"opensbx/internal/sandbox"
)

func TestUnsupportedPlatformDoesNotOpenRuntime(t *testing.T) {
	dir := t.TempDir()
	backend, err := New(t.Context(), nil, dir)
	require.ErrorIs(t, err, sandbox.ErrUnsupported)
	require.Nil(t, backend)
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Empty(t, entries)
}
