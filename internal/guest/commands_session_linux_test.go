//go:build linux

package guest

import (
	"bytes"
	"os/exec"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	gp "opensbx/internal/guestprotocol"
)

func TestWaitResultAndCommandWait(t *testing.T) {
	cmd := exec.Command("/bin/sh", "-c", "exit 7")
	require.NoError(t, cmd.Start())
	result := waitResult(cmd)
	require.Equal(t, 7, result.Code)
	require.Positive(t, result.FinishedAt)

	pair := testSocketPair(t)
	defer pair[0].Close()
	defer pair[1].Close()
	c := &command{done: make(chan struct{})}
	done := make(chan error, 1)
	go func() { done <- c.wait(pair[0]) }()
	c.result = &gp.Result{Code: 4}
	close(c.done)
	frame, err := gp.Read(pair[1])
	require.NoError(t, err)
	require.Equal(t, "exit", frame.Kind)
	require.Equal(t, 4, frame.Result.Code)
	require.NoError(t, <-done)
}

func TestSessionOutputFramesWritesAndRejectsClosedPeer(t *testing.T) {
	pair := testSocketPair(t)
	out := sessionOutput{mu: new(sync.Mutex), f: pair[0], kind: "stdout"}
	_, err := out.Write([]byte("terminal"))
	require.NoError(t, err)
	frame, err := gp.Read(pair[1])
	require.NoError(t, err)
	require.Equal(t, "stdout", frame.Kind)
	require.Equal(t, "terminal", string(frame.Data))
	pair[1].Close()
	_, err = out.Write([]byte("lost"))
	require.Error(t, err)
	pair[0].Close()
}

func TestSessionInputForwardsStdinAndStopsAfterEof(t *testing.T) {
	pair := testSocketPair(t)
	defer pair[0].Close()
	defer pair[1].Close()
	require.NoError(t, gp.Write(pair[1], gp.Frame{Kind: "stdin", Data: []byte("input")}))
	require.NoError(t, gp.Write(pair[1], gp.Frame{Kind: "eof"}))
	require.NoError(t, gp.Write(pair[1], gp.Frame{Kind: "stdin", Data: []byte("invalid-after-eof")}))
	// Leave another complete frame queued to distinguish a protocol
	// rejection from simply reading to the end of the socket.
	require.NoError(t, gp.Write(pair[1], gp.Frame{Kind: "stdin", Data: []byte("unread")}))
	require.NoError(t, pair[1].Close())
	var input bytes.Buffer
	sessionInput(pair[0], nopWriteCloser{&input}, nil, &identity{fd: -1})
	require.Equal(t, "input", input.String())
	require.Equal(t, "unread", string(readFrame(t, pair[0], "stdin").Data))
}

type nopWriteCloser struct{ *bytes.Buffer }

func (nopWriteCloser) Close() error { return nil }

func TestCommandWaitStopsWhenClientDisconnects(t *testing.T) {
	pair := testSocketPair(t)
	defer pair[0].Close()
	c := &command{done: make(chan struct{})}
	done := make(chan error, 1)
	go func() { done <- c.wait(pair[0]) }()
	require.NoError(t, pair[1].Close())
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(time.Second):
		t.Fatal("wait did not observe disconnect")
	}
}
