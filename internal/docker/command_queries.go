package docker

import (
	"context"
	"encoding/json"
	"errors"
	"io"

	"opensbx/internal/database"
	"opensbx/internal/runtimeio"
	"opensbx/internal/sandbox"

	moby "github.com/moby/moby/client"
)

// GetCommand returns command details by ID.
func (c *Client) GetCommand(ctx context.Context, sandboxID, cmdID string) (runtimeio.CommandDetail, error) {
	dbCmd, err := c.repo.FindCommandByID(cmdID)
	if err != nil {
		return runtimeio.CommandDetail{}, err
	}
	if dbCmd == nil {
		return runtimeio.CommandDetail{}, sandbox.ErrCommandNotFound
	}
	if dbCmd.SandboxID != sandboxID {
		return runtimeio.CommandDetail{}, sandbox.ErrCommandNotFound
	}

	return c.dbCommandToDetail(*dbCmd)
}

func (c *Client) ListCommands(ctx context.Context, sandboxID string, page *sandbox.CommandPage) ([]runtimeio.CommandDetail, *sandbox.CommandCursor, error) {
	// Verify sandbox exists.
	if _, err := c.cli.ContainerInspect(ctx, sandboxID, moby.ContainerInspectOptions{}); err != nil {
		return nil, nil, wrapNotFound(err)
	}

	dbCmds, next, err := c.repo.WithContext(ctx).FindCommandPage(sandboxID, page)
	if err != nil {
		return nil, nil, err
	}

	details := make([]runtimeio.CommandDetail, 0, len(dbCmds))
	for _, cmd := range dbCmds {
		detail, err := c.dbCommandToDetail(cmd)
		if err != nil {
			return nil, nil, err
		}
		details = append(details, detail)
	}
	return details, next, nil
}

// StreamCommandLogs returns readers for stdout and stderr of a command.
func (c *Client) StreamCommandLogs(ctx context.Context, sandboxID, cmdID string) (io.ReadCloser, io.ReadCloser, error) {
	v, ok := c.commands.Load(cmdID)
	if !ok {
		return nil, nil, sandbox.ErrCommandNotFound
	}

	rc := v.(*runningCommand)
	if rc.sandboxID != sandboxID {
		return nil, nil, sandbox.ErrCommandNotFound
	}

	return rc.stdout.NewReader(), rc.stderr.NewReader(), nil
}

// GetCommandLogs returns a snapshot of stdout and stderr for a command without streaming.
func (c *Client) GetCommandLogs(ctx context.Context, sandboxID, cmdID string) (runtimeio.CommandLogsResponse, error) {
	v, ok := c.commands.Load(cmdID)
	if !ok {
		return runtimeio.CommandLogsResponse{}, sandbox.ErrCommandNotFound
	}

	rc := v.(*runningCommand)
	if rc.sandboxID != sandboxID {
		return runtimeio.CommandLogsResponse{}, sandbox.ErrCommandNotFound
	}

	rc.mu.Lock()
	if rc.streamErr != nil {
		err := rc.streamErr
		rc.mu.Unlock()
		return runtimeio.CommandLogsResponse{}, err
	}
	exitCode := (*int)(nil)
	if rc.finished {
		ec := rc.exitCode
		exitCode = &ec
	}
	rc.mu.Unlock()

	return runtimeio.CommandLogsResponse{
		Stdout:   string(rc.stdout.Bytes()),
		Stderr:   string(rc.stderr.Bytes()),
		ExitCode: exitCode,
	}, nil
}

// WaitCommand blocks until a command finishes and returns the updated detail.
func (c *Client) WaitCommand(ctx context.Context, sandboxID, cmdID string) (runtimeio.CommandDetail, error) {
	if v, ok := c.commands.Load(cmdID); ok {
		rc := v.(*runningCommand)
		if rc.sandboxID != sandboxID {
			return runtimeio.CommandDetail{}, sandbox.ErrCommandNotFound
		}
		select {
		case <-rc.done:
		case <-ctx.Done():
			return runtimeio.CommandDetail{}, ctx.Err()
		}
		rc.mu.Lock()
		streamErr := rc.streamErr
		rc.mu.Unlock()
		if streamErr != nil {
			return runtimeio.CommandDetail{}, streamErr
		}
	}

	detail, err := c.GetCommand(ctx, sandboxID, cmdID)
	if err == nil && detail.ExitCode == nil {
		return runtimeio.CommandDetail{}, errors.New("runtime: Docker command has no confirmed exit and is no longer observed")
	}
	return detail, err
}

// dbCommandToDetail reconstructs an adapter-local command record.
func (c *Client) dbCommandToDetail(cmd database.Command) (runtimeio.CommandDetail, error) {
	unobserved := cmd.ExitCode == nil
	if v, ok := c.commands.Load(cmd.ID); ok {
		rc := v.(*runningCommand)
		// A row read before a confirmed exit is an older observation of a
		// tracked command. Only an unconfirmed end can lose its observer.
		select {
		case <-rc.done:
			unobserved = unobserved && !rc.finished
		default:
			unobserved = false
		}
		rc.mu.Lock()
		err := rc.persistErr
		rc.mu.Unlock()
		if err != nil {
			return runtimeio.CommandDetail{}, err
		}
	}
	var args []string
	if cmd.Args != "" {
		json.Unmarshal([]byte(cmd.Args), &args)
	}

	return runtimeio.CommandDetail{
		ID:         cmd.ID,
		Name:       cmd.Name,
		Args:       args,
		Cwd:        cmd.Cwd,
		SandboxID:  cmd.SandboxID,
		ExitCode:   cmd.ExitCode,
		Unobserved: unobserved,
		StartedAt:  cmd.StartedAt,
		FinishedAt: cmd.FinishedAt,
	}, nil
}
