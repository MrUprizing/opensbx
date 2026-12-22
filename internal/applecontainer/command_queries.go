package applecontainer

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"
	"sync"
	"time"

	"opensbx/internal/runtimeio"
	domain "opensbx/internal/sandbox"
)

func (c *Client) GetCommand(ctx context.Context, sandbox, id string) (runtimeio.CommandDetail, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	row, err := c.commandRow(sandbox, id)
	if err != nil {
		return runtimeio.CommandDetail{}, err
	}
	if r := c.commands[id]; r != nil {
		return r.snapshot()
	}
	d := commandDetail(*row)
	d.Unobserved = row.ExitCode == nil
	return d, nil
}
func (c *Client) ListCommands(ctx context.Context, sandbox string, page *domain.CommandPage) ([]runtimeio.CommandDetail, *domain.CommandCursor, error) {
	if _, err := c.owned(sandbox); err != nil {
		return nil, nil, err
	}
	rows, next, err := c.repo.WithContext(ctx).FindCommandPage(sandbox, page)
	if err != nil {
		return nil, nil, err
	}
	out := make([]runtimeio.CommandDetail, 0, len(rows))
	for _, row := range rows {
		d := commandDetail(row)
		if row.ExitCode == nil {
			c.mu.Lock()
			r := c.commands[row.ID]
			c.mu.Unlock()
			if r == nil {
				d.Unobserved = true
			} else if d, err = r.snapshot(); err != nil {
				return nil, nil, err
			}
		}
		out = append(out, d)
	}
	return out, next, nil
}
func (c *Client) KillCommand(ctx context.Context, sandbox, id string, signal int) (runtimeio.CommandDetail, error) {
	unlock, lockErr := c.lifecycle.Lock(ctx, sandbox)
	if lockErr != nil {
		return runtimeio.CommandDetail{}, lockErr
	}
	defer unlock()
	var zero runtimeio.CommandDetail
	row, err := c.commandRow(sandbox, id)
	if err != nil {
		return zero, err
	}
	if row.ExitCode != nil {
		return zero, domain.ErrCommandFinished
	}
	if signal < 1 || signal > 64 {
		return zero, errors.New("invalid Linux signal: must be between 1 and 64")
	}
	c.mu.Lock()
	r := c.commands[id]
	c.mu.Unlock()
	if r == nil {
		return zero, errors.New("command is not tracked by this server instance")
	}
	select {
	case <-r.done:
		return zero, domain.ErrCommandFinished
	default:
	}
	if r.pid == "" || r.start == "" {
		return zero, errors.New("guest command identity is not ready")
	}
	if err := c.running(ctx, sandbox); err != nil {
		return zero, err
	}
	if _, err := c.run(ctx, nil, "exec", sandbox, "/bin/sh", "-c", signalWrapper, "opensbx-signal", r.pid, r.start, strconv.Itoa(signal)); err != nil {
		return zero, fmt.Errorf("guest command signal was not confirmed: %w", err)
	}
	return r.snapshot()
}
func (c *Client) tracked(sandbox, id string) (*runningCommand, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, err := c.commandRow(sandbox, id); err != nil {
		return nil, err
	}
	r := c.commands[id]
	if r == nil {
		return nil, errors.New("command logs/lifecycle are no longer retained in this server instance")
	}
	return r, nil
}
func (c *Client) WaitCommand(ctx context.Context, sandbox, id string) (runtimeio.CommandDetail, error) {
	r, err := c.tracked(sandbox, id)
	if err != nil {
		d, e := c.GetCommand(ctx, sandbox, id)
		if e == nil && d.ExitCode != nil {
			return d, nil
		}
		return runtimeio.CommandDetail{}, err
	}
	select {
	case <-ctx.Done():
		return runtimeio.CommandDetail{}, ctx.Err()
	case <-r.done:
		return r.snapshot()
	}
}
func (c *Client) GetCommandLogs(ctx context.Context, sandbox, id string) (runtimeio.CommandLogsResponse, error) {
	r, err := c.tracked(sandbox, id)
	if err != nil {
		return runtimeio.CommandLogsResponse{}, err
	}
	d, err := r.snapshot()
	if err != nil {
		return runtimeio.CommandLogsResponse{}, err
	}
	stdout, _ := r.stdout.snapshot()
	stderr, _ := r.stderr.snapshot()
	return runtimeio.CommandLogsResponse{Stdout: stdout, Stderr: stderr, ExitCode: d.ExitCode}, nil
}

type logReader struct {
	buffer *boundedBuffer
	done   <-chan struct{}
	closed chan struct{}
	once   sync.Once
	offset uint64
}

func (r *logReader) Close() error { r.once.Do(func() { close(r.closed) }); return nil }
func (r *logReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	for {
		select {
		case <-r.closed:
			return 0, io.ErrClosedPipe
		default:
		}
		r.buffer.mu.Lock()
		first := r.buffer.total - uint64(len(r.buffer.data))
		if r.offset < first {
			r.buffer.mu.Unlock()
			return 0, domain.ErrLogTruncated
		}
		n := copy(p, r.buffer.data[int(r.offset-first):])
		r.offset += uint64(n)
		r.buffer.mu.Unlock()
		if n > 0 {
			return n, nil
		}
		select {
		case <-r.closed:
			return 0, io.ErrClosedPipe
		case <-r.done:
			r.buffer.mu.Lock()
			remaining := r.offset < r.buffer.total
			r.buffer.mu.Unlock()
			if !remaining {
				return 0, io.EOF
			}
		case <-time.After(25 * time.Millisecond):
		}
	}
}
func (c *Client) StreamCommandLogs(ctx context.Context, sandbox, id string) (io.ReadCloser, io.ReadCloser, error) {
	r, err := c.tracked(sandbox, id)
	if err != nil {
		return nil, nil, err
	}
	return &logReader{buffer: r.stdout, done: r.done, closed: make(chan struct{})}, &logReader{buffer: r.stderr, done: r.done, closed: make(chan struct{})}, nil
}
