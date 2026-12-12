package api

import (
	"context"
	"fmt"

	"opensbx/models"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func addMCPFileTools(server *mcp.Server, d *facade) {
	type fileReadArgs struct {
		SandboxID string `json:"sandbox_id" jsonschema:"sandbox id"`
		Path      string `json:"path" jsonschema:"file path inside sandbox"`
	}

	type fileWriteArgs struct {
		SandboxID string `json:"sandbox_id" jsonschema:"sandbox id"`
		Path      string `json:"path" jsonschema:"file path inside sandbox"`
		Content   string `json:"content" jsonschema:"file content"`
	}

	type fileListArgs struct {
		SandboxID string `json:"sandbox_id" jsonschema:"sandbox id"`
		Path      string `json:"path" jsonschema:"directory path (default /)"`
	}

	mcp.AddTool(server, &mcp.Tool{Name: "file_read", Description: "Read a file in a sandbox"},
		func(ctx context.Context, _ *mcp.CallToolRequest, args fileReadArgs) (*mcp.CallToolResult, any, error) {
			if args.SandboxID == "" || args.Path == "" {
				return nil, nil, fmt.Errorf("sandbox_id and path are required")
			}
			content, err := d.ReadFile(ctx, args.SandboxID, args.Path)
			if err != nil {
				return nil, nil, err
			}
			return mcpJSON(models.FileReadResponse{Path: args.Path, Content: content})
		})

	mcp.AddTool(server, &mcp.Tool{Name: "file_write", Description: "Write a file in a sandbox"},
		func(ctx context.Context, _ *mcp.CallToolRequest, args fileWriteArgs) (*mcp.CallToolResult, any, error) {
			if args.SandboxID == "" || args.Path == "" {
				return nil, nil, fmt.Errorf("sandbox_id and path are required")
			}
			if err := d.WriteFile(ctx, args.SandboxID, args.Path, args.Content); err != nil {
				return nil, nil, err
			}
			return mcpJSON(map[string]string{"path": args.Path, "status": "written"})
		})

	mcp.AddTool(server, &mcp.Tool{Name: "file_delete", Description: "Delete a file or directory in a sandbox"},
		func(ctx context.Context, _ *mcp.CallToolRequest, args fileReadArgs) (*mcp.CallToolResult, any, error) {
			if args.SandboxID == "" || args.Path == "" {
				return nil, nil, fmt.Errorf("sandbox_id and path are required")
			}
			if err := d.DeleteFile(ctx, args.SandboxID, args.Path); err != nil {
				return nil, nil, err
			}
			return mcpJSON(map[string]string{"status": "deleted"})
		})

	mcp.AddTool(server, &mcp.Tool{Name: "file_list", Description: "List directory content in a sandbox"},
		func(ctx context.Context, _ *mcp.CallToolRequest, args fileListArgs) (*mcp.CallToolResult, any, error) {
			if args.SandboxID == "" {
				return nil, nil, fmt.Errorf("sandbox_id is required")
			}
			path := args.Path
			if path == "" {
				path = "/"
			}
			output, err := d.ListDir(ctx, args.SandboxID, path)
			if err != nil {
				return nil, nil, err
			}
			return mcpJSON(models.FileListResponse{Path: path, Output: output})
		})

}
