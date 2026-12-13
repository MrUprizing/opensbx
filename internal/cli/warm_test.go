package cli

import (
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"opensbx/internal/config"

	"github.com/stretchr/testify/require"
)

func TestPrewarmReachesBackgroundAndForeground(t *testing.T) {
	for _, args := range [][]string{{"start", "--prewarm"}, {"--prewarm"}} {
		var parsed *config.Config
		hook := func(args []string, _ io.Writer) error {
			var err error
			parsed, err = config.Parse(args)
			return err
		}
		require.NoError(t, Execute(t.Context(), args, strings.NewReader(""), io.Discard, io.Discard, ServerHooks{Start: hook, Foreground: hook}))
		require.True(t, parsed.Prewarm)
	}
}

func TestWarmInvalidRemovalAndCountDoNotMutate(t *testing.T) {
	var requests atomic.Int32
	_, addr := cliFixture(t, func(w http.ResponseWriter, r *http.Request) { requests.Add(1) })
	for _, args := range [][]string{{"rm"}, {"rm", ""}, {"rm", "node:22", "--all"}, {"node:22", "--count", "0"}, {"node:22", "--count", "9"}, {"history", "clear", "node:22"}} {
		err := Run(t.Context(), append([]string{"--addr", addr, "warm"}, args...), strings.NewReader(""), io.Discard, io.Discard)
		require.Error(t, err, "%v", args)
	}
	require.Zero(t, requests.Load())
}
