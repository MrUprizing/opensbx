package firecracker

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/iotest"
	"testing/synctest"
	"time"

	"opensbx/internal/database"
	"opensbx/internal/firecracker/rootfs"
	gp "opensbx/internal/guestprotocol"
	"opensbx/internal/runtimeio"
	"opensbx/internal/sandbox"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Exercise the real vsock handshake and framing. Each exchange owns exactly
// one connection; an extra connection or a replay fails the script.
type exchange struct {
	kind   string
	handle func(net.Conn, gp.Frame) error
}

func reply(kind string, frames ...gp.Frame) exchange {
	return exchange{kind, func(conn net.Conn, _ gp.Frame) error {
		for _, f := range frames {
			if err := gp.Write(conn, f); err != nil {
				return err
			}
		}
		return nil
	}}
}

func serveGuest(t *testing.T, jail string, script ...exchange) {
	t.Helper()
	ln, err := net.Listen("unix", jail+"/guest.sock")
	require.NoError(t, err)
	done := make(chan struct{})
	t.Cleanup(func() {
		_ = ln.Close()
		<-done
	})
	go func() {
		defer close(done)
		defer ln.Close()
		for _, step := range script {
			conn, err := ln.Accept()
			if !assert.NoError(t, err, "waiting for %s", step.kind) {
				return
			}
			err = func() error {
				defer conn.Close()
				if err := conn.SetDeadline(time.Now().Add(4 * time.Second)); err != nil {
					return err
				}
				line, err := bufio.NewReader(conn).ReadString('\n')
				if err != nil || line != fmt.Sprintf("CONNECT %d\n", gp.Port) {
					return fmt.Errorf("handshake %q: %v", line, err)
				}
				if _, err := io.WriteString(conn, "OK 10001\n"); err != nil {
					return err
				}
				f, err := gp.Read(conn)
				if err != nil || f.Kind != step.kind {
					return fmt.Errorf("expected %s, received %q: %v", step.kind, f.Kind, err)
				}
				return step.handle(conn, f)
			}()
			if !assert.NoError(t, err, step.kind) {
				return
			}
		}
	}()
}

func runningClient(t *testing.T) (*Client, string) {
	t.Helper()
	c, _ := testClient(t)
	return c, createTestSandbox(t, c, testRequest()).ID
}

func allowlistRequest() runtimeio.CreateSandboxRequest {
	req := testRequest()
	req.Ports = nil
	req.Security.Network = "allowlist"
	req.Security.Egress.AllowDomains = "registry.npmjs.org"
	return req
}

func TestAllowlistWithoutGuestSessionRollsBack(t *testing.T) {
	c, v := testClient(t)
	_, err := c.Create(t.Context(), allowlistRequest())
	require.ErrorIs(t, err, sandbox.ErrUnsupported)
	require.Empty(t, v.tokens)
	rows, err := c.repo.FindAll()
	require.NoError(t, err)
	require.Empty(t, rows)
	ops, err := c.repo.Operations(kind)
	require.NoError(t, err)
	require.Empty(t, ops)
}

func TestAllowlistRelayOnIsolatedBoot(t *testing.T) {
	t.Run("create", func(t *testing.T) { testSelectiveBoot(t, false) })
	t.Run("prewarm", func(t *testing.T) { testSelectiveBoot(t, true) })
}

func testSelectiveBoot(t *testing.T, warm bool) {
	c, v := testClient(t)
	req := allowlistRequest()
	req.Warm, req.Ephemeral = warm, warm
	jail := t.TempDir()
	serveGuest(t, jail, exchange{"configure", func(conn net.Conn, f gp.Frame) error {
		assert.Equal(t, "none", f.Config.Security.Network)
		assert.Empty(t, f.Config.Security.Egress)
		return gp.Write(conn, gp.Frame{Kind: "ok"})
	}})
	require.NoError(t, configureGuest(t.Context(), jail, gp.Config{Security: req.Security}, false))
	c.clone = func(_ context.Context, _, _, disk string, prepare func(*os.File) error) (rootfs.Disk, error) {
		if err := os.WriteFile(disk, []byte("private"), 0600); err != nil {
			return rootfs.Disk{}, err
		}
		relay := exchange{"session", func(conn net.Conn, f gp.Frame) error {
			assert.Equal(t, "/bin/sh", f.Process.Command)
			if err := gp.Write(conn, gp.Frame{Kind: "started"}); err != nil {
				return err
			}
			if err := gp.Write(conn, gp.Frame{Kind: "stdout", Data: make([]byte, 8)}); err != nil {
				return err
			}
			_, _ = io.Copy(io.Discard, conn)
			return nil
		}}
		serveGuest(t, filepath.Dir(disk), relay, relay, reply("session", gp.Failure(sandbox.ErrUnsupported)))
		return testDisk(disk, prepare)
	}
	id := createTestSandbox(t, c, req).ID
	if warm {
		limits := sandbox.ResourceLimits{}.WithDefaults()
		action := runtimeio.WarmAction{ID: sandbox.SandboxID(req.PublicID), Resources: limits, TTL: time.Minute,
			Image: sandbox.WarmImage{Root: req.ImageRoot, Manifest: "manifest", Policy: req.Security, Resources: limits}}
		require.NoError(t, c.HandleWarm(t.Context(), id, action))
		action.Claim = true
		require.NoError(t, c.HandleWarm(t.Context(), id, action))
		require.ErrorIs(t, c.HandleWarm(t.Context(), id, action), sandbox.ErrNotFound)
	}
	row, err := c.owned(id)
	require.NoError(t, err)
	m, err := c.load(row)
	require.NoError(t, err)
	require.False(t, m.Request.Network)
	require.Empty(t, m.Guest.Address)
	require.True(t, c.EgressActive(id))
	require.Equal(t, "running", v.states[id])
	// Recovery skips paused VMs. Resume must attach a new session without
	// resetting the original expiration.
	require.NoError(t, c.Pause(t.Context(), id))
	c.CloseEgress()
	require.NoError(t, c.Resume(t.Context(), id))
	require.True(t, c.EgressActive(id))
	resumed, err := c.Inspect(t.Context(), id)
	require.NoError(t, err)
	require.Equal(t, row.ExpiresAt, resumed.ExpiresAt)
	require.NoError(t, c.Stop(t.Context(), id))
	require.False(t, c.EgressActive(id))

	// A ready VM alone cannot confirm a start when relay setup failed.
	_, err = c.Start(t.Context(), id)
	require.ErrorIs(t, err, sandbox.ErrUnsupported)
	op, err := c.repo.Pending(kind, id)
	require.NoError(t, err)
	require.NotNil(t, op)
	require.NoError(t, c.recovery.Run(t.Context(), op.ID))
	stopped, err := c.Inspect(t.Context(), id)
	require.NoError(t, err)
	require.False(t, stopped.Running)
	require.Nil(t, stopped.ExpiresAt)
	require.False(t, c.EgressActive(id))
}

func TestGuestFilesAndStats(t *testing.T) {
	c, id := runningClient(t)
	ctx := t.Context()
	const path, data = "/work/a b", "\x00\xff\n"
	file := func(kind, input, output string) exchange {
		return exchange{kind, func(conn net.Conn, f gp.Frame) error {
			assert.Equal(t, path, f.Path)
			assert.Equal(t, input, string(f.Data))
			return gp.Write(conn, gp.Frame{Kind: "file", Data: []byte(output)})
		}}
	}
	serveGuest(t, c.backend.jail(id),
		file("write", data, ""), file("read", "", data), file("list", "", "entries"), file("delete", "", ""),
		reply("read", gp.Failure(sandbox.ErrUnsupported)),
		reply("stats", gp.Frame{Kind: "stats", Stats: &gp.Stats{CPU: 12.5, PIDs: 3, Limit: 400, Usage: 100}}),
		reply("stats", gp.Frame{Kind: "stats", Stats: &gp.Stats{Limit: 1, Usage: 2}}),
		reply("stats", gp.Failure(sandbox.ErrInvalidInput)),
	)
	require.ErrorIs(t, c.DeleteFile(ctx, id, "a\x00b"), sandbox.ErrInvalidInput)
	require.NoError(t, c.WriteFile(ctx, id, path, data))
	got, err := c.ReadFile(ctx, id, path)
	require.NoError(t, err)
	require.Equal(t, data, got)
	got, err = c.ListDir(ctx, id, path)
	require.NoError(t, err)
	require.Equal(t, "entries", got)
	require.NoError(t, c.DeleteFile(ctx, id, path))
	_, err = c.ReadFile(ctx, id, path)
	require.ErrorIs(t, err, sandbox.ErrUnsupported)
	stats, err := c.Stats(ctx, id)
	require.NoError(t, err)
	require.Equal(t, 12.5, stats.CPU)
	require.EqualValues(t, 3, stats.PIDs)
	require.Equal(t, runtimeio.MemoryUsage{Limit: 400, Usage: 100, Percent: 25}, stats.Memory)
	_, err = c.Stats(ctx, id)
	require.ErrorContains(t, err, "invalid guest stats")
	_, err = c.Stats(ctx, id)
	require.ErrorIs(t, err, sandbox.ErrInvalidInput)
	require.NoError(t, c.Pause(ctx, id))
	_, err = c.Stats(ctx, id)
	require.ErrorIs(t, err, sandbox.ErrNotRunning)
	require.ErrorIs(t, c.DeleteFile(ctx, id, path), sandbox.ErrNotRunning)
}

func TestGuestInteractiveSession(t *testing.T) {
	c, id := runningClient(t)
	ctx := t.Context()
	p := sandbox.ProcessRequest{Command: "cat", Cwd: "/work"}
	window := sandbox.Window{Width: 100, Height: 24}
	serveGuest(t, c.backend.jail(id),
		reply("session", gp.Failure(sandbox.ErrUnsupported)),
		exchange{"session", func(conn net.Conn, f gp.Frame) error {
			assert.Equal(t, &p, f.Process)
			assert.Equal(t, window, f.Window)
			if err := gp.Write(conn, gp.Frame{Kind: "started"}); err != nil {
				return err
			}
			if _, err := receive(conn, "eof"); err != nil {
				return err
			}
			// A session must release the lifecycle lock before streaming.
			budget, cancel := context.WithTimeout(ctx, time.Second)
			defer cancel()
			if _, err := c.Inspect(budget, id); err != nil {
				return err
			}
			if err := gp.Write(conn, gp.Frame{Kind: "stdout", Data: []byte("ready")}); err != nil {
				return err
			}
			return gp.Write(conn, gp.Frame{Kind: "exit", Result: &gp.Result{Code: 42}})
		}},
	)
	_, err := c.Session(ctx, id, p, sandbox.Session{})
	require.ErrorIs(t, err, sandbox.ErrUnsupported)
	var out bytes.Buffer
	code, err := c.Session(ctx, id, p, sandbox.Session{Out: &out, Window: window, Resize: make(chan sandbox.Window)})
	require.NoError(t, err)
	require.Equal(t, 42, code)
	require.Equal(t, "ready", out.String())
	_, err = c.Session(ctx, "invalid", p, sandbox.Session{})
	require.ErrorIs(t, err, sandbox.ErrNotFound)
}

func TestGuestBrokenSession(t *testing.T) {
	ctx := t.Context()
	g, peer := guestPipe(t, ctx)
	inputErr := errors.New("input failed")
	_, err := attachGuest(ctx, g, sandbox.Session{Input: io.NopCloser(iotest.ErrReader(inputErr))})
	require.ErrorIs(t, err, inputErr)
	_, err = gp.Read(peer)
	require.ErrorIs(t, err, io.EOF)

	g, peer = guestPipe(t, ctx)
	require.NoError(t, peer.Close())
	_, err = attachGuest(ctx, g, sandbox.Session{Input: io.NopCloser(strings.NewReader("input"))})
	require.ErrorIs(t, err, io.EOF)
	_, err = g.call(gp.Frame{Kind: "status"}, "status")
	require.ErrorIs(t, err, io.ErrClosedPipe)

	g, peer = guestPipe(t, ctx)
	go func() { _ = gp.Write(peer, gp.Failure(sandbox.ErrInvalidInput)) }()
	_, err = attachGuest(ctx, g, sandbox.Session{})
	require.ErrorIs(t, err, sandbox.ErrInvalidInput)
}

func TestGuestHandshakeRejectsInvalidPortAndCancellation(t *testing.T) {
	c, id := runningClient(t)
	jail := c.backend.jail(id)
	socket := jail + "/guest.sock"
	require.ErrorIs(t, shutdownGuest(t.Context(), socket), os.ErrNotExist)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, configureGuest(ctx, jail, gp.Config{}, false), context.Canceled)
	ln, err := net.Listen("unix", socket)
	require.NoError(t, err)
	defer ln.Close()
	done := make(chan error, 1)
	go func() {
		conn, err := ln.Accept()
		if err == nil {
			defer conn.Close()
			_, err = bufio.NewReader(conn).ReadString('\n')
			if err == nil {
				_, err = io.WriteString(conn, "OK 4294967296\n")
			}
		}
		done <- err
	}()
	_, err = connectGuest(t.Context(), socket)
	require.ErrorContains(t, err, "invalid Firecracker vsock acknowledgement")
	require.NoError(t, <-done)
}

func seedCommand(t *testing.T, c *Client, id, cmd string) {
	t.Helper()
	require.NoError(t, c.repo.SaveCommand(database.Command{SandboxID: id, ID: cmd, Name: "echo", Args: `["a b"]`, Cwd: "/work", StartedAt: time.Now().UnixMilli()}))
}

func TestGuestCommandReattachment(t *testing.T) {
	c, id := runningClient(t)
	ctx := t.Context()
	for _, cmd := range []string{"status", "wait", "logs", "listed"} {
		seedCommand(t, c, id, cmd)
	}
	result := &gp.Result{Code: 9, FinishedAt: time.Now().UnixMilli()}
	bad := &gp.Result{Code: 256, FinishedAt: 1}
	missing := gp.Failure(sandbox.ErrCommandNotFound)
	tail := gp.Frame{Kind: "tail", Data: []byte("warning")}
	serveGuest(t, c.backend.jail(id),
		reply("status", missing), reply("status", gp.Frame{Kind: "status", Result: bad}), reply("status", gp.Frame{Kind: "status", Result: result}),
		reply("kill", gp.Failure(sandbox.ErrCommandFinished)),
		exchange{"kill", func(conn net.Conn, f gp.Frame) error {
			assert.Equal(t, "wait", f.ID)
			assert.Equal(t, 15, f.Signal)
			return gp.Write(conn, gp.Frame{Kind: "ok"})
		}},
		reply("wait", missing), reply("wait", gp.Frame{Kind: "exit", Result: bad}), reply("wait", gp.Frame{Kind: "exit", Result: result}),
		reply("logs", missing), reply("logs", tail, missing), reply("logs", gp.Frame{Kind: "tail", Result: bad}, tail),
		reply("logs", gp.Frame{Kind: "tail", Data: []byte("ok"), Result: result}, tail),
		reply("results", gp.Frame{Kind: "results", Results: map[string]gp.Result{"listed": *bad}}),
		reply("results", gp.Frame{Kind: "results", Results: map[string]gp.Result{"listed": *result, "unknown": *result, "wait": *bad}}),
	)
	_, err := c.GetCommand(ctx, id, "status")
	require.ErrorIs(t, err, sandbox.ErrCommandNotFound)
	_, err = c.GetCommand(ctx, id, "status")
	require.ErrorContains(t, err, "invalid guest exit")
	d, err := c.GetCommand(ctx, id, "status")
	require.NoError(t, err)
	require.Equal(t, 9, *d.ExitCode)
	require.Equal(t, []string{"a b"}, d.Args)
	_, err = c.KillCommand(ctx, id, "wait", 15)
	require.ErrorIs(t, err, sandbox.ErrCommandFinished)
	d, err = c.KillCommand(ctx, id, "wait", 15)
	require.NoError(t, err)
	require.Nil(t, d.ExitCode)
	_, err = c.WaitCommand(ctx, id, "wait")
	require.ErrorIs(t, err, sandbox.ErrCommandNotFound)
	_, err = c.WaitCommand(ctx, id, "wait")
	require.ErrorContains(t, err, "invalid guest exit")
	d, err = c.WaitCommand(ctx, id, "wait")
	require.NoError(t, err)
	require.Equal(t, 9, *d.ExitCode)
	for range 2 {
		_, err = c.GetCommandLogs(ctx, id, "logs")
		require.ErrorIs(t, err, sandbox.ErrCommandNotFound)
	}
	_, err = c.GetCommandLogs(ctx, id, "logs")
	require.ErrorContains(t, err, "invalid guest exit")
	logs, err := c.GetCommandLogs(ctx, id, "logs")
	require.NoError(t, err)
	require.Equal(t, "ok", logs.Stdout)
	require.Equal(t, "warning", logs.Stderr)
	require.Equal(t, 9, *logs.ExitCode)
	_, _, err = c.ListCommands(ctx, id, sandbox.CommandPage{Limit: 50})
	require.ErrorContains(t, err, "invalid guest exit")
	rows, _, err := c.ListCommands(ctx, id, sandbox.CommandPage{Limit: 50})
	require.NoError(t, err)
	require.Len(t, rows, 4)
	for _, row := range rows {
		require.Equal(t, 9, *row.ExitCode)
	}
	require.NoError(t, c.Stop(ctx, id))
	history, _, err := c.ListCommands(ctx, id, sandbox.CommandPage{Limit: 50})
	require.NoError(t, err)
	require.Equal(t, rows, history)
}

func TestGuestStreamsAndPartialOpen(t *testing.T) {
	c, id := runningClient(t)
	ctx := t.Context()
	seedCommand(t, c, id, "cmd")
	stream := gp.Frame{Kind: "stream"}
	end := gp.Frame{Kind: "end"}
	serveGuest(t, c.backend.jail(id),
		reply("stdout", stream), reply("stderr", gp.Failure(sandbox.ErrLogTruncated)),
		reply("stdout", stream, gp.Frame{Kind: "stdout", Data: []byte("bytes")}, end),
		reply("stderr", stream, gp.Frame{Kind: "stderr", Data: []byte("err")}, end),
	)
	out, stderr, err := c.StreamCommandLogs(ctx, id, "cmd")
	require.ErrorIs(t, err, sandbox.ErrLogTruncated)
	require.Nil(t, out)
	require.Nil(t, stderr)
	out, stderr, err = c.StreamCommandLogs(ctx, id, "cmd")
	require.NoError(t, err)
	defer out.Close()
	defer stderr.Close()
	n, err := out.Read(nil)
	require.NoError(t, err)
	require.Zero(t, n)
	var b [1]byte
	_, err = io.ReadFull(out, b[:])
	require.NoError(t, err)
	require.Equal(t, byte('b'), b[0])
	rest, err := io.ReadAll(out)
	require.NoError(t, err)
	require.Equal(t, "ytes", string(rest))
	_, err = out.Read(b[:])
	require.ErrorIs(t, err, io.EOF)
	data, err := io.ReadAll(stderr)
	require.NoError(t, err)
	require.Equal(t, "err", string(data))
	g, peer := guestPipe(t, ctx)
	go func() { _, _ = peer.Write([]byte("bogus header")) }()
	_, err = (&guestLogReader{guestConn: g, stream: "stdout"}).Read(b[:])
	require.ErrorContains(t, err, "invalid guest frame header")
}

func TestGuestCommandReattachesAfterObserverDisconnect(t *testing.T) {
	c, id := runningClient(t)
	ctx := t.Context()
	var cmd string
	serveGuest(t, c.backend.jail(id),
		exchange{"exec", func(conn net.Conn, f gp.Frame) error {
			assert.Equal(t, "sleep", f.Process.Command)
			assert.NotEmpty(t, f.ID)
			cmd = f.ID
			return gp.Write(conn, gp.Frame{Kind: "started"})
		}},
		exchange{"wait", func(conn net.Conn, f gp.Frame) error {
			assert.Equal(t, cmd, f.ID)
			return gp.Write(conn, gp.Frame{Kind: "exit", Result: &gp.Result{Code: 8, FinishedAt: time.Now().UnixMilli()}})
		}},
	)
	d, err := c.ExecCommand(ctx, id, runtimeio.ExecCommandRequest{Command: "sleep"})
	require.NoError(t, err)
	finished, err := c.WaitCommand(ctx, id, d.ID)
	require.NoError(t, err)
	require.Equal(t, 8, *finished.ExitCode)
}

func TestWaitersRecheckOwnershipAfterObserverCompletes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, id := runningClient(t)
		ctx := t.Context()
		g, peer := guestPipe(t, ctx)
		go func() {
			if _, err := receive(peer, "exec"); err == nil {
				_ = gp.Write(peer, gp.Frame{Kind: "started"})
			}
		}()
		d, err := c.registerCommand(ctx, g, id, sandbox.ProcessRequest{Command: "sleep"})
		require.NoError(t, err)
		wait, cancel := context.WithCancel(ctx)
		defer cancel()
		waiter := func(ctx context.Context) <-chan error {
			done := make(chan error, 1)
			go func() { _, err := c.WaitCommand(ctx, id, d.ID); done <- err }()
			return done
		}
		first, second := waiter(wait), waiter(ctx)
		synctest.Wait()
		cancel()
		require.ErrorIs(t, <-first, context.Canceled)
		pending, err := c.GetCommand(ctx, id, d.ID)
		require.NoError(t, err)
		require.Nil(t, pending.ExitCode)
		require.NoError(t, c.Remove(ctx, id))
		require.NoError(t, peer.Close())
		require.ErrorIs(t, <-second, sandbox.ErrNotFound)
	})
}

func TestCancelReattachedWaitClosesGuestStream(t *testing.T) {
	c, id := runningClient(t)
	seedCommand(t, c, id, "cmd")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	serveGuest(t, c.backend.jail(id), exchange{"wait", func(conn net.Conn, f gp.Frame) error {
		assert.Equal(t, "cmd", f.ID)
		cancel()
		_, err := gp.Read(conn)
		assert.ErrorIs(t, err, io.EOF)
		return nil
	}})
	_, err := c.WaitCommand(ctx, id, "cmd")
	require.ErrorIs(t, err, context.Canceled)
	row, err := c.commandRow(t.Context(), id, "cmd")
	require.NoError(t, err)
	require.Nil(t, row.ExitCode)
}

func TestGuestCommandAdmission(t *testing.T) {
	c, id := runningClient(t)
	ctx := t.Context()
	seedCommand(t, c, id, "cmd")
	_, err := c.ExecCommand(ctx, id, runtimeio.ExecCommandRequest{})
	require.ErrorIs(t, err, sandbox.ErrInvalidInput)
	_, err = c.KillCommand(ctx, id, "cmd", 65)
	require.ErrorIs(t, err, sandbox.ErrInvalidInput)
	_, _, err = c.ListCommands(ctx, "bad", sandbox.CommandPage{Limit: 50})
	require.ErrorIs(t, err, sandbox.ErrNotFound)
	require.NoError(t, c.Stop(ctx, id))
	_, err = c.ExecCommand(ctx, id, runtimeio.ExecCommandRequest{Command: "ls"})
	require.ErrorIs(t, err, sandbox.ErrNotRunning)
	for cmd, want := range map[string]error{"missing": sandbox.ErrCommandNotFound, "cmd": sandbox.ErrNotRunning} {
		_, err = c.GetCommand(ctx, id, cmd)
		require.ErrorIs(t, err, want)
		_, err = c.WaitCommand(ctx, id, cmd)
		require.ErrorIs(t, err, want)
		_, err = c.KillCommand(ctx, id, cmd, 1)
		require.ErrorIs(t, err, want)
		_, err = c.GetCommandLogs(ctx, id, cmd)
		require.ErrorIs(t, err, want)
		_, _, err = c.StreamCommandLogs(ctx, id, cmd)
		require.ErrorIs(t, err, want)
	}
	rows, _, err := c.ListCommands(ctx, id, sandbox.CommandPage{Limit: 50})
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Nil(t, rows[0].ExitCode)
	require.True(t, rows[0].Unobserved)
}
