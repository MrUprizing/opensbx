package main

import (
	"os"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestMissingJailRequiresProofOfCleanup(t *testing.T) {
	dir := t.TempDir()
	uid, cg, ns := dir+"/uid", dir+"/cg", dir+"/net"
	check := func() error { return confirmAbsent("owned", uid, cg, ns) }
	require.NoError(t, check())
	for _, path := range []string{cg, ns} {
		require.NoError(t, os.Mkdir(path, 0700))
		require.Error(t, check())
		require.DirExists(t, path)
		require.NoError(t, os.Remove(path))
	}
	require.NoError(t, os.Symlink("owned", uid))
	require.Error(t, check())
	require.NoError(t, os.Remove(uid))
	require.NoError(t, os.Symlink("another-jail", uid))
	require.NoError(t, check())
	target, err := os.Readlink(uid)
	require.NoError(t, err)
	require.Equal(t, "another-jail", target)
}
