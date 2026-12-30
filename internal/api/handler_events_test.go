package api

import (
	"context"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
	"opensbx/internal/sandbox"
)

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
