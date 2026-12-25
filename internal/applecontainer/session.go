package applecontainer

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"strconv"
	"sync"
	"time"

	"github.com/creack/pty"
	"golang.org/x/term"
	"opensbx/internal/runtimeio"
	"opensbx/internal/sandbox"
)

func (c *Client) relay(ctx context.Context, id string, req sandbox.ProcessRequest, s sandbox.Session) (int, error) {
	args := append([]string{"exec", "--interactive", id, req.Command}, req.Args...)
	in, w, err := c.openPipe()
	if err != nil {
		return 0, err
	}
	defer in.Close()
	go func() { defer w.Close(); _, _ = io.Copy(w, s.Input) }()
	return 0, c.runner.Run(ctx, args, in, s.Out, s.Err)
}

func (c *Client) Session(ctx context.Context, id string, req sandbox.ProcessRequest, session sandbox.Session) (int, error) {
	in := session.Input
	if err := validateCommandInput(runtimeio.ExecCommandRequest(req)); err != nil {
		return 0, errors.Join(sandbox.ErrInvalidInput, err)
	}
	open, finish := context.WithTimeout(ctx, 30*time.Second)
	defer finish()
	unlock, err := c.lifecycle.Lock(open, id)
	if err != nil {
		return 0, err
	}
	release := sync.OnceFunc(unlock)
	defer release()
	if err := runtimeio.RequireSession(open, c.repo, "container", id, &c.createAttempts); err != nil {
		return 0, err
	}
	info, err := c.runningInfo(open, id)
	if err != nil {
		return 0, err
	}
	finish()
	args := []string{"exec"}
	tty := session.Window.Width != 0
	// Apple ProcessIO only attaches the console and propagates its size with
	// both flags. For output-only PTYs the CLI reads our private PTY, never
	// the daemon's stdin.
	if in != nil || tty {
		args = append(args, "--interactive")
	}
	if tty {
		args = append(args, "--tty")
	}
	if req.Cwd != "" {
		args = append(args, "--workdir="+req.Cwd)
	}
	args = append(args, id)
	if tty {
		// Apple resizes the guest *after* starting the process. Seed the size
		// before a short command can observe 0x0; keep all user data in argv.
		args = append(args, "/bin/sh", "-c", `if command -p -v stty >/dev/null; then command -p stty rows "$1" cols "$2"; fi; shift 2`+execPayload,
			"opensbx-tty", strconv.Itoa(int(session.Window.Height)), strconv.Itoa(int(session.Window.Width)))
	} else if len(req.Env) != 0 {
		args = append(args, "/bin/sh", "-c", execPayload, "opensbx-session")
	}
	if tty || len(req.Env) != 0 {
		args = wrappedPayload(args, info, runtimeio.ExecCommandRequest(req))
	} else {
		args = append(args, req.Command)
		args = append(args, req.Args...)
	}
	if tty {
		runner, ok := c.runner.(cliRunner)
		if !ok {
			return 0, sandbox.ErrUnsupported
		}
		err = runner.terminal(ctx, args, session, release)
	} else {
		// Use a real pipe for interactive stdin. os/exec otherwise waits for
		// the client's next keystroke even after the guest has exited.
		if session.Input != nil {
			reader, writer, pipeErr := c.openPipe()
			if pipeErr != nil {
				return 0, pipeErr
			}
			done := make(chan struct{})
			go func() {
				defer close(done)
				defer writer.Close()
				_, _ = io.Copy(writer, session.Input)
			}()
			defer func() { _ = reader.Close(); _ = session.Input.Close(); <-done }()
			in = reader
		}
		err = c.runAttached(ctx, args, in, session.Out, session.Err, release)
	}
	if ctx.Err() != nil {
		return 0, ctx.Err()
	}
	if err == nil {
		return 0, nil
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() > 0 {
		return exit.ExitCode(), nil
	}
	return 0, safeError(err)
}

// Apple CLI handles raw mode and forwards window changes from its controlling
// terminal. Keep the host CLI environment separate from the guest's.
func (r cliRunner) terminal(ctx context.Context, args []string, session sandbox.Session, started func()) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	cmd := exec.CommandContext(ctx, r.path, args...)
	cmd.Env = cliEnv()
	// Only stdin needs a controlling terminal for resize and input. A second
	// terminal on output makes the CLI add cursor controls and translate CRLF.
	output, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	cmd.Stderr = cmd.Stdout
	master, err := pty.StartWithSize(cmd, terminalSize(session.Window))
	if err != nil {
		return err
	}
	started()
	return attachTerminal(ctx, cancel, cmd, master, output, session)
}

func terminalSize(w sandbox.Window) *pty.Winsize {
	return &pty.Winsize{Cols: w.Width, Rows: w.Height}
}

func forwardResizes(ctx context.Context, cancel context.CancelCauseFunc, master *os.File, resize <-chan sandbox.Window) {
	for {
		select {
		case <-ctx.Done():
			return
		case w, ok := <-resize:
			if !ok {
				return
			}
			if err := pty.Setsize(master, terminalSize(w)); err != nil {
				cancel(err)
				return
			}
		}
	}
}

func attachTerminal(ctx context.Context, cancel context.CancelCauseFunc, cmd *exec.Cmd, master *os.File, output io.Reader, session sandbox.Session) error {
	// Do not let the host line discipline echo or consume input (including
	// EOF) while the Apple CLI is still setting up its console.
	if _, err := term.MakeRaw(int(master.Fd())); err != nil {
		cancel(err)
		_ = master.Close()
		_ = cmd.Wait()
		return err
	}
	var wg sync.WaitGroup
	defer func() {
		cancel(nil)
		if session.Input != nil {
			_ = session.Input.Close()
		}
		wg.Wait()
		_ = master.Close()
	}()
	terminal := sandbox.TerminalInput{Dst: master}
	if session.Input != nil {
		wg.Go(func() {
			if _, err := io.Copy(&terminal, session.Input); err == nil {
				terminal.EOF()
			}
		})
	} else {
		terminal.EOF()
	}
	wg.Go(func() { forwardResizes(ctx, cancel, master, session.Resize) })
	if _, err := io.Copy(session.Out, output); err != nil {
		cancel(err)
	}
	err := cmd.Wait()
	if ctx.Err() != nil {
		return context.Cause(ctx)
	}
	return err
}
