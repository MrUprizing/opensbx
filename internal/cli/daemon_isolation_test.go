package cli

import (
	"io"
	"strings"
	"testing"

	"opensbx/internal/config"

	"github.com/stretchr/testify/require"
)

func TestIsolationReachesForegroundAndBackgroundDaemon(t *testing.T) {
	for _, tc := range []struct {
		args               []string
		runtime, isolation string
	}{
		{[]string{"--isolation", "gvisor"}, "docker", "gvisor"},
		{[]string{"start", "--runtime", "docker", "--isolation=gvisor"}, "docker", "gvisor"},
		{[]string{"--runtime", "firecracker"}, "firecracker", "default"},
		{[]string{"start", "--runtime=firecracker"}, "firecracker", "default"},
	} {
		var got *config.Config
		hook := func(args []string, _ io.Writer) error {
			var err error
			got, err = config.Parse(args)
			return err
		}
		err := Execute(t.Context(), tc.args, strings.NewReader(""), io.Discard, io.Discard, ServerHooks{Foreground: hook, Start: hook})
		require.NoError(t, err)
		require.NotNil(t, got)
		require.Equal(t, tc.isolation, got.Isolation)
		require.Equal(t, tc.runtime, got.Runtime)
	}
}

func TestFirecrackerRuntimeFlag(t *testing.T) {
	for _, prefix := range [][]string{nil, {"start"}, {"stop"}, {"doctor"}} {
		var out strings.Builder
		require.NoError(t, Run(t.Context(), append(prefix, "--help"), strings.NewReader(""), &out, io.Discard))
		require.Contains(t, out.String(), "firecracker")
		out.Reset()
		require.NoError(t, Complete(append(prefix, "--runtime", "fire"), &out))
		require.Contains(t, out.String(), "firecracker\n")
	}
}
