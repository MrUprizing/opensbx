package client

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"opensbx/models"
)

func TestFollowEventsReplaysPartialFrame(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test" || r.Header.Get("Accept") != "text/event-stream" {
			w.WriteHeader(401)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		switch r.Header.Get("Last-Event-ID") {
		case "":
			fmt.Fprint(w, ": connected\n\nid: 6\nevent: sandbox.created\ndata: {\"id\":6,\"type\":\"sandbox.created\"}\n\nid: 7\n\nid: 8\ndata: {")
		case "7":
			fmt.Fprint(w, "id: 8\nevent: sandbox.deleted\ndata: {\"id\":8,\"type\":\"sandbox.deleted\"}\n\n")
		default:
			w.WriteHeader(410)
		}
	}))
	defer s.Close()
	c, err := New(s.Listener.Addr().String(), "test")
	require.NoError(t, err)
	defer c.Close()
	done := errors.New("done")
	var ids []int64
	err = c.FollowEvents(t.Context(), func(e models.SandboxEvent) error {
		ids = append(ids, e.ID)
		if len(ids) == 2 {
			return done
		}
		return nil
	})
	require.ErrorIs(t, err, done)
	require.Equal(t, []int64{6, 8}, ids)
	for _, frame := range []string{"id: 8", "id: 6\nevent: bogus\ndata: {}", "event: error\ndata: {}"} {
		cursor := int64(5)
		require.Error(t, readEventStream(strings.NewReader(frame+"\n\n"), &cursor, nil))
		require.EqualValues(t, 5, cursor)
	}
}
