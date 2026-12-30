package api

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"opensbx/internal/sandbox"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type liveApp struct {
	sandbox.Application
	wake chan struct{}
}

// A disconnected client can fail on any frame, even an idle heartbeat.
type eventWriter struct {
	*httptest.ResponseRecorder
	failOn string
}

func (w eventWriter) WriteString(s string) (int, error) { return w.Write([]byte(s)) }

func (w eventWriter) Write(p []byte) (int, error) {
	if strings.HasPrefix(string(p), w.failOn) {
		return 0, io.ErrClosedPipe
	}
	return w.ResponseRecorder.Write(p)
}

func TestEventStreamStopsOnDisconnectOrShutdown(t *testing.T) {
	for _, stop := range []string{": connected", "id: 3", "id: 4", ": heartbeat", "cancel", "shutdown"} {
		t.Run(stop, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := New(liveApp{wake: make(chan struct{})})
				router := gin.New()
				h.RegisterRoutes(router.Group("/v1"))
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/v1/events", nil)
				req.Header.Set("Accept", "text/event-stream")
				if stop == "id: 4" {
					req.Header.Set("Last-Event-ID", "3")
				}
				w := eventWriter{httptest.NewRecorder(), stop}
				done := make(chan struct{})
				go func() { defer close(done); router.ServeHTTP(w, req) }()
				synctest.Wait()
				switch stop {
				case "cancel":
					cancel()
				case "shutdown":
					h.ShutdownTerminals(t.Context())
				case ": heartbeat":
					time.Sleep(16 * time.Second)
				}
				synctest.Wait()
				select {
				case <-done:
				default:
					t.Fatal("stream did not close")
				}
				require.NotContains(t, w.Body.String(), stop)
				require.NotContains(t, w.Body.String(), "event: error")
			})
		})
	}
}

func TestMissingDiagnosticsReportsUnsupported(t *testing.T) {
	r := testRoutes(metadataApp{})
	for _, path := range []string{"/events", "/sandboxes/public/events"} {
		requireAPIError(t, r.request("GET", path, ""), 400, "BAD_REQUEST")
	}
}

func (a liveApp) RuntimeEvents(_ context.Context, after *int64) (sandbox.EventBatch, error) {
	if after == nil {
		return sandbox.EventBatch{Changed: a.wake, Events: []sandbox.Event{{ID: 3, Type: "expiring", Obsolete: true}}}, nil
	}
	if *after == 3 {
		return sandbox.EventBatch{More: true, Events: []sandbox.Event{{ID: 4, Type: "command.completed", ExitCode: new(7), SessionID: 2}}}, nil
	}
	return sandbox.EventBatch{}, sandbox.ErrEventCursor
}

func TestFollowAdvancesPastOldWarningsAndSignalsReplayGap(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		app := liveApp{wake: make(chan struct{})}
		router := testRoutes(app)
		req := httptest.NewRequest("GET", "/v1/events", nil)
		req.Header.Set("Accept", "text/event-stream")
		w := httptest.NewRecorder()
		go router.ServeHTTP(w, req)
		synctest.Wait()
		time.Sleep(16 * time.Second)
		close(app.wake)
		synctest.Wait()
		require.Equal(t, "text/event-stream", w.Header().Get("Content-Type"))
		require.Contains(t, w.Body.String(), "id: 3\n\n: heartbeat\n\nid: 4\nevent: command.completed")
		require.Contains(t, w.Body.String(), `"session_id":2`)
		require.Contains(t, w.Body.String(), `"exit_code":7`)
		require.Contains(t, w.Body.String(), "event: error\ndata: {\"code\":\"EVENT_HISTORY_EXPIRED\"}")
		require.NotContains(t, w.Body.String(), "expiring")
	})
}

type eventApp struct{ sandbox.Application }

func (eventApp) RuntimeEvents(_ context.Context, after *int64) (sandbox.EventBatch, error) {
	if after != nil {
		return sandbox.EventBatch{}, sandbox.ErrEventCursor
	}
	return sandbox.EventBatch{Events: []sandbox.Event{{ID: 7, Type: "snapshot", SnapshotID: "capture"}}}, nil
}

func TestRuntimeEventSnapshotAndCursorErrors(t *testing.T) {
	r := testRoutes(eventApp{})
	w := r.request("GET", "/events", "")
	require.Equal(t, 200, w.Code)
	require.Contains(t, w.Body.String(), `"type":"snapshot.created"`)
	for _, value := range []string{"-1", "invalid", "5"} {
		req := httptest.NewRequest("GET", "/v1/events", nil)
		req.Header.Set("Last-Event-ID", value)
		req.Header.Set("Accept", "text/event-stream")
		w = httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if value == "5" {
			requireAPIError(t, w, 410, "EVENT_HISTORY_EXPIRED")
		} else {
			requireAPIError(t, w, 400, "BAD_REQUEST")
		}
	}
}
