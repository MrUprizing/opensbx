package localauth

import (
	"net/netip"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestKeyPersistenceAndRotation(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, keyFile)
	_, err := ReadKey(dir)
	require.ErrorIs(t, err, os.ErrNotExist)
	require.NoFileExists(t, path)
	key, err := EnsureKey(dir)
	require.NoError(t, err)
	require.Len(t, key, 64)
	info, err := os.Stat(path)
	require.NoError(t, err)
	if runtime.GOOS != "windows" {
		require.Equal(t, os.FileMode(0600), info.Mode().Perm())
	}
	reused, err := EnsureKey(dir)
	require.NoError(t, err)
	require.Equal(t, key, reused)
	require.NoError(t, os.Remove(path))
	rotated, err := EnsureKey(dir)
	require.NoError(t, err)
	require.NotEqual(t, key, rotated)
}

func TestInvalidKeyFailsClosedWithoutReplacement(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, keyFile)
	for _, data := range []string{"", "partial\n", strings.Repeat("x", 64) + "\n", strings.Repeat("a", 64) + "\nextra"} {
		require.NoError(t, os.WriteFile(path, []byte(data), 0600))
		_, err := EnsureKey(dir)
		require.Error(t, err)
		contents, err := os.ReadFile(path)
		require.NoError(t, err)
		require.Equal(t, data, string(contents))
	}
	if runtime.GOOS != "windows" {
		require.NoError(t, os.Remove(path))
		_, err := EnsureKey(dir)
		require.NoError(t, err)
		require.NoError(t, os.Chmod(path, 0644))
		_, err = EnsureKey(dir)
		require.ErrorContains(t, err, "chmod 600")
		require.NoError(t, os.Chmod(path, 0600))
		require.NoError(t, os.Rename(path, path+".other"))
		require.NoError(t, os.Symlink(path+".other", path))
		_, err = EnsureKey(dir)
		require.Error(t, err)
	}
}

func TestInactiveEndpointProbeIsReadOnly(t *testing.T) {
	dir := t.TempDir()
	addr := netip.MustParseAddrPort("[::1]:18089")
	active, err := Active(dir, addr)
	require.NoError(t, err)
	require.False(t, active)
	files, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Empty(t, files)
	// Leftover file after a crash is not a live listener.
	require.NoError(t, publishPrivate(dir, endpointPath(dir, addr), ""))
	active, err = Active(dir, addr)
	require.NoError(t, err)
	require.False(t, active)
	release, err := Bind(dir, addr)
	require.NoError(t, err)
	defer release()
	active, err = Active(dir, addr)
	require.NoError(t, err)
	require.True(t, active)
}
