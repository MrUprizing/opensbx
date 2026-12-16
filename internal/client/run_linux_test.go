package client

import (
	"io"
	"net/http"
	"os"
	"testing"

	"github.com/stretchr/testify/require"
	"opensbx/models"
)

func TestInteractiveTerminalRejectsUnpollableInputBeforeDial(t *testing.T) {
	// Linux epoll cannot monitor a regular file. The CLI wraps redirected
	// stdin, but a direct client must report the error before opening a session.
	in, err := os.CreateTemp(t.TempDir(), "input")
	require.NoError(t, err)
	defer in.Close()
	c := servingClient(t, func(http.ResponseWriter, *http.Request) {
		t.Error("terminal opened before input was ready")
	})
	_, err = c.Terminal(t.Context(), "", models.TerminalRequest{Interactive: true}, in, io.Discard, io.Discard, nil)
	require.ErrorContains(t, err, "epoll")
}
