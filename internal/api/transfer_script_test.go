//go:build !windows

package api

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestGuestPushRequiresNewDestination(t *testing.T) {
	parent := t.TempDir()
	file, dir, link := filepath.Join(parent, "file"), filepath.Join(parent, "dir"), filepath.Join(parent, "link")
	require.NoError(t, os.WriteFile(file, []byte("original"), 0600))
	require.NoError(t, os.Mkdir(dir, 0700))
	require.NoError(t, os.Symlink("absent", link))
	for _, dest := range []string{file, dir, link} {
		cmd := exec.CommandContext(t.Context(), "/bin/sh", "-c", putScript, "push", dest, "0", "0644")
		require.Error(t, cmd.Run(), dest)
	}
	data, err := os.ReadFile(file)
	require.NoError(t, err)
	require.Equal(t, "original", string(data))
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Empty(t, entries)
	target, err := os.Readlink(link)
	require.NoError(t, err)
	require.Equal(t, "absent", target)
}

func TestConcurrentGuestPushPublishesOnce(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("uses Linux guest utilities")
	}
	for _, mode := range []string{"0644", "tar"} {
		t.Run(mode, func(t *testing.T) {
			dest := filepath.Join(t.TempDir(), "new path")
			data := transferArchive(t)
			results := make(chan error, 2)
			for range 2 {
				cmd := exec.CommandContext(t.Context(), "/bin/sh", "-c", putScript, "push", dest, strconv.Itoa(len(data)), mode)
				cmd.Stdin = bytes.NewReader(data)
				go func() { results <- cmd.Run() }()
			}
			first, second := <-results, <-results
			require.NotEqual(t, first == nil, second == nil, "push errors: %v, %v", first, second)
			if mode == "tar" {
				entries, err := os.ReadDir(dest)
				require.NoError(t, err)
				require.Len(t, entries, 1)
				require.Equal(t, "data", entries[0].Name())
			} else {
				got, err := os.ReadFile(dest)
				require.NoError(t, err)
				require.Equal(t, data, got)
			}
		})
	}
}
