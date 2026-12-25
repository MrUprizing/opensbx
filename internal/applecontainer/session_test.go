//go:build darwin || linux

package applecontainer

import (
	"bytes"
	"context"
	"errors"
	"io"
	"maps"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"

	"opensbx/internal/runtimeio"
	"opensbx/internal/sandbox"

	"github.com/stretchr/testify/require"
)

func TestRelayUsesBinaryStdinAndSeparateOutput(t *testing.T) {
	r := &scriptedRunner{t: t}
	r.run = func(args []string, in io.Reader, out, _ io.Writer) error {
		require.Equal(t, []string{"exec", "--interactive", fixtureID, "cat", "-"}, args)
		_, err := io.Copy(out, in)
		return err
	}
	c, _ := testClient(t, r)
	var out bytes.Buffer
	req := sandbox.ProcessRequest{Command: "cat", Args: []string{"-"}}
	s := sandbox.Session{Input: io.NopCloser(strings.NewReader("\x00\x01\n")), Out: &out, Err: io.Discard}
	_, err := c.relay(t.Context(), fixtureID, req, s)
	require.NoError(t, err)
	require.Equal(t, "\x00\x01\n", out.String())
}

func TestAllowlistStartRejectsFailedRelay(t *testing.T) {
	offline := func(state string) cliStep {
		return inventoryStep(strings.Replace(listJSON(fixtureID, state, "[]"), `"PublishedPorts"`, `"Networks":[],"PublishedPorts"`, 1))
	}
	c, repo, _ := lifecycleFixture(t, expectCLI(t, offline("stopped"), cliStep{argv: "start " + fixtureID}, offline("running")))
	row := fixtureOwner()
	row.NativeImage = "node:24"
	row.Security.Network = "allowlist"
	row.Security.Egress.AllowDomains = "packages.example"
	require.NoError(t, repo.CreateOwnership(row))
	c.openPipe = func() (*os.File, *os.File, error) { return nil, nil, syscall.EMFILE }
	_, err := c.Start(t.Context(), fixtureID)
	require.ErrorIs(t, err, sandbox.ErrUnsupported)
	op, err := repo.Pending("container", fixtureID)
	require.NoError(t, err)
	require.NotNil(t, op)
	require.Equal(t, "start", op.Kind)
}

func TestInteractiveOverridesReachDirectExecutable(t *testing.T) {
	r := &scriptedRunner{t: t}
	r.run = func(args []string, in io.Reader, out, stderr io.Writer) error {
		if args[0] == "list" {
			_, err := io.WriteString(out, listJSON(fixtureID, "running", "[]"))
			return err
		}
		// Model a process reading the first occurrence of duplicated variables.
		env := map[string]string{"MODE": "old", "EMPTY": "old", "KEEP": "inherited", "PATH": "/bin"}
		for args = args[2:]; args[0] == "--env"; args = args[2:] {
			k, v, _ := strings.Cut(args[1], "=")
			if _, exists := env[k]; !exists {
				env[k] = v
			}
		}
		require.Equal(t, fixtureID, args[0])
		cmd := exec.CommandContext(t.Context(), args[1], args[2:]...)
		for k, v := range env {
			cmd.Env = append(cmd.Env, k+"="+v)
		}
		cmd.Stdin, cmd.Stdout, cmd.Stderr = in, out, stderr
		return cmd.Run()
	}
	c, repo := testClient(t, r)
	require.NoError(t, repo.CreateOwnership(fixtureOwner()))
	want := map[string]string{"MODE": "a b=$x", "EMPTY": "", "PATH": "/custom", "IFS": " ", "PWD": "/override", "NEW": "new\nvalue"}
	var out bytes.Buffer
	req := sandbox.ProcessRequest{Command: "/usr/bin/env", Env: maps.Clone(want)}
	code, err := c.Session(t.Context(), fixtureID, req, sandbox.Session{Input: io.NopCloser(strings.NewReader("")), Out: &out, Err: io.Discard})
	require.NoError(t, err)
	require.Zero(t, code)
	want["KEEP"] = "inherited"
	for k, v := range want {
		require.Contains(t, "\n"+out.String(), "\n"+k+"="+v+"\n")
		require.Equal(t, 1, strings.Count("\n"+out.String(), "\n"+k+"="))
	}
}

func TestDirectSessionChecksOwnerAndPreservesBinaryInput(t *testing.T) {
	const id = "opensbx-0123456789abcdef0123456789abcdef"
	state := "stopped"
	r := &scriptedRunner{t: t}
	r.run = func(args []string, in io.Reader, out, stderr io.Writer) error {
		if args[0] == "list" {
			_, err := io.WriteString(out, listJSON(id, state, "[]"))
			return err
		}
		require.Equal(t, "running", state)
		require.Equal(t, []string{"exec", "--interactive", "--workdir=/tmp", id, "/bin/sh", "-c", execPayload, "opensbx-session", "MODE=test", "", "cat", "--", "a b"}, args)
		_, err := io.Copy(out, in)
		return err
	}
	c, repo := testClient(t, r)
	req := sandbox.ProcessRequest{Command: "cat", Cwd: "/tmp", Env: map[string]string{"MODE": "test"}, Args: []string{"--", "a b"}}
	var out bytes.Buffer
	input := []byte{0, 0xff, 10, 13}
	s := sandbox.Session{Input: io.NopCloser(bytes.NewReader(input)), Out: &out, Err: io.Discard}
	_, err := c.Session(t.Context(), id, req, s)
	require.ErrorIs(t, err, sandbox.ErrNotFound)
	require.Empty(t, r.calls)
	require.NoError(t, repo.Save(appleOwner(id)))
	_, err = c.Session(t.Context(), id, req, s)
	require.ErrorIs(t, err, sandbox.ErrNotRunning)
	state = "running"
	code, err := c.Session(t.Context(), id, req, s)
	require.NoError(t, err)
	require.Zero(t, code)
	require.Equal(t, input, out.Bytes())
}

func TestTerminalRunnerUsesControllingPTYAndFilteredEnvironment(t *testing.T) {
	t.Setenv("API_KEY", "not-for-the-child")
	r := cliRunner{path: writeExecutableFixture(t, `test -t 0 && ! test -t 1 && ! test -t 2 || exit 1
test -z "$API_KEY" || exit 2
stty size
read line
printf 'guest:%s\r\n' "$line" >&2
exit 7
`)}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var out bytes.Buffer
	s := sandbox.Session{Input: io.NopCloser(strings.NewReader("hello\n")), Out: &out, Window: sandbox.Window{Width: 100, Height: 32}}
	err := r.terminal(ctx, nil, s, func() {})
	var exit *exec.ExitError
	require.ErrorAs(t, err, &exit)
	require.Equal(t, 7, exit.ExitCode())
	require.Equal(t, "32 100\nguest:hello\r\n", out.String())
}

func TestOutputOnlyTerminalAttachesAppleConsole(t *testing.T) {
	const id = "opensbx-0123456789abcdef0123456789abcdef"
	list := listJSON(id, "running", "[]")
	r := cliRunner{path: writeExecutableFixture(t, `if [ "$1" = list ]; then
  echo '`+list+`'
  exit
fi
test "$1 $2 $3 $4" = 'exec --interactive --tty `+id+`' || exit 1
test -t 0 || exit 2
shift 4
stty rows 0 cols 0
exec "$@"
`)}
	c, repo := testClient(t, r)
	require.NoError(t, repo.Save(appleOwner(id)))
	var out bytes.Buffer
	session := sandbox.Session{Out: &out, Window: sandbox.Window{Width: 80, Height: 24}}
	code, err := c.Session(t.Context(), id, sandbox.ProcessRequest{Command: "stty", Args: []string{"size"}}, session)
	require.NoError(t, err)
	require.Zero(t, code)
	require.Contains(t, out.String(), "24 80")
}

func TestNonTerminalCLISessionReturnsGuestExitAndSeparateStreams(t *testing.T) {
	r := cliRunner{path: writeExecutableFixture(t, `if [ "$1" = list ]; then
  echo '`+listJSON(fixtureID, "running", "[]")+`'
  exit
fi
test "$1 $2 $3 $4" = 'exec --interactive `+fixtureID+` cat' || exit 1
cat
printf 'guest error' >&2
exit 19
`)}
	c, repo := testClient(t, r)
	require.NoError(t, repo.CreateOwnership(fixtureOwner()))
	var out, stderr bytes.Buffer
	session := sandbox.Session{Input: io.NopCloser(strings.NewReader("binary\x00data")), Out: &out, Err: &stderr}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	code, err := c.Session(ctx, fixtureID, sandbox.ProcessRequest{Command: "cat"}, session)
	require.NoError(t, err)
	require.Equal(t, 19, code)
	require.Equal(t, "binary\x00data", out.String())
	require.Equal(t, "guest error", stderr.String())
}

func TestSessionRejectsInvalidInputUnsupportedTerminalAndTransportFailure(t *testing.T) {
	r := &scriptedRunner{t: t}
	c, repo := testClient(t, r)
	require.NoError(t, repo.CreateOwnership(fixtureOwner()))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	_, err := c.Session(ctx, fixtureID, sandbox.ProcessRequest{Command: "-bad"}, sandbox.Session{})
	require.ErrorIs(t, err, sandbox.ErrInvalidInput)
	require.Empty(t, r.calls)
	r.run = func(args []string, _ io.Reader, out, _ io.Writer) error {
		if args[0] == "list" {
			_, err := io.WriteString(out, listJSON(fixtureID, "running", "[]"))
			return err
		}
		require.Equal(t, []string{"exec", fixtureID, "echo"}, args)
		return errors.New("private host diagnostic")
	}
	req := sandbox.ProcessRequest{Command: "echo"}
	_, err = c.Session(ctx, fixtureID, req, sandbox.Session{Window: sandbox.Window{Width: 80, Height: 24}})
	require.ErrorIs(t, err, sandbox.ErrUnsupported)
	_, err = c.Session(ctx, fixtureID, req, sandbox.Session{})
	require.EqualError(t, err, "CLI execution failed")
	run := r.run
	r.run = func(args []string, in io.Reader, out, stderr io.Writer) error {
		if args[0] == "exec" {
			cancel()
		}
		return run(args, in, out, stderr)
	}
	_, err = c.Session(ctx, fixtureID, req, sandbox.Session{})
	require.ErrorIs(t, err, context.Canceled)
}

func TestTerminalResizeAndOutputFailure(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	resize := make(chan sandbox.Window, 1)
	resize <- sandbox.Window{Width: 120, Height: 40}
	close(resize)
	var out bytes.Buffer
	s := sandbox.Session{Out: &out, Window: sandbox.Window{Width: 80, Height: 24}, Resize: resize}
	r := cliRunner{path: writeExecutableFixture(t, `while [ "$(stty size)" != "40 120" ]; do sleep 0.01; done
printf 'resized'
`)}
	require.NoError(t, r.terminal(ctx, nil, s, func() {}))
	require.Contains(t, out.String(), "resized")
	reader, writer := io.Pipe()
	require.NoError(t, reader.Close())
	defer writer.Close()
	s.Out = writer
	r.path = writeExecutableFixture(t, `printf 'unreadable'`)
	require.ErrorIs(t, r.terminal(ctx, nil, s, func() {}), io.ErrClosedPipe)
}

func TestMissingCLIFailsBeforeSessionStarts(t *testing.T) {
	r := cliRunner{path: t.TempDir() + "/missing"}
	p, err := r.Start(nil, nil, io.Discard, io.Discard)
	require.Error(t, err)
	require.Nil(t, p)
	err = r.terminal(t.Context(), nil, sandbox.Session{Out: io.Discard}, func() { t.Fatal("reported nonexistent process as started") })
	require.Error(t, err)
}

func TestInputPipeFailurePreventsLaunchAndFinishesAcceptedCommand(t *testing.T) {
	list := inventoryStep(listJSON(fixtureID, "running", "[]"))
	c, repo := testClient(t, expectCLI(t, list, list))
	require.NoError(t, repo.CreateOwnership(fixtureOwner()))
	c.openPipe = func() (*os.File, *os.File, error) { return nil, nil, syscall.EMFILE }
	req := sandbox.ProcessRequest{Command: "cat"}
	session := sandbox.Session{Input: io.NopCloser(strings.NewReader("input"))}
	_, err := c.Session(t.Context(), fixtureID, req, session)
	require.ErrorIs(t, err, syscall.EMFILE)
	_, err = c.ExecCommand(t.Context(), fixtureID, runtimeio.ExecCommandRequest(req))
	require.EqualError(t, err, "cannot create command input pipe")
	require.Zero(t, c.pendingCommands)
	require.Empty(t, c.commands)
	rows, _, err := c.ListCommands(t.Context(), fixtureID, sandbox.CommandPage{Limit: 50})
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, new(125), rows[0].ExitCode)
	require.NotNil(t, rows[0].FinishedAt)
}

func TestInvalidTerminalCancelsAndReapsAttachedProcess(t *testing.T) {
	ctx, stop := context.WithTimeout(t.Context(), 5*time.Second)
	defer stop()
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	cmd := exec.CommandContext(ctx, writeExecutableFixture(t, "exec /bin/sleep 30"))
	master, err := os.Open(os.DevNull)
	require.NoError(t, err)
	defer master.Close()
	require.NoError(t, cmd.Start())
	err = attachTerminal(ctx, cancel, cmd, master, nil, sandbox.Session{Out: io.Discard})
	// A non-terminal ioctl returns ENODEV on macOS and ENOTTY on Linux.
	require.True(t, errors.Is(err, syscall.ENODEV) || errors.Is(err, syscall.ENOTTY), "raw mode error: %v", err)
	require.ErrorIs(t, context.Cause(ctx), err)
	require.NotNil(t, cmd.ProcessState)
	_, err = master.Stat()
	require.ErrorIs(t, err, os.ErrClosed)
}

func TestTerminalResizeFailureCancelsSessionWithCause(t *testing.T) {
	ctx, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)
	master, err := os.Open(os.DevNull)
	require.NoError(t, err)
	defer master.Close()
	resize := make(chan sandbox.Window, 1)
	resize <- sandbox.Window{Width: 80, Height: 24}
	close(resize)
	forwardResizes(ctx, cancel, master, resize)
	cause := context.Cause(ctx)
	require.True(t, errors.Is(cause, syscall.ENODEV) || errors.Is(cause, syscall.ENOTTY), "resize error: %v", cause)
}
