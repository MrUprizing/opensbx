package docker

import (
	"bytes"
	"context"
	"errors"
	"io"
	"time"

	"github.com/moby/moby/api/pkg/stdcopy"
	moby "github.com/moby/moby/client"
)

// execResult holds the output from a synchronous exec (used internally for file operations).
type execResult struct {
	stdout   string
	stderr   string
	exitCode int
}

const synchronousOutputLimit = 4 << 20

type synchronousBuffer struct{ bytes.Buffer }

func (b *synchronousBuffer) Write(p []byte) (int, error) {
	if len(p) > synchronousOutputLimit-b.Len() {
		return 0, errors.New("docker synchronous exec output exceeds 4 MiB")
	}
	return b.Buffer.Write(p)
}

// execWithStdin runs a command with optional stdin, returning separated stdout/stderr and exit code.
// This synchronous helper is not the asynchronous guest command execution API.
func (c *Client) execWithStdin(ctx context.Context, id string, cmd []string, stdin io.Reader) (execResult, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	attachStdin := stdin != nil
	execCfg, err := c.cli.ExecCreate(ctx, id, moby.ExecCreateOptions{
		AttachStdin:  attachStdin,
		AttachStdout: true,
		AttachStderr: true,
		Cmd:          cmd,
	})
	if err != nil {
		return execResult{}, wrapNotFound(err)
	}

	attached, err := c.cli.ExecAttach(ctx, execCfg.ID, moby.ExecAttachOptions{})
	if err != nil {
		return execResult{}, err
	}
	defer attached.Close()
	// Hijacked streams outlive the HTTP request. Close explicitly on cancellation
	// so a stalled file exec cannot hide the caller's canceled/deadline error.
	stopClose := context.AfterFunc(ctx, attached.Close)
	defer stopClose()

	if stdin != nil {
		if _, err := io.Copy(attached.Conn, stdin); err != nil {
			if ctx.Err() != nil {
				return execResult{}, ctx.Err()
			}
			return execResult{}, err
		}
		attached.CloseWrite()
	}

	var stdout, stderr synchronousBuffer
	if _, err := stdcopy.StdCopy(&stdout, &stderr, attached.Reader); err != nil && err != io.EOF {
		if ctx.Err() != nil {
			return execResult{}, ctx.Err()
		}
		return execResult{}, err
	}
	if err := ctx.Err(); err != nil {
		return execResult{}, err
	}

	// Inspect the exec instance to retrieve the exit code.
	inspect, err := c.cli.ExecInspect(ctx, execCfg.ID, moby.ExecInspectOptions{})
	if err != nil {
		return execResult{}, err
	}
	if err := ctx.Err(); err != nil {
		return execResult{}, err
	}
	if inspect.Running {
		return execResult{}, errors.New("docker synchronous exec ended before confirmed completion")
	}

	return execResult{
		stdout:   stdout.String(),
		stderr:   stderr.String(),
		exitCode: inspect.ExitCode,
	}, nil
}
