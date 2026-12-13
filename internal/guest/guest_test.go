//go:build linux

package guest

import (
	"bytes"
	"errors"
	"io"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/creack/pty"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
	gp "opensbx/internal/guestprotocol"
	"opensbx/internal/sandbox"
)

func TestSessionTerminalResizeAndBoundedDrain(t *testing.T) {
	master, slave, err := openTerminal()
	require.NoError(t, err)
	defer master.Close()
	defer slave.Close()
	require.NoError(t, resize(master, sandbox.Window{Width: 100, Height: 32}))
	rows, cols, err := pty.Getsize(slave)
	require.NoError(t, err)
	require.Equal(t, 32, rows)
	require.Equal(t, 100, cols)
	require.NoError(t, master.SetReadDeadline(time.Now().Add(25*time.Millisecond)))
	_, err = master.Read(make([]byte, 1))
	require.ErrorIs(t, err, os.ErrDeadlineExceeded)
}

func TestGuestStatsAndStreamingRPC(t *testing.T) {
	stats, err := sampleStats()
	require.NoError(t, err)
	require.Positive(t, stats.Limit)
	require.Positive(t, stats.PIDs)
	require.LessOrEqual(t, stats.Usage, stats.Limit)
	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC|unix.SOCK_NONBLOCK, 0)
	require.NoError(t, err)
	server, client := os.NewFile(uintptr(fds[0]), "server"), os.NewFile(uintptr(fds[1]), "client")
	defer client.Close()
	defer server.Close()
	require.NoError(t, client.SetDeadline(time.Now().Add(3*time.Second)))
	cmd := &command{done: make(chan struct{})}
	a := agent{ready: true, commands: map[string]*command{"cmd": cmd}}
	done := make(chan error, 1)
	go func() { done <- a.handle(server, gp.Frame{Kind: "stdout", ID: "cmd"}) }()
	next := func(kind string) gp.Frame {
		t.Helper()
		f, err := gp.Read(client)
		require.NoError(t, err)
		require.Equal(t, kind, f.Kind)
		return f
	}
	next("stream")
	_, err = io.WriteString(&cmd.stdout, "partial")
	require.NoError(t, err)
	require.Equal(t, "partial", string(next("stdout").Data))
	_, err = io.WriteString(&cmd.stdout, "final")
	require.NoError(t, err)
	cmd.result = &gp.Result{Code: 1}
	close(cmd.done)
	require.Equal(t, "final", string(next("stdout").Data))
	next("end")
	require.NoError(t, <-done)
}

func TestConfigRejectsWeakenedPolicy(t *testing.T) {
	restricted := gp.Config{Security: sandbox.SecurityPolicy{Version: 1, Profile: "restricted", Network: "none", PIDs: 128, ReadOnly: true, TmpMiB: 64, DropAllCapabilities: true, NoNewPrivileges: true}}
	require.NoError(t, validateConfig(restricted))
	for _, change := range []func(*gp.Config){
		func(c *gp.Config) { c.Address = "10.0.2.10/24" },
		func(c *gp.Config) { c.Security.PIDs = 0 },
		func(c *gp.Config) { c.Security.PIDs = 129 },
		func(c *gp.Config) { c.Security.NoNewPrivileges = false },
		func(c *gp.Config) { c.Security.DropAllCapabilities = false },
		func(c *gp.Config) { c.Security.TmpMiB = 0 },
		func(c *gp.Config) { c.Security.StorageMiB = 64 },
		func(c *gp.Config) { c.Env = []string{"a=b\x00"} },
	} {
		c := restricted
		change(&c)
		require.Error(t, validateConfig(c))
	}
	require.NoError(t, validateConfig(gp.Config{Address: "10.0.2.100/24", Gateway: "10.0.2.2", DNS: "10.0.2.3"}))
}

func TestOCIIdentityAndEnvironment(t *testing.T) {
	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	require.NoError(t, err)
	defer root.Close()
	require.NoError(t, root.Mkdir("etc", 0755))
	require.NoError(t, root.WriteFile("etc/passwd", []byte("node:x:1000:123::/home/node:/bin/sh\n"), 0644))
	require.NoError(t, root.WriteFile("etc/group", []byte("users:x:888:\n"), 0644))
	for value, want := range map[string]credentials{
		"node": {1000, 123, "/home/node"}, "1000:users": {1000, 888, "/home/node"}, "42:43": {42, 43, "/"},
	} {
		got, err := resolveUser(root, value)
		require.NoError(t, err)
		require.Equal(t, want, got)
	}
	_, err = resolveUser(root, "unknown")
	require.Error(t, err)
	require.NoError(t, root.Remove("etc/passwd"))
	require.NoError(t, root.Symlink("/etc/passwd", "etc/passwd"))
	_, err = resolveUser(root, "root")
	require.Error(t, err)
	env, search := environment([]string{"PATH=/image", "A=first", "A=last"}, map[string]string{"PATH": "/app", "B": "two words"}, "/home/node", true)
	slices.Sort(env)
	require.Equal(t, "/app", search)
	require.Equal(t, []string{"A=last", "B=two words", "HOME=/home/node", "PATH=/app", "TERM=xterm"}, env)
}

func TestProcessIdentityAndLogLoss(t *testing.T) {
	start, err := parseStart("52 (name )\nwith parens)) S " + strings.Repeat("1 ", 18) + "678 999")
	require.NoError(t, err)
	require.EqualValues(t, 678, start)
	_, err = parseStart("52 (truncated) S 1")
	require.Error(t, err)
	var b logBuffer
	_, changed, err := b.read(0)
	require.NoError(t, err)
	_, err = b.Write([]byte("first"))
	require.NoError(t, err)
	select {
	case <-changed:
	default:
		t.Fatal("blocked stream was not notified")
	}
	data, _, err := b.read(0)
	require.NoError(t, err)
	require.Equal(t, "first", string(data))
	_, err = b.Write(bytes.Repeat([]byte{'x'}, gp.MaxLog))
	require.NoError(t, err)
	_, _, err = b.read(0)
	require.True(t, errors.Is(err, sandbox.ErrLogTruncated))
	data, _, err = b.read(5)
	require.NoError(t, err)
	require.Len(t, data, gp.MaxChunk)
	require.Len(t, b.tail(), gp.MaxLog)
}
