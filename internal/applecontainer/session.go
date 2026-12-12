package applecontainer

import (
	"context"
	"errors"
	"io"
	"maps"
	"os"
	"os/exec"
	"slices"
	"sync"
	"syscall"
	"time"

	"github.com/creack/pty"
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
	if in != nil {
		args = append(args, "--interactive")
	}
	tty := session.Window.Width != 0
	if tty {
		args = append(args, "--tty")
	}
	if req.Cwd != "" {
		args = append(args, "--workdir="+req.Cwd)
	}
	for _, key := range slices.Sorted(maps.Keys(req.Env)) {
		args = append(args, "--env", key+"="+req.Env[key])
	}
	args = append(args, id, req.Command)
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
