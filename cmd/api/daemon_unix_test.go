//go:build darwin || linux

package main

import (
	"context"
	"io"
	"os"
	"os/exec"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func TestBackgroundStartWithExhaustedDescriptors(t *testing.T) {
	// A descriptor limit is process-wide. Only lower it in a disposable child.
	if os.Getenv("OPENSBX_TEST_NOFILE") != "1" {
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestBackgroundStartWithExhaustedDescriptors$")
		cmd.Env = append(os.Environ(), "OPENSBX_TEST_NOFILE=1")
		if dir := flagValue("test.gocoverdir"); dir != "" {
			cmd.Args = append(cmd.Args, "-test.gocoverdir="+dir)
		}
		output, err := cmd.CombinedOutput()
		require.NoError(t, err, "%s", output)
		return
	}
	cfg := isolatedConfig(t)
	cmd := exec.Command(os.Args[0], "-test.run=^$")
	var original unix.Rlimit
	require.NoError(t, unix.Getrlimit(unix.RLIMIT_NOFILE, &original))
	limited := original
	limited.Cur = 3
	require.NoError(t, unix.Setrlimit(unix.RLIMIT_NOFILE, &limited))
	err := startBackground(t.Context(), cmd, cfg, io.Discard, time.Second)
	require.NoError(t, unix.Setrlimit(unix.RLIMIT_NOFILE, &original))
	require.ErrorIs(t, err, unix.EMFILE)
	require.ErrorContains(t, err, "prepare background process")
	require.Nil(t, cmd.Process)
	require.NoFileExists(t, cfg.LogFile)
}
