package client

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"opensbx/models"
)

func TestFollowEventsRetryBoundaries(t *testing.T) {
	for _, tc := range []struct {
		mode, want string
		attempts   int
	}{
		{"unauthorized", "401", 1},
		{"wrong media", "expected an event stream", 1},
		{"eof", "disconnected", 6},
		{"offline after frame", "offline", 6},
		{"cancel during read", "context canceled", 1},
		{"cancel during backoff", "context canceled", 1},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				c, err := New("127.0.0.1:9999", "test")
				require.NoError(t, err)
				defer c.Close()
				attempts := 0
				c.streamHTTP.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
					attempts++
					status, media, body := http.StatusOK, "text/event-stream", ""
					switch tc.mode {
					case "unauthorized":
						status = http.StatusUnauthorized
					case "wrong media":
						media = "application/json"
					case "cancel during read":
						cancel()
					case "cancel during backoff":
						time.AfterFunc(time.Millisecond, cancel)
					case "offline after frame":
						if attempts > 1 {
							require.Equal(t, "8", r.Header.Get("Last-Event-ID"))
							return nil, errors.New("offline")
						}
						body = "id: 8\n\n"
					}
					return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {media}}, Body: io.NopCloser(strings.NewReader(body))}, nil
				})
				require.ErrorContains(t, c.FollowEvents(ctx, nil), tc.want)
				require.Equal(t, tc.attempts, attempts)
			})
		})
	}
}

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
