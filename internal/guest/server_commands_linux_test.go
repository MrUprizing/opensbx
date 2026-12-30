//go:build linux

package guest

import (
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
	gp "opensbx/internal/guestprotocol"
	"opensbx/internal/sandbox"
)

func TestHandleConfigurationAndReadinessState(t *testing.T) {
	a := newAgent()
	require.EqualError(t, a.handle(nil, gp.Frame{Kind: "status"}), "guest not configured")
	require.False(t, a.attempted)
	require.ErrorIs(t, a.handle(nil, gp.Frame{Kind: "configure"}), sandbox.ErrInvalidInput)
	require.False(t, a.attempted)
	require.Error(t, a.handle(nil, gp.Frame{Kind: "configure", Config: &gp.Config{Security: sandbox.SecurityPolicy{Profile: "invalid"}}}))
	require.True(t, a.attempted)
	require.False(t, a.ready)
	a.closing = true
	require.EqualError(t, a.handle(nil, gp.Frame{Kind: "status"}), "guest shutting down")
}

func TestCommandStatusWaitAndQueries(t *testing.T) {
	pair := testSocketPair(t)
	defer pair[0].Close()
	defer pair[1].Close()
	c := &command{done: make(chan struct{}), result: &gp.Result{Code: 3}}
	a := agent{ready: true, commands: map[string]*command{"id": c}}
	require.Nil(t, c.status())
	close(c.done)
	require.Equal(t, 3, c.status().Code)
	require.NoError(t, a.handle(pair[0], gp.Frame{Kind: "status", ID: "id"}))
	frame, err := gp.Read(pair[1])
	require.NoError(t, err)
	require.Equal(t, "status", frame.Kind)
	require.Equal(t, 3, frame.Result.Code)
	require.NoError(t, a.handle(pair[0], gp.Frame{Kind: "results"}))
	frame, err = gp.Read(pair[1])
	require.NoError(t, err)
	require.Equal(t, 3, frame.Results["id"].Code)
	require.ErrorIs(t, a.handle(pair[0], gp.Frame{Kind: "invalid", ID: "missing"}), sandbox.ErrCommandNotFound)
	require.ErrorIs(t, a.handle(pair[0], gp.Frame{Kind: "invalid", ID: "id"}), sandbox.ErrInvalidInput)
}

func TestHandleStatsAndRejectsInvalidProcessRequests(t *testing.T) {
	pair := testSocketPair(t)
	defer pair[0].Close()
	defer pair[1].Close()
	a := newAgent()
	a.ready = true
	require.NoError(t, a.handle(pair[0], gp.Frame{Kind: "stats"}))
	frame, err := gp.Read(pair[1])
	require.NoError(t, err)
	require.Equal(t, "stats", frame.Kind)
	require.NotNil(t, frame.Stats)
	require.Positive(t, frame.Stats.Limit)
	require.NoError(t, a.handle(pair[0], gp.Frame{Kind: "stats", SingleSample: true}))
	single, err := gp.Read(pair[1])
	require.NoError(t, err)
	require.Zero(t, single.Stats.CPU)
	require.GreaterOrEqual(t, *single.Stats.Counters.CPUNS, *frame.Stats.Counters.CPUNS)

	require.Error(t, a.handle(pair[0], gp.Frame{Kind: "exec", Process: &sandbox.ProcessRequest{}}))
	require.Error(t, a.handle(pair[0], gp.Frame{Kind: "session", Process: &sandbox.ProcessRequest{}}))
	require.ErrorIs(t, a.handle(pair[0], gp.Frame{Kind: "unrecognized"}), sandbox.ErrCommandNotFound)
}

func TestPreparedStatsOnlyAcceptsOneFreshRead(t *testing.T) {
	closed := testSocketPair(t)
	require.NoError(t, closed[1].Close())
	require.Error(t, (&agent{ready: true}).handle(closed[0], gp.Frame{Kind: "prepareStats"}))
	for _, next := range []gp.Frame{{Kind: "stats", SingleSample: true}, {Kind: "stats"}, {Kind: "shutdown"}, {Kind: "disconnect"}} {
		pair := testSocketPair(t)
		a := newAgent()
		a.ready = true
		done := make(chan error, 1)
		go func() { done <- a.handle(pair[0], gp.Frame{Kind: "prepareStats"}) }()
		ack, err := gp.Read(pair[1])
		require.NoError(t, err)
		require.Equal(t, gp.Frame{Kind: "ready"}, ack)
		if next.Kind == "disconnect" {
			require.NoError(t, pair[1].Close())
			require.Error(t, <-done)
			continue
		}
		require.NoError(t, gp.Write(pair[1], next))
		if !next.SingleSample {
			require.ErrorIs(t, <-done, sandbox.ErrInvalidInput)
			require.False(t, a.closing)
			continue
		}
		s, err := gp.Read(pair[1])
		require.NoError(t, err)
		require.NoError(t, <-done)
		require.Equal(t, "stats", s.Kind)
		require.NotNil(t, s.Stats.Counters.CPUNS)
	}
}

func testSocketPair(t *testing.T) [2]*os.File {
	t.Helper()
	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC|unix.SOCK_NONBLOCK, 0)
	require.NoError(t, err)
	a, b := os.NewFile(uintptr(fds[0]), "test-a"), os.NewFile(uintptr(fds[1]), "test-b")
	t.Cleanup(func() {
		a.Close()
		b.Close()
	})
	require.NoError(t, b.SetDeadline(time.Now().Add(10*time.Second)))
	return [2]*os.File{a, b}
}

func TestDisconnectedReturnsOnPeerClose(t *testing.T) {
	pair := testSocketPair(t)
	defer pair[0].Close()
	defer pair[1].Close()
	closed := disconnected(pair[0])
	require.NoError(t, pair[1].Close())
	select {
	case <-closed:
	case <-time.After(time.Second):
		t.Fatal("disconnect was not observed")
	}
}
