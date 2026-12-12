package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestStartupReadsOnlyCurrentChildDiagnostics(t *testing.T) {
	path := filepath.Join(t.TempDir(), "server.log")
	old := "OpenSBX ready (PID 42): 127.0.0.1:1234\n"
	current := "OpenSBX ready (PID 99): 127.0.0.1:1235\nOpenSBX ready (PID 42): [::1]:5678\nserver failed: migration error\n"
	require.NoError(t, os.WriteFile(path, []byte(old+current), 0600))
	require.Equal(t, "[::1]:5678", readyAddress(path, int64(len(old)), 42))
	require.ErrorContains(t, startupError(path, int64(len(old)), nil), "migration error")
	require.ErrorIs(t, startupError(path, int64(len(old+current)), os.ErrPermission), os.ErrPermission)
}
