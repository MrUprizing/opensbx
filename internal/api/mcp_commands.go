package api

import (
	"bytes"
	"context"
	"sync"
	"unicode/utf8"

	"opensbx/internal/sandbox"
	"opensbx/models"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type commandRunArgs struct {
	SandboxID string            `json:"sandbox_id" jsonschema:"sandbox id"`
	Command   string            `json:"command" jsonschema:"command name, e.g. npm"`
	Args      []string          `json:"args,omitempty" jsonschema:"command arguments"`
	Cwd       string            `json:"cwd,omitempty" jsonschema:"working directory"`
	Env       map[string]string `json:"env,omitempty" jsonschema:"env vars as object, e.g. {\"NODE_ENV\":\"development\"}"`
}

func (a commandRunArgs) request() (models.ExecCommandRequest, error) {
	if a.SandboxID == "" || a.Command == "" {
		return models.ExecCommandRequest{}, mcpInvalid("sandbox_id and command are required")
	}
	return models.ExecCommandRequest{Command: a.Command, Args: a.Args, Cwd: a.Cwd, Env: a.Env}, nil
}

func addMCPCommandTools(server *mcp.Server, d *facade) {
	type commandExecArgs struct {
		commandRunArgs
		Wait bool `json:"wait,omitempty" jsonschema:"wait until command finishes"`
	}

	type commandIDArgs struct {
		SandboxID string `json:"sandbox_id" jsonschema:"sandbox id"`
		CommandID string `json:"command_id" jsonschema:"command id"`
	}

	type commandListArgs struct {
		ID     string  `json:"id" jsonschema:"sandbox id"`
		Limit  *int    `json:"limit,omitempty" jsonschema:"Page size from 1 to 200. Use 50 for the first page."`
		Cursor *string `json:"cursor,omitempty" jsonschema:"Continue from next_cursor for this sandbox. Defaults to 50 commands when limit is omitted."`
	}

	type commandGetArgs struct {
		commandIDArgs
		Wait bool `json:"wait,omitempty" jsonschema:"wait until command finishes"`
	}

	type commandKillArgs struct {
		commandIDArgs
		Signal int `json:"signal" jsonschema:"posix signal number"`
	}

	addMCPTool(server, "command_run", "Run once in an existing running sandbox. Wait for exit_code and UTF-8 stdout/stderr (8 MiB combined). Do not retry automatically.", mcpExternal,
		func(ctx context.Context, args commandRunArgs) (models.RunResult, error) {
			req, err := args.request()
			if err != nil {
				return models.RunResult{}, err
			}
			return runMCPCommand(ctx, d, args.SandboxID, req, nil)
		})

	addMCPTool(server, "command_exec", "Execute a tracked command in a sandbox", mcpExternal,
		func(ctx context.Context, args commandExecArgs) (models.CommandResponse, error) {
			req, err := args.request()
			if err != nil {
				return models.CommandResponse{}, err
			}
			cmd, err := d.ExecCommand(ctx, args.SandboxID, req)
			if err == nil && args.Wait {
				cmd, err = d.WaitCommand(ctx, args.SandboxID, cmd.ID)
			}
			return models.CommandResponse{Command: cmd}, err
		})

	listSchema, err := jsonschema.For[commandListArgs](nil)
	if err != nil {
		panic(err)
	}
	limit := listSchema.Properties["limit"]
	limit.Minimum = new(1.0)
	limit.Maximum = new(float64(sandbox.MaxCommandPageSize))
	mcp.AddTool(server, &mcp.Tool{
		Name:        "command_list",
		Description: "List commands oldest first. Prefer a limit and follow next_cursor; omitting both parameters returns all commands.",
		Annotations: mcpRead,
		InputSchema: listSchema,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, args commandListArgs) (*mcp.CallToolResult, models.CommandListResponse, error) {
		if args.ID == "" {
			return nil, models.CommandListResponse{}, mcpInvalid("id is required")
		}
		out, err := d.ListCommands(ctx, args.ID, args.Limit, args.Cursor)
		return nil, out, err
	})

	addMCPTool(server, "command_get", "Get command status", mcpRead,
		func(ctx context.Context, args commandGetArgs) (models.CommandResponse, error) {
			if args.SandboxID == "" || args.CommandID == "" {
				return models.CommandResponse{}, mcpInvalid("sandbox_id and command_id are required")
			}
			get := d.GetCommand
			if args.Wait {
				get = d.WaitCommand
			}
			cmd, err := get(ctx, args.SandboxID, args.CommandID)
			return models.CommandResponse{Command: cmd}, err
		})

	addMCPTool(server, "command_kill", "Kill a running command", mcpChange,
		func(ctx context.Context, args commandKillArgs) (models.CommandResponse, error) {
			if args.SandboxID == "" || args.CommandID == "" {
				return models.CommandResponse{}, mcpInvalid("sandbox_id and command_id are required")
			}
			if args.Signal == 0 {
				return models.CommandResponse{}, mcpInvalid("signal is required")
			}
			cmd, err := d.KillCommand(ctx, args.SandboxID, args.CommandID, args.Signal)
			return models.CommandResponse{Command: cmd}, err
		})

	addMCPTool(server, "command_logs", "Get command logs snapshot", mcpRead,
		func(ctx context.Context, args commandIDArgs) (models.CommandLogsResponse, error) {
			if args.SandboxID == "" || args.CommandID == "" {
				return models.CommandLogsResponse{}, mcpInvalid("sandbox_id and command_id are required")
			}
			return d.GetCommandLogs(ctx, args.SandboxID, args.CommandID)
		})
}

const maxMCPRunBytes = 8 << 20

func runMCPCommand(ctx context.Context, d *facade, id string, req models.ExecCommandRequest, create *models.CreateSandboxRequest) (models.RunResult, error) {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	var stdout, stderr bytes.Buffer
	var mu sync.Mutex
	// Both streams may write concurrently. Cancel the session on overflow,
	// even when the runtime only reports cancellation or swallows Write errors.
	capture := func(channel string, data []byte) error {
		mu.Lock()
		defer mu.Unlock()
		if err := context.Cause(ctx); err != nil {
			return err
		}
		if len(data) > maxMCPRunBytes-stdout.Len()-stderr.Len() {
			cancel(errMCPOutputLimit)
			return errMCPOutputLimit
		}
		if channel == "stdout" {
			stdout.Write(data)
		} else {
			stderr.Write(data)
		}
		return nil
	}
	code, err := d.executeSession(ctx, id, req, create, sandbox.Session{
		Out: runWriter{"stdout", capture}, Err: runWriter{"stderr", capture},
	})
	if cause := context.Cause(ctx); cause != nil {
		return models.RunResult{}, cause
	}
	if err != nil {
		return models.RunResult{}, err
	}
	if code < 0 || code > 255 {
		return models.RunResult{}, errMCPExit
	}
	if !utf8.Valid(stdout.Bytes()) || !utf8.Valid(stderr.Bytes()) {
		return models.RunResult{}, errCommandEncoding
	}
	return models.RunResult{ExitCode: code, Stdout: stdout.String(), Stderr: stderr.String()}, nil
}
