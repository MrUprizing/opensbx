//go:build unix

package localauth

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestEnsureKeyRejectsSharedWritableDirectory(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.Chmod(dir, 0770))
	key, err := EnsureKey(dir)
	require.ErrorContains(t, err, "chmod 700")
	require.Empty(t, key)
	require.NoFileExists(t, filepath.Join(dir, keyFile))
}
