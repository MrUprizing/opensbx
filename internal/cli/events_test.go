package cli

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestEventsReportsRequestFailuresAndAcceptsInterrupt(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	useCLI(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Accept") == "text/event-stream" {
			cancel()
			<-r.Context().Done()
			return
		}
		w.WriteHeader(http.StatusUnauthorized)
	})
	for _, args := range [][]string{{"events"}, {"events", "unknown", "--follow"}, {"warm", "metrics"}} {
		err := Run(t.Context(), args, nil, io.Discard, io.Discard)
		require.ErrorContains(t, err, "401")
	}
	require.NoError(t, Run(ctx, []string{"events", "--follow"}, nil, io.Discard, io.Discard))
}

func TestEventsSessionOutputAndFilteredFollow(t *testing.T) {
	useCLI(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/sandboxes/sbx-123/events":
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"events":[{"id":1,"type":"sandbox.renewed","expires_at":"2030-01-01T00:00:00Z"},{"id":2,"type":"snapshot.created","snapshot_id":"snap-1"}],"sessions":[{"id":1,"cpu_ns":9000}],"pending":{"kind":"stop","retry_count":2}}`)
		case "/v1/events":
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "id: 2\nevent: sandbox.created\ndata: {\"id\":2,\"type\":\"sandbox.created\",\"sandbox_id\":\"other\"}\n\n")
			fmt.Fprint(w, "id: 3\nevent: command.completed\ndata: {\"id\":3,\"type\":\"command.completed\",\"exit_code\":7,\"sandbox_id\":\"sbx-123\",\"duration_ms\":11,\"session_id\":1}\n\n")
			fmt.Fprint(w, "event: error\ndata: {}\n\n")
		default:
			serveCLIResponse(w, r)
		}
	})
	run := func(args ...string) (string, error) {
		var out bytes.Buffer
		err := Run(t.Context(), args, strings.NewReader(""), &out, io.Discard)
		return out.String(), err
	}
	text, err := run("events", "demo")
	require.NoError(t, err)
	for _, want := range []string{"expires 2030", "snap-1", "pending: stop", "2 retries"} {
		require.Contains(t, text, want)
	}
	text, err = run("sandbox", "events", "demo", "--json")
	require.NoError(t, err)
	require.Contains(t, text, "cpu_ns")
	text, err = run("events", "demo", "-f")
	require.ErrorContains(t, err, "expired")
	require.Contains(t, text, "exit 7")
	require.Contains(t, text, "11ms")
	require.NotContains(t, text, "other")
	text, err = run("sandbox", "events", "demo", "--follow", "--json")
	require.ErrorContains(t, err, "expired")
	require.Equal(t, 1, strings.Count(text, "\n"))
	require.Contains(t, text, `"session_id":1`)
}
