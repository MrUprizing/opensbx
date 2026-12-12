//go:build darwin || linux

package cli

import (
	"bufio"
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/creack/pty"
	"github.com/stretchr/testify/require"
	"golang.org/x/term"
)

func TestTTYListAndRestorationOnHandshakeFailure(t *testing.T) {
	master, slave, err := pty.Open()
	require.NoError(t, err)
	defer master.Close()
	defer slave.Close()
	t.Setenv("NO_COLOR", "1")
	_, addr := cliFixture(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/sandboxes" {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
			return
		}
		if r.URL.Query().Get("display") != "true" {
			t.Error("expected display metadata")
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"sandboxes":[{"id":"sbx-1","name":"demo\u001b[2J","image":"sha256:123","image_ref":"node:22","status":"running"}]}`)
	})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	require.NoError(t, Run(ctx, []string{"ls", "--addr", addr}, slave, slave, io.Discard))
	text := make(chan string, 1)
	go func() {
		r := bufio.NewReader(master)
		header, _ := r.ReadString('\n')
		row, _ := r.ReadString('\n')
		text <- header + row
	}()
	select {
	case got := <-text:
		require.Contains(t, got, "EXPIRES")
		require.Contains(t, got, "node:22")
		require.NotContains(t, got, "\x1b")
		require.False(t, strings.Contains(got, "\t"))
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	fd := int(slave.Fd())
	before, err := term.GetState(fd)
	require.NoError(t, err)
	err = Run(ctx, []string{"run", "--addr", addr, "-it", "local", "--", "sh"}, slave, slave, io.Discard)
	require.Error(t, err)
	after, err := term.GetState(fd)
	require.NoError(t, err)
	require.Equal(t, before, after)
}
