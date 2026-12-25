package docker

import (
	"context"
	"errors"
	"io"
	"maps"
	"slices"
	"time"

	moby "github.com/moby/moby/client"
	"opensbx/internal/runtimeio"
	"opensbx/internal/sandbox"
)

// The launch path already holds the native lock and verified this exact ID.
// The relay has a dedicated non-TTY exec and no public command history.
func (c *Client) relay(ctx context.Context, id string, req sandbox.ProcessRequest, s sandbox.Session) (int, error) {
	exec, err := c.cli.ExecCreate(ctx, id, moby.ExecCreateOptions{AttachStdin: true, AttachStdout: true, AttachStderr: true, Cmd: append([]string{req.Command}, req.Args...)})
	if err != nil {
		return 0, err
	}
	conn, err := c.cli.ExecAttach(ctx, exec.ID, moby.ExecAttachOptions{})
	if err != nil {
		return 0, err
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, conn.Close)
	defer stop()
	go func() { _, _ = io.Copy(conn.Conn, s.Input); _ = conn.CloseWrite() }()
	return 0, copyExecOutput(s.Out, s.Err, conn.Reader)
}

// Bind the exec to a verified owner while holding its lifecycle lock, but
// don't hold the lock while the guest or a slow reader is running.
func (c *Client) attachSession(ctx context.Context, id string, opts moby.ExecCreateOptions) (string, moby.ExecAttachResult, error) {
	var empty moby.ExecAttachResult
	unlock, err := c.lifecycle.Lock(ctx, id)
	if err != nil {
		return "", empty, err
	}
	defer unlock()
	repo := c.repo.WithContext(ctx)
	if err := runtimeio.RequireSession(ctx, c.repo, "docker", id, &c.createAttempts); err != nil {
		return "", empty, err
	}
	row, err := repo.FindByNativeID(id)
	if err != nil {
		return "", empty, err
	}
	info, err := c.cli.ContainerInspect(ctx, id, moby.ContainerInspectOptions{})
	if err != nil {
		return "", empty, wrapNotFound(err)
	}
	native := info.Container
	if row == nil {
		return "", empty, sandbox.ErrNotFound
	}
	if err := c.verifyOwnerSecurity(row, native); err != nil {
		return "", empty, err
	}
	if !isRunning(native.State) {
		return "", empty, sandbox.ErrNotRunning
	}
	if err := c.checkWorkingDir(ctx, id, opts.WorkingDir); err != nil {
		return "", empty, err
	}
	exec, err := c.cli.ExecCreate(ctx, id, opts)
	if err != nil {
		return "", empty, wrapNotFound(err)
	}
	attached, err := c.cli.ExecAttach(ctx, exec.ID, moby.ExecAttachOptions{TTY: opts.TTY, ConsoleSize: opts.ConsoleSize})
	return exec.ID, attached, err
}

func (c *Client) Session(ctx context.Context, id string, req sandbox.ProcessRequest, session sandbox.Session) (int, error) {
	in := session.Input
	opts := moby.ExecCreateOptions{
		AttachStdin: in != nil || session.Window.Width != 0, AttachStdout: true, AttachStderr: true,
		TTY:         session.Window.Width != 0,
		ConsoleSize: moby.ConsoleSize{Height: uint(session.Window.Height), Width: uint(session.Window.Width)},
		Cmd:         append([]string{req.Command}, req.Args...), WorkingDir: req.Cwd,
	}
	for _, k := range slices.Sorted(maps.Keys(req.Env)) {
		opts.Env = append(opts.Env, k+"="+req.Env[k])
	}
	open, finish := context.WithTimeout(ctx, 30*time.Second)
	execID, conn, err := c.attachSession(open, id, opts)
	finish()
	if err != nil {
		return 0, err
	}
	defer conn.Close()
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	stop := context.AfterFunc(ctx, conn.Close)
	defer stop()
	if session.Resize != nil {
		done := make(chan struct{})
		go func() {
			defer close(done)
			for {
				select {
				case <-ctx.Done():
					return
				case size, ok := <-session.Resize:
					if !ok {
						return
					}
					if _, err := c.cli.ExecResize(ctx, execID, moby.ExecResizeOptions{Width: uint(size.Width), Height: uint(size.Height)}); err != nil {
						cancel(err)
						return
					}
				}
			}
		}()
		defer func() { cancel(nil); <-done }()
	}
	terminal := sandbox.TerminalInput{Dst: conn.Conn}
	if in != nil {
		done := make(chan struct{})
		go func() {
			defer close(done)
			if opts.TTY {
				if _, err := io.Copy(&terminal, in); err == nil {
					terminal.EOF()
				}
			} else if _, err := io.Copy(conn.Conn, in); err == nil {
				_ = conn.CloseWrite()
			}
		}()
		defer func() {
			_ = conn.Conn.Close()
			_ = in.Close()
			<-done
		}()
	} else if opts.TTY {
		terminal.EOF()
	}
	if opts.TTY {
		_, err = io.Copy(session.Out, conn.Reader)
	} else {
		err = copyExecOutput(session.Out, session.Err, conn.Reader)
	}
	if ctx.Err() != nil {
		return 0, context.Cause(ctx)
	}
	if err != nil {
		return 0, err
	}
	return c.waitExecExit(ctx, id, execID)
}

// The attach socket can close just before the engine publishes exit.
func (c *Client) waitExecExit(ctx context.Context, id, execID string) (int, error) {
	wait, end := context.WithTimeout(ctx, 5*time.Second)
	defer end()
	for {
		status, err := c.cli.ExecInspect(wait, execID, moby.ExecInspectOptions{})
		if wait.Err() != nil {
			return 0, wait.Err()
		}
		if err != nil {
			return 0, err
		}
		if status.ID != execID || status.ContainerID != id {
			return 0, errors.New("runtime: Docker returned a different exec identity")
		}
		if !status.Running {
			if status.ExitCode < 0 || status.ExitCode > 255 {
				return 0, errors.New("runtime: Docker returned an invalid exit code")
			}
			return status.ExitCode, nil
		}
		select {
		case <-wait.Done():
			return 0, wait.Err()
		case <-time.After(20 * time.Millisecond):
		}
	}
}
