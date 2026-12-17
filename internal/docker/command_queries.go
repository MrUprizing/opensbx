package docker

import (
	"context"
	"encoding/json"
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

	return c.dbCommandToDetail(*dbCmd), nil
}

// ListCommands returns all commands for a sandbox.
func (c *Client) ListCommands(ctx context.Context, sandboxID string) ([]runtimeio.CommandDetail, error) {
	// Verify sandbox exists.
	if _, err := c.cli.ContainerInspect(ctx, sandboxID, moby.ContainerInspectOptions{}); err != nil {
		return nil, wrapNotFound(err)
	}

	dbCmds, err := c.repo.FindCommandsBySandbox(sandboxID)
	if err != nil {
		return nil, err
	}

	details := make([]runtimeio.CommandDetail, 0, len(dbCmds))
	for _, cmd := range dbCmds {
		details = append(details, c.dbCommandToDetail(cmd))
	}
	return details, nil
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
	v, ok := c.commands.Load(cmdID)
	if !ok {
		// Already finished and cleaned up, or doesn't exist.
		return c.GetCommand(ctx, sandboxID, cmdID)
	}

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

	return c.GetCommand(ctx, sandboxID, cmdID)
}

// dbCommandToDetail reconstructs an adapter-local command record.
func (c *Client) dbCommandToDetail(cmd database.Command) runtimeio.CommandDetail {
	var args []string
	if cmd.Args != "" {
		json.Unmarshal([]byte(cmd.Args), &args)
	}

	detail := runtimeio.CommandDetail{
		ID:         cmd.ID,
		Name:       cmd.Name,
		Args:       args,
		Cwd:        cmd.Cwd,
		SandboxID:  cmd.SandboxID,
		ExitCode:   cmd.ExitCode,
		StartedAt:  cmd.StartedAt,
		FinishedAt: cmd.FinishedAt,
	}

	// If the command is still running in memory, check live state.
	if v, ok := c.commands.Load(cmd.ID); ok {
		rc := v.(*runningCommand)
		rc.mu.Lock()
		if rc.finished {
			ec := rc.exitCode
			detail.ExitCode = &ec
		}
		rc.mu.Unlock()
	}

	return detail
}
