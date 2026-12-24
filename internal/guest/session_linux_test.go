//go:build linux

package guest

import (
	"bytes"
	"io"
	"os"
	"testing"

	"github.com/creack/pty"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
	gp "opensbx/internal/guestprotocol"
	"opensbx/internal/sandbox"
)

func TestPipeSessionOrdersAcknowledgementAndDrainsBothStreams(t *testing.T) {
	a := shellAgent(t, `printf ready; cat; printf problem >&2; exit 23`)
	client, finish := requestAsync(t, a, processFrame("session"))
	readFrame(t, client, "started")
	require.Equal(t, "ready", string(readFrame(t, client, "stdout").Data))
	require.NoError(t, gp.Write(client, gp.Frame{Kind: "stdin", Data: []byte("from client")}))
	require.NoError(t, gp.Write(client, gp.Frame{Kind: "eof"}))
	var stdout, stderr bytes.Buffer
	for {
		frame, err := gp.Read(client)
		require.NoError(t, err)
		switch frame.Kind {
		case "stdout":
			stdout.Write(frame.Data)
		case "stderr":
			stderr.Write(frame.Data)
		case "exit":
			require.Equal(t, 23, frame.Result.Code)
			require.Equal(t, "from client", stdout.String())
			require.Equal(t, "problem", stderr.String())
			finish()
			return
		default:
			t.Fatalf("unexpected session frame: %q", frame.Kind)
		}
	}
}

func TestTerminalSessionResizeAndEOF(t *testing.T) {
	a := shellAgent(t, `test -t 0 && test -t 1 && test -t 2 || exit 1; cat; stty size`)
	req := processFrame("session")
	req.Window = sandbox.Window{Width: 80, Height: 24}
	client, finish := requestAsync(t, a, req)
	readFrame(t, client, "started")
	require.NoError(t, gp.Write(client, gp.Frame{Kind: "resize", Window: sandbox.Window{Width: 120, Height: 40}}))
	require.NoError(t, gp.Write(client, gp.Frame{Kind: "stdin", Data: []byte("hello")}))
	require.NoError(t, gp.Write(client, gp.Frame{Kind: "eof"}))
	output := readTerminalOutput(t, client)
	require.True(t, bytes.HasSuffix(output, []byte("hello40 120\r\n")), string(output))
	finish()
}

func readTerminalOutput(t *testing.T, client *os.File) []byte {
	t.Helper()
	var output bytes.Buffer
	for {
		frame, err := gp.Read(client)
		require.NoError(t, err)
		if frame.Kind == "exit" {
			require.Zero(t, frame.Result.Code)
			return output.Bytes()
		}
		require.Equal(t, "stdout", frame.Kind)
		output.Write(frame.Data)
	}
}

func TestTerminalSessionLiteralNextEOF(t *testing.T) {
	for _, tc := range []struct {
		name, script, tail, want string
	}{
		{"dangling", "stty -echo && printf . && exec cat", "", "abc\x16"},
		{"quoted EOF", "stty -echo && printf . && exec cat", "\x04", "abc\x04"},
		// Raw mode receives the EOF emulation bytes as data. Bound the read
		// explicitly because the line discipline won't terminate it.
		{"raw", "stty raw -echo && printf . && exec head -c 7", "", "abc\x16\x16\x04\x04"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := processFrame("session")
			req.Window = sandbox.Window{Width: 80, Height: 24}
			client, finish := requestAsync(t, shellAgent(t, tc.script), req)
			readFrame(t, client, "started")
			require.Equal(t, ".", string(readFrame(t, client, "stdout").Data))
			require.NoError(t, gp.Write(client, gp.Frame{Kind: "stdin", Data: []byte("abc\x16")}))
			if tc.tail != "" {
				require.NoError(t, gp.Write(client, gp.Frame{Kind: "stdin", Data: []byte(tc.tail)}))
			}
			require.NoError(t, gp.Write(client, gp.Frame{Kind: "eof"}))
			require.Equal(t, []byte(tc.want), readTerminalOutput(t, client))
			finish()
		})
	}
}

func TestSessionRejectsInvalidWindowAndReapsOnBrokenAck(t *testing.T) {
	a := shellAgent(t, "exec sleep 10")
	req := processFrame("session")
	req.Window.Width = 80
	require.ErrorIs(t, a.handle(nil, req), sandbox.ErrInvalidInput)
	pair := testSocketPair(t)
	require.NoError(t, pair[1].Close())
	req.Window = sandbox.Window{}
	require.ErrorIs(t, a.handle(pair[0], req), unix.EPIPE)
}

func TestSessionInputDisconnectKillsProcess(t *testing.T) {
	a := shellAgent(t, "exec sleep 10")
	client, finish := requestAsync(t, a, processFrame("session"))
	readFrame(t, client, "started")
	require.NoError(t, unix.Shutdown(int(client.Fd()), unix.SHUT_WR))
	require.Equal(t, 137, readFrame(t, client, "exit").Result.Code)
	finish()
}

func TestSessionInputControlFailures(t *testing.T) {
	master, slave, err := openTerminal()
	require.NoError(t, err)
	defer master.Close()
	defer slave.Close()
	w := sandbox.Window{Width: 92, Height: 35}
	for _, tc := range []struct {
		name   string
		frames []gp.Frame
	}{
		{"unknown control", []gp.Frame{{Kind: "unexpected"}}},
		{"invalid window", []gp.Frame{{Kind: "resize"}}},
		{"resize after eof", []gp.Frame{{Kind: "eof"}, {Kind: "resize", Window: w}, {Kind: "eof"}}},
		{"failed write", []gp.Frame{{Kind: "stdin", Data: []byte("x")}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pair := testSocketPair(t)
			for _, f := range tc.frames {
				require.NoError(t, gp.Write(pair[1], f))
			}
			require.NoError(t, pair[1].Close())
			var buf bytes.Buffer
			var input io.WriteCloser = nopWriteCloser{&buf}
			if tc.name == "failed write" {
				input = pair[1]
			}
			sessionInput(pair[0], input, master, &identity{fd: -1})
			if tc.name == "resize after eof" {
				require.Equal(t, []byte{4}, buf.Bytes())
				rows, cols, err := pty.Getsize(slave)
				require.NoError(t, err)
				require.Equal(t, 35, rows)
				require.Equal(t, 92, cols)
			}
		})
	}
}

func TestTerminalRejectsClosedDescriptors(t *testing.T) {
	master, slave, err := pty.Open()
	require.NoError(t, err)
	require.NoError(t, master.Close())
	_, _, err = prepareTerminal(master, slave)
	require.ErrorIs(t, err, unix.EBADF)
	require.Equal(t, ^uintptr(0), slave.Fd())
	require.ErrorContains(t, resize(master, sandbox.Window{Width: 80, Height: 24}), "closed")
}

func TestTerminalFailureClosesBothEnds(t *testing.T) {
	// O_PATH descriptors can be duplicated but cannot be made nonblocking.
	fd, err := unix.Open(t.TempDir(), unix.O_PATH|unix.O_CLOEXEC, 0)
	require.NoError(t, err)
	master := os.NewFile(uintptr(fd), "path")
	slave, err := os.Open(os.DevNull)
	require.NoError(t, err)
	_, _, err = prepareTerminal(master, slave)
	require.ErrorIs(t, err, unix.EBADF)
	require.Equal(t, ^uintptr(0), master.Fd())
	require.Equal(t, ^uintptr(0), slave.Fd())
}
