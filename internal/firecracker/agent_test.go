//go:build linux

package firecracker

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	gp "opensbx/internal/guestprotocol"
	"opensbx/internal/sandbox"

	"github.com/stretchr/testify/require"
)

func TestGuestHandshakeRetriesOnlyBeforeAdmission(t *testing.T) {
	// Keep the path below Darwin's sockaddr_un limit.
	dir, err := os.MkdirTemp("", "vs")
	require.NoError(t, err)
	defer os.RemoveAll(dir)
	socket := filepath.Join(dir, "guest.sock")
	ln, err := net.Listen("unix", socket)
	require.NoError(t, err)
	defer ln.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	result := make(chan error, 1)
	go func() {
		result <- configureGuest(ctx, dir, gp.Config{User: "app", Env: []string{"X=a b"}, Mounts: []sandbox.Mount{{Volume: "cache", Destination: "/cache"}}}, false)
	}()
	accept := func() net.Conn {
		t.Helper()
		require.NoError(t, ln.(*net.UnixListener).SetDeadline(time.Now().Add(time.Second)))
		g, err := ln.Accept()
		require.NoError(t, err)
		line, err := bufio.NewReader(g).ReadString('\n')
		require.NoError(t, err)
		require.Equal(t, fmt.Sprintf("CONNECT %d\n", gp.Port), line)
		return g
	}
	require.NoError(t, accept().Close())
	g := accept()
	_, err = io.WriteString(g, "OK 10000\n")
	require.NoError(t, err)
	f, err := gp.Read(g)
	require.NoError(t, err)
	require.Equal(t, "configureVolumes", f.Kind)
	require.Equal(t, "app", f.Config.User)
	require.Equal(t, []string{"X=a b"}, f.Config.Env)
	require.Equal(t, []sandbox.Mount{{Volume: "cache", Destination: "/cache"}}, f.Config.Mounts)
	require.NoError(t, g.Close())
	require.ErrorIs(t, <-result, io.EOF, "a lost reply must not replay configuration")

	// A failed drive switch must not send guest configuration or retry.
	apiSocket, err := net.Listen("unix", filepath.Join(dir, "api.sock"))
	require.NoError(t, err)
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusConflict)
	})}
	go server.Serve(apiSocket)
	defer server.Close()
	go func() { result <- configureGuest(ctx, dir, gp.Config{}, true) }()
	g = accept()
	_, err = io.WriteString(g, "OK 10002\n")
	require.NoError(t, err)
	require.ErrorContains(t, <-result, "PATCH /drives/rootfs: HTTP 409")
	_, err = gp.Read(g)
	require.ErrorIs(t, err, io.EOF)
	require.NoError(t, g.Close())

	go func() { result <- shutdownGuest(ctx, socket) }()
	g = accept()
	defer g.Close()
	_, err = io.WriteString(g, "OK 10001\n")
	require.NoError(t, err)
	f, err = gp.Read(g)
	require.NoError(t, err)
	require.Equal(t, "shutdown", f.Kind)
	require.NoError(t, gp.Write(g, gp.Frame{Kind: "ok"}))
	require.NoError(t, <-result)
}

func guestPipe(t *testing.T, ctx context.Context) (*guestConn, net.Conn) {
	t.Helper()
	left, right := net.Pipe()
	require.NoError(t, right.SetDeadline(time.Now().Add(3*time.Second)))
	t.Cleanup(func() { _ = left.Close(); _ = right.Close() })
	return &guestConn{Conn: left, stop: context.AfterFunc(ctx, func() { _ = left.Close() })}, right
}

func TestGuestSessionInputResizeAndExit(t *testing.T) {
	g, peer := guestPipe(t, t.Context())
	resize := make(chan sandbox.Window, 1)
	resize <- sandbox.Window{Width: 111, Height: 40}
	close(resize)
	var out, stderr bytes.Buffer
	done := make(chan error, 1)
	go func() {
		code, err := attachGuest(t.Context(), g, sandbox.Session{Input: io.NopCloser(strings.NewReader("abc")), Out: &out, Err: &stderr, Window: sandbox.Window{Width: 80, Height: 24}, Resize: resize})
		if err == nil && code != 23 {
			err = fmt.Errorf("exit %d", code)
		}
		done <- err
	}()
	var seen []string
	for range 3 {
		f, err := gp.Read(peer)
		require.NoError(t, err)
		seen = append(seen, f.Kind)
		switch f.Kind {
		case "stdin":
			require.Equal(t, "abc", string(f.Data))
		case "resize":
			require.EqualValues(t, 111, f.Window.Width)
		}
	}
	require.ElementsMatch(t, []string{"stdin", "resize", "eof"}, seen)
	for _, f := range []gp.Frame{{Kind: "stdout", Data: []byte{0, 255}}, {Kind: "stderr", Data: []byte("err")}, {Kind: "exit", Result: &gp.Result{Code: 23}}} {
		require.NoError(t, gp.Write(peer, f))
	}
	require.NoError(t, <-done)
	require.Equal(t, []byte{0, 255}, out.Bytes())
	require.Equal(t, "err", stderr.String())
}

func TestGuestLogTerminalStates(t *testing.T) {
	for _, tc := range []struct {
		frame gp.Frame
		want  error
	}{
		{gp.Frame{Kind: "end"}, nil}, {gp.Failure(sandbox.ErrLogTruncated), sandbox.ErrLogTruncated}, {gp.Frame{}, io.ErrUnexpectedEOF},
	} {
		g, peer := guestPipe(t, t.Context())
		go func() {
			defer peer.Close()
			_ = gp.Write(peer, gp.Frame{Kind: "stdout", Data: []byte("partial")})
			if tc.frame.Kind != "" {
				_ = gp.Write(peer, tc.frame)
			}
		}()
		reader := &guestLogReader{guestConn: g, stream: "stdout"}
		b, err := io.ReadAll(reader)
		require.Equal(t, "partial", string(b))
		require.ErrorIs(t, err, tc.want)
	}
}

func TestGuestCommandObserverAndOwnership(t *testing.T) {
	c, _ := testClient(t)
	id := createTestSandbox(t, c, testRequest()).ID
	other := createTestSandbox(t, c, testRequest())
	for _, lost := range []bool{false, true} {
		ctx, cancel := context.WithCancel(t.Context())
		g, peer := guestPipe(t, ctx)
		registered := make(chan string, 1)
		go func() {
			req, err := gp.Read(peer)
			if err == nil && req.Kind == "exec" && req.Process.Command == "sleep" {
				_ = gp.Write(peer, gp.Frame{Kind: "started"})
				registered <- req.ID
			} else {
				_ = peer.Close()
				registered <- ""
			}
		}()
		detail, err := c.registerCommand(ctx, g, id, sandbox.ProcessRequest{Command: "sleep", Args: []string{"1"}})
		cancel()
		require.NoError(t, err)
		require.Equal(t, detail.ID, <-registered)
		_, err = c.GetCommand(t.Context(), other.ID, detail.ID)
		require.ErrorIs(t, err, sandbox.ErrCommandNotFound)
		done, ok := c.commands.Load(detail.ID)
		require.True(t, ok)
		if lost {
			require.NoError(t, peer.Close())
		} else {
			require.NoError(t, gp.Write(peer, gp.Frame{Kind: "exit", Result: &gp.Result{Code: 7, FinishedAt: time.Now().UnixMilli()}}))
		}
		select {
		case <-done.(chan struct{}):
		case <-time.After(3 * time.Second):
			t.Fatal("observer blocked")
		}
		row, err := c.commandRow(t.Context(), id, detail.ID)
		require.NoError(t, err)
		if lost {
			require.Nil(t, row.ExitCode)
			require.Nil(t, row.FinishedAt)
		} else {
			require.Equal(t, 7, *row.ExitCode)
			restored, err := c.WaitCommand(t.Context(), id, detail.ID)
			require.NoError(t, err)
			require.Equal(t, 7, *restored.ExitCode)
			_, err = c.KillCommand(t.Context(), id, detail.ID, 15)
			require.True(t, errors.Is(err, sandbox.ErrCommandFinished))
		}
	}
}
