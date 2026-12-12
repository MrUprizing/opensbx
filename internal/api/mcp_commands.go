package api

import (
	"context"
	"fmt"

	"opensbx/models"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func addMCPCommandTools(server *mcp.Server, d *facade) {
	type commandExecArgs struct {
		SandboxID string            `json:"sandbox_id" jsonschema:"sandbox id"`
		Command   string            `json:"command" jsonschema:"command name, e.g. npm"`
		Args      []string          `json:"args,omitempty" jsonschema:"command arguments"`
		Cwd       string            `json:"cwd,omitempty" jsonschema:"working directory"`
		Env       map[string]string `json:"env,omitempty" jsonschema:"env vars as object, e.g. {\"NODE_ENV\":\"development\"}"`
		Wait      bool              `json:"wait,omitempty" jsonschema:"wait until command finishes"`
	}

	type commandGetArgs struct {
		SandboxID string `json:"sandbox_id" jsonschema:"sandbox id"`
		CommandID string `json:"command_id" jsonschema:"command id"`
		Wait      bool   `json:"wait,omitempty" jsonschema:"wait until command finishes"`
	}

	type commandIDArgs struct {
		SandboxID string `json:"sandbox_id" jsonschema:"sandbox id"`
		CommandID string `json:"command_id" jsonschema:"command id"`
	}

	type commandKillArgs struct {
		SandboxID string `json:"sandbox_id" jsonschema:"sandbox id"`
		CommandID string `json:"command_id" jsonschema:"command id"`
		Signal    int    `json:"signal" jsonschema:"posix signal number"`
	}

	mcp.AddTool(server, &mcp.Tool{Name: "command_exec", Description: "Execute a command in a sandbox"},
		func(ctx context.Context, _ *mcp.CallToolRequest, args commandExecArgs) (*mcp.CallToolResult, any, error) {
			if args.SandboxID == "" {
				return nil, nil, fmt.Errorf("sandbox_id is required")
			}
			if args.Command == "" {
				return nil, nil, fmt.Errorf("command is required")
			}
			cmd, err := d.ExecCommand(ctx, args.SandboxID, models.ExecCommandRequest{
				Command: args.Command,
				Args:    args.Args,
				Cwd:     args.Cwd,
				Env:     args.Env,
			})
			if err != nil {
				return nil, nil, err
			}
			if args.Wait {
				cmd, err = d.WaitCommand(ctx, args.SandboxID, cmd.ID)
				if err != nil {
					return nil, nil, err
				}
			}
			return mcpJSON(models.CommandResponse{Command: cmd})
		})

	mcp.AddTool(server, &mcp.Tool{Name: "command_list", Description: "List commands for a sandbox"},
		func(ctx context.Context, _ *mcp.CallToolRequest, args sandboxIDArgs) (*mcp.CallToolResult, any, error) {
			if args.ID == "" {
				return nil, nil, fmt.Errorf("id is required")
			}
			items, err := d.ListCommands(ctx, args.ID)
			if err != nil {
				return nil, nil, err
			}
			return mcpJSON(models.CommandListResponse{Commands: items})
		})

	mcp.AddTool(server, &mcp.Tool{Name: "command_get", Description: "Get command status"},
		func(ctx context.Context, _ *mcp.CallToolRequest, args commandGetArgs) (*mcp.CallToolResult, any, error) {
			if args.SandboxID == "" || args.CommandID == "" {
				return nil, nil, fmt.Errorf("sandbox_id and command_id are required")
			}
			var (
				cmd models.CommandDetail
				err error
			)
			if args.Wait {
				cmd, err = d.WaitCommand(ctx, args.SandboxID, args.CommandID)
			} else {
				cmd, err = d.GetCommand(ctx, args.SandboxID, args.CommandID)
			}
			if err != nil {
				return nil, nil, err
			}
			return mcpJSON(models.CommandResponse{Command: cmd})
		})

	mcp.AddTool(server, &mcp.Tool{Name: "command_kill", Description: "Kill a running command"},
		func(ctx context.Context, _ *mcp.CallToolRequest, args commandKillArgs) (*mcp.CallToolResult, any, error) {
			if args.SandboxID == "" || args.CommandID == "" {
				return nil, nil, fmt.Errorf("sandbox_id and command_id are required")
			}
			if args.Signal == 0 {
				return nil, nil, fmt.Errorf("signal is required")
			}
			cmd, err := d.KillCommand(ctx, args.SandboxID, args.CommandID, args.Signal)
			if err != nil {
				return nil, nil, err
			}
			return mcpJSON(models.CommandResponse{Command: cmd})
		})

	mcp.AddTool(server, &mcp.Tool{Name: "command_logs", Description: "Get command logs snapshot"},
		func(ctx context.Context, _ *mcp.CallToolRequest, args commandIDArgs) (*mcp.CallToolResult, any, error) {
			if args.SandboxID == "" || args.CommandID == "" {
				return nil, nil, fmt.Errorf("sandbox_id and command_id are required")
			}
			logs, err := d.GetCommandLogs(ctx, args.SandboxID, args.CommandID)
			if err != nil {
				return nil, nil, err
			}
			return mcpJSON(logs)
		})

}
