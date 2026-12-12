package cli

import (
	"io"
	"strings"
	"testing"

	"opensbx/internal/config"

	"github.com/stretchr/testify/require"
)

func TestIsolationReachesForegroundAndBackgroundDaemon(t *testing.T) {
	for _, args := range [][]string{{"--isolation", "gvisor"}, {"start", "--runtime", "docker", "--isolation=gvisor"}} {
		var got *config.Config
		hook := func(args []string, _ io.Writer) error {
			var err error
			got, err = config.Parse(args)
			return err
		}
		err := Execute(t.Context(), args, strings.NewReader(""), io.Discard, io.Discard, ServerHooks{Foreground: hook, Start: hook})
		require.NoError(t, err)
		require.NotNil(t, got)
		require.Equal(t, "gvisor", got.Isolation)
		require.Equal(t, "docker", got.Runtime)
	}
}
