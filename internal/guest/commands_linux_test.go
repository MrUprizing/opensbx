//go:build linux

package guest

import (
	"bytes"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
	gp "opensbx/internal/guestprotocol"
	"opensbx/internal/sandbox"
)

// Replace only the namespace worker. The real launcher still owns the payload
// pipe, identity capture, stdio, session setup and process lifetime.
func workloadAgent(t *testing.T, argv ...string) *agent {
	t.Helper()
	a := newAgent()
	a.ready = true
	a.user = credentials{UID: os.Getuid(), GID: os.Getgid()}
	a.launch = make(chan launch)
	dir := t.TempDir()
	ctx := t.Context()
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case item := <-a.launch:
				item.cmd.Dir = dir
				item.cmd.Path = argv[0]
				item.cmd.Args = argv
				// A re-executed test binary reports its own coverage on exit.
				// Keep the Go runtime's diagnostics out of guest stderr.
				if dir := os.Getenv("GOCOVERDIR"); argv[0] == "/proc/self/exe" && dir != "" {
					item.cmd.Env = append(item.cmd.Env, "GOCOVERDIR="+dir)
				}
				item.reply <- item.cmd.Start()
			}
		}
	}()
	return a
}

func shellAgent(t *testing.T, script string) *agent {
	t.Helper()
	return workloadAgent(t, "/bin/sh", "-c", `read -r payload <&3 || exit 125; `+script)
}

func processFrame(kind string) gp.Frame {
	return gp.Frame{Kind: kind, ID: strings.Repeat("a", 44), Process: &sandbox.ProcessRequest{Command: "fixture"}}
}

func requestAsync(t *testing.T, a *agent, req gp.Frame) (*os.File, func()) {
	t.Helper()
	pair := testSocketPair(t)
	done := make(chan error, 1)
	go func() {
		err := a.handle(pair[0], req)
		pair[0].Close()
		done <- err
	}()
	return pair[1], func() {
		t.Helper()
		select {
		case err := <-done:
			require.NoError(t, err)
		case <-time.After(10 * time.Second):
			t.Fatal("request did not finish")
		}
	}
}

func TestExecPublishesDrainedLogsAndExit(t *testing.T) {
	a := shellAgent(t, "printf output; printf diagnostic >&2; exit 17")
	req := processFrame("exec")
	client, finish := requestAsync(t, a, req)
	readFrame(t, client, "started")
	exit := readFrame(t, client, "exit")
	require.Equal(t, 17, exit.Result.Code)
	finish()
	require.ErrorIs(t, a.handle(nil, req), sandbox.ErrInvalidInput)

	req = gp.Frame{Kind: "logs", ID: req.ID}
	client, finish = requestAsync(t, a, req)
	tail := readFrame(t, client, "tail")
	require.Equal(t, exit.Result, tail.Result)
	require.Equal(t, "output", string(tail.Data))
	require.Equal(t, "diagnostic", string(readFrame(t, client, "tail").Data))
	finish()

	req.Kind = "stderr"
	client, finish = requestAsync(t, a, req)
	readFrame(t, client, "stream")
	require.Equal(t, "diagnostic", string(readFrame(t, client, "stderr").Data))
	readFrame(t, client, "end")
	finish()

	req.Kind = "wait"
	client, finish = requestAsync(t, a, req)
	require.Equal(t, exit.Result, readFrame(t, client, "exit").Result)
	finish()
}

func TestExecDetachedAfterFailedAckCanBeKilled(t *testing.T) {
	a := shellAgent(t, "exec sleep 10")
	pair := testSocketPair(t)
	require.NoError(t, pair[1].Close())
	req := processFrame("exec")
	require.ErrorIs(t, a.handle(pair[0], req), unix.EPIPE)
	kill := gp.Frame{Kind: "kill", ID: req.ID, Signal: 9}
	client, finish := requestAsync(t, a, kill)
	readFrame(t, client, "ok")
	finish()
	client, finish = requestAsync(t, a, gp.Frame{Kind: "wait", ID: req.ID})
	require.Equal(t, 137, readFrame(t, client, "exit").Result.Code)
	finish()
	require.ErrorIs(t, a.handle(nil, kill), sandbox.ErrCommandFinished)
}

func TestRegisterCapacityPreservesActiveAndRecentCommands(t *testing.T) {
	a := shellAgent(t, "exit 0")
	req := processFrame("exec")
	for i := range gp.MaxCommands {
		a.commands[fmt.Sprintf("%044d", i)] = &command{done: make(chan struct{})}
	}
	_, err := a.register(req)
	require.EqualError(t, err, "too many active guest commands")
	old, recent := strings.Repeat("0", 44), fmt.Sprintf("%044d", 1)
	for id, at := range map[string]int64{old: 5, recent: 10} {
		c := a.commands[id]
		c.result = &gp.Result{FinishedAt: at}
		close(c.done)
	}
	c, err := a.register(req)
	require.NoError(t, err)
	<-c.done
	require.Zero(t, c.status().Code)
	require.Len(t, a.commands, gp.MaxCommands)
	require.NotContains(t, a.commands, old)
	require.Contains(t, a.commands, recent)
	require.Same(t, c, a.commands[req.ID])
}

func TestLaunchFailurePropagatesWithoutRegistration(t *testing.T) {
	a := workloadAgent(t, "./missing-helper")
	for _, req := range []gp.Frame{processFrame("exec"), processFrame("session"), {Kind: "read", Path: "file"}} {
		require.ErrorIs(t, a.handle(nil, req), os.ErrNotExist)
	}
	require.Empty(t, a.commands)
}

func TestLogQueriesReportLossAndDisconnect(t *testing.T) {
	a := newAgent()
	a.ready = true
	c := &command{done: make(chan struct{})}
	a.commands["id"] = c
	_, err := c.stdout.Write(bytes.Repeat([]byte("a"), gp.MaxLog))
	require.NoError(t, err)
	_, err = c.stdout.Write([]byte("b"))
	require.NoError(t, err)
	require.Equal(t, byte('b'), c.stdout.tail()[gp.MaxLog-1])
	_, _, err = c.stdout.read(gp.MaxLog + 2)
	require.EqualError(t, err, "invalid log offset")
	pair := testSocketPair(t)
	require.ErrorIs(t, a.handle(pair[0], gp.Frame{Kind: "stdout", ID: "id"}), sandbox.ErrLogTruncated)
	readFrame(t, pair[1], "stream")
	require.NoError(t, pair[1].Close())
	for _, kind := range []string{"logs", "stderr"} {
		require.ErrorIs(t, a.handle(pair[0], gp.Frame{Kind: kind, ID: "id"}), unix.EPIPE)
	}
	client, finish := requestAsync(t, a, gp.Frame{Kind: "stderr", ID: "id"})
	readFrame(t, client, "stream")
	require.NoError(t, client.Close())
	finish()
}

func TestStreamWriteErrorAfterAcknowledgement(t *testing.T) {
	c := &command{done: make(chan struct{})}
	_, err := c.stdout.Write(bytes.Repeat([]byte("x"), gp.MaxLog))
	require.NoError(t, err)
	pair := testSocketPair(t)
	require.NoError(t, unix.SetsockoptInt(int(pair[0].Fd()), unix.SOL_SOCKET, unix.SO_SNDBUF, 4096))
	done := make(chan error, 1)
	go func() { done <- c.stream(pair[0], "stdout", &c.stdout) }()
	readFrame(t, pair[1], "stream")
	require.NoError(t, pair[1].Close())
	require.Error(t, <-done)
}
