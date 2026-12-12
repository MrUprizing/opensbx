package applecontainer

import (
	"context"
	"errors"
	"io"
	"maps"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"sync"
	"syscall"
	"time"

	"github.com/creack/pty"
	"golang.org/x/term"
	"opensbx/internal/runtimeio"
	"opensbx/internal/sandbox"
)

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
	if err := c.repo.WithContext(open).RequireIdle("container", id); err != nil {
		return 0, err
	}
	if err := c.running(open, id); err != nil {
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
	for _, key := range slices.Sorted(maps.Keys(req.Env)) {
		args = append(args, "--env", key+"="+req.Env[key])
	}
	args = append(args, id)
	if tty {
		// Apple resizes the guest *after* starting the process. Seed the size
		// before a short command can observe 0x0; keep all user data in argv.
		args = append(args, "/bin/sh", "-c", `if command -v stty >/dev/null; then stty rows "$1" cols "$2"; fi; shift 2; exec "$@"`,
			"opensbx-tty", strconv.Itoa(int(session.Window.Height)), strconv.Itoa(int(session.Window.Width)))
	}
	args = append(args, req.Command)
	args = append(args, req.Args...)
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
			reader, writer, pipeErr := os.Pipe()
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
		if runner, ok := c.runner.(cliRunner); ok {
			cmd := exec.CommandContext(ctx, runner.path, args...)
			cmd.Env, cmd.Stdin, cmd.Stdout, cmd.Stderr = cliEnv(), in, session.Out, session.Err
			cmd.WaitDelay = 3 * time.Second
			if err = cmd.Start(); err == nil {
				release()
				err = cmd.Wait()
			}
		} else {
			release()
			err = c.runner.Run(ctx, args, in, session.Out, session.Err)
		}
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
	size := func(w sandbox.Window) *pty.Winsize { return &pty.Winsize{Cols: w.Width, Rows: w.Height} }
	master, err := pty.StartWithSize(cmd, size(session.Window))
	if err != nil {
		return err
	}
	started()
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
	if session.Input != nil {
		wg.Go(func() {
			if _, err := io.Copy(master, session.Input); err == nil {
				_, _ = master.Write([]byte{4})
			}
		})
	} else {
		_, _ = master.Write([]byte{4})
	}
	wg.Go(func() {
		for {
			select {
			case <-ctx.Done():
				return
			case w, ok := <-session.Resize:
				if !ok {
					return
				}
				if err := pty.Setsize(master, size(w)); err != nil {
					cancel(err)
					return
				}
			}
		}
	})
	_, err = io.Copy(session.Out, master)
	if err != nil && !errors.Is(err, syscall.EIO) {
		cancel(err)
	}
	err = cmd.Wait()
	if ctx.Err() != nil {
		return context.Cause(ctx)
	}
	return err
}
