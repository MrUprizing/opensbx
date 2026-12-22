//go:build linux

package firecracker

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"time"

	"opensbx/internal/database"
	gp "opensbx/internal/guestprotocol"
	"opensbx/internal/runtimeio"
	"opensbx/internal/sandbox"
)

func commandDetail(row *database.Command) runtimeio.CommandDetail {
	var args []string
	_ = json.Unmarshal([]byte(row.Args), &args)
	return runtimeio.CommandDetail{ID: row.ID, SandboxID: row.SandboxID, Name: row.Name, Args: args, Cwd: row.Cwd,
		StartedAt: row.StartedAt, ExitCode: row.ExitCode, FinishedAt: row.FinishedAt}
}

func (c *Client) commandRow(ctx context.Context, id, cmd string) (*database.Command, error) {
	if _, err := c.owned(id); err != nil {
		return nil, err
	}
	row, err := c.repo.WithContext(ctx).FindCommandByID(cmd)
	if err != nil {
		return nil, err
	}
	if row == nil || row.SandboxID != id {
		return nil, sandbox.ErrCommandNotFound
	}
	return row, nil
}

func (c *Client) recordResult(row *database.Command, result *gp.Result) error {
	if result == nil || result.Code < 0 || result.Code > 255 || result.FinishedAt <= 0 {
		return errors.New("invalid guest exit status")
	}
	finished := result.FinishedAt
	if now := time.Now().UnixMilli(); finished < row.StartedAt || finished > now {
		finished = now
	}
	if err := c.repo.UpdateCommandFinished(row.ID, result.Code, finished); err != nil {
		return err
	}
	row.ExitCode, row.FinishedAt = &result.Code, &finished
	return nil
}

func (c *Client) ExecCommand(ctx context.Context, id string, req runtimeio.ExecCommandRequest) (runtimeio.CommandDetail, error) {
	var zero runtimeio.CommandDetail
	process := sandbox.ProcessRequest(req)
	if err := gp.ValidateProcess(&process); err != nil {
		return zero, err
	}
	unlock, err := c.lifecycle.Lock(ctx, id)
	if err != nil {
		return zero, err
	}
	defer unlock()
	g, err := c.dialGuestLocked(ctx, id)
	if err != nil {
		return zero, err
	}
	return c.registerCommand(ctx, g, id, process)
}

func (c *Client) registerCommand(ctx context.Context, g *guestConn, id string, process sandbox.ProcessRequest) (runtimeio.CommandDetail, error) {
	var zero runtimeio.CommandDetail
	var token [20]byte
	rand.Read(token[:])
	args, _ := json.Marshal(process.Args)
	row := database.Command{ID: "cmd_" + hex.EncodeToString(token[:]), SandboxID: id, Name: process.Command, Args: string(args), Cwd: process.Cwd, StartedAt: time.Now().UnixMilli()}
	if err := c.repo.WithContext(ctx).SaveCommand(row); err != nil {
		_ = g.Close()
		return zero, err
	}
	reply, err := g.call(gp.Frame{Kind: "exec", ID: row.ID, Process: &process}, "started")
	if err != nil {
		_ = g.Close()
		// An explicit refusal precedes execution. Losing the socket does
		// not prove that the process failed or exited.
		if reply.Kind == "error" || reply.Kind == "invalid" || reply.Kind == "unsupported" {
			err = errors.Join(err, c.repo.UpdateCommandFinished(row.ID, 125, time.Now().UnixMilli()))
		}
		return zero, err
	}
	// Detach the completion observer from the HTTP request. On daemon restart
	// Get/Wait can reattach by the random ID in the agent's private table.
	g.stop()
	_ = g.SetDeadline(time.Time{})
	done := make(chan struct{})
	c.commands.Store(row.ID, done)
	go func(row database.Command) {
		defer g.Close()
		defer close(done)
		defer c.commands.Delete(row.ID)
		if f, err := receive(g, "exit"); err == nil {
			_ = c.recordResult(&row, f.Result)
		}
	}(row)
	return commandDetail(&row), nil
}

func (c *Client) GetCommand(ctx context.Context, id, cmd string) (runtimeio.CommandDetail, error) {
	row, err := c.commandRow(ctx, id, cmd)
	if err != nil {
		return runtimeio.CommandDetail{}, err
	}
	_, watching := c.commands.Load(cmd)
	if row.ExitCode == nil && !watching {
		g, err := c.dialGuest(ctx, id)
		if err != nil {
			return runtimeio.CommandDetail{}, err
		}
		defer g.Close()
		f, err := g.call(gp.Frame{Kind: "status", ID: cmd}, "status")
		if err != nil {
			return runtimeio.CommandDetail{}, err
		}
		if f.Result != nil {
			if err := c.recordResult(row, f.Result); err != nil {
				return runtimeio.CommandDetail{}, err
			}
		}
	}
	return commandDetail(row), nil
}

func (c *Client) ListCommands(ctx context.Context, id string, page *sandbox.CommandPage) ([]runtimeio.CommandDetail, *sandbox.CommandCursor, error) {
	if _, err := c.owned(id); err != nil {
		return nil, nil, err
	}
	rows, next, err := c.repo.WithContext(ctx).FindCommandPage(id, page)
	if err != nil {
		return nil, nil, err
	}
	// The guest only supplies results for previously registered local rows.
	// History remains readable when the VM is offline.
	var results map[string]gp.Result
	for _, row := range rows {
		if _, watching := c.commands.Load(row.ID); row.ExitCode != nil || watching {
			continue
		}
		if g, err := c.dialGuest(ctx, id); err == nil {
			reply, err := g.call(gp.Frame{Kind: "results"}, "results")
			_ = g.Close()
			if err == nil {
				results = reply.Results
			}
		}
		break
	}
	out := make([]runtimeio.CommandDetail, 0, len(rows))
	for _, row := range rows {
		if result, ok := results[row.ID]; ok && row.ExitCode == nil {
			if err := c.recordResult(&row, &result); err != nil {
				return nil, nil, err
			}
		}
		d := commandDetail(&row)
		_, watching := c.commands.Load(row.ID)
		d.Unobserved = row.ExitCode == nil && !watching
		out = append(out, d)
	}
	return out, next, ctx.Err()
}

func (c *Client) WaitCommand(ctx context.Context, id, cmd string) (runtimeio.CommandDetail, error) {
	var zero runtimeio.CommandDetail
	row, err := c.commandRow(ctx, id, cmd)
	if err != nil {
		return zero, err
	}
	if done, ok := c.commands.Load(cmd); ok && row.ExitCode == nil {
		select {
		case <-ctx.Done():
			return zero, ctx.Err()
		case <-done.(chan struct{}):
		}
		row, err = c.commandRow(ctx, id, cmd)
		if err != nil {
			return zero, err
		}
	}
	if row.ExitCode == nil {
		g, err := c.dialGuest(ctx, id)
		if err != nil {
			return zero, err
		}
		defer g.Close()
		_ = g.SetDeadline(time.Time{})
		f, err := g.call(gp.Frame{Kind: "wait", ID: cmd}, "exit")
		if err != nil {
			return zero, errors.Join(ctx.Err(), err)
		}
		if err := c.recordResult(row, f.Result); err != nil {
			return zero, err
		}
	}
	return commandDetail(row), nil
}

func (c *Client) KillCommand(ctx context.Context, id, cmd string, signal int) (runtimeio.CommandDetail, error) {
	var zero runtimeio.CommandDetail
	if signal < 1 || signal > 64 {
		return zero, sandbox.ErrInvalidInput
	}
	unlock, err := c.lifecycle.Lock(ctx, id)
	if err != nil {
		return zero, err
	}
	defer unlock()
	row, err := c.commandRow(ctx, id, cmd)
	if err != nil {
		return zero, err
	}
	if row.ExitCode != nil {
		return zero, sandbox.ErrCommandFinished
	}
	g, err := c.dialGuestLocked(ctx, id)
	if err != nil {
		return zero, err
	}
	defer g.Close()
	if _, err = g.call(gp.Frame{Kind: "kill", ID: cmd, Signal: signal}, "ok"); err != nil {
		return zero, err
	}
	return commandDetail(row), nil
}

func (c *Client) GetCommandLogs(ctx context.Context, id, cmd string) (runtimeio.CommandLogsResponse, error) {
	var zero runtimeio.CommandLogsResponse
	row, err := c.commandRow(ctx, id, cmd)
	if err != nil {
		return zero, err
	}
	g, err := c.dialGuest(ctx, id)
	if err != nil {
		return zero, err
	}
	defer g.Close()
	out, err := g.call(gp.Frame{Kind: "logs", ID: cmd}, "tail")
	if err != nil {
		return zero, err
	}
	stderr, err := receive(g, "tail")
	if err != nil {
		return zero, err
	}
	if row.ExitCode == nil && out.Result != nil {
		if err := c.recordResult(row, out.Result); err != nil {
			return zero, err
		}
	}
	return runtimeio.CommandLogsResponse{Stdout: string(out.Data), Stderr: string(stderr.Data), ExitCode: row.ExitCode}, nil
}

type guestLogReader struct {
	*guestConn
	stream string
	data   []byte
	eof    bool
}

func (r *guestLogReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if r.eof {
		return 0, io.EOF
	}
	if len(r.data) == 0 {
		f, err := gp.Read(r.guestConn)
		if errors.Is(err, io.EOF) {
			return 0, io.ErrUnexpectedEOF
		}
		if err != nil {
			return 0, err
		}
		if f.Kind == "end" {
			r.eof = true
			return 0, io.EOF
		}
		if err := f.Expect(r.stream); err != nil {
			return 0, err
		}
		if len(f.Data) == 0 {
			return 0, io.ErrNoProgress
		}
		r.data = f.Data
	}
	n := copy(p, r.data)
	r.data = r.data[n:]
	return n, nil
}

func (c *Client) StreamCommandLogs(ctx context.Context, id, cmd string) (io.ReadCloser, io.ReadCloser, error) {
	if _, err := c.commandRow(ctx, id, cmd); err != nil {
		return nil, nil, err
	}
	open := func(stream string) (io.ReadCloser, error) {
		g, err := c.dialGuest(ctx, id)
		if err != nil {
			return nil, err
		}
		if _, err := g.call(gp.Frame{Kind: stream, ID: cmd}, "stream"); err != nil {
			_ = g.Close()
			return nil, err
		}
		_ = g.SetDeadline(time.Time{})
		return &guestLogReader{guestConn: g, stream: stream}, nil
	}
	out, err := open("stdout")
	if err != nil {
		return nil, nil, err
	}
	stderr, err := open("stderr")
	if err != nil {
		_ = out.Close()
		return nil, nil, err
	}
	return out, stderr, nil
}
