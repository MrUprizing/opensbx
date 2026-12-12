package api

import (
	"context"

	"opensbx/models"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type mcpFileWritten struct {
	Path   string `json:"path"`
	Status string `json:"status"`
}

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
		Path      string `json:"path,omitempty" jsonschema:"directory path (default /)"`
	}

	addMCPTool(server, "file_read", "Read a file in a sandbox", mcpRead,
		func(ctx context.Context, args fileReadArgs) (models.FileReadResponse, error) {
			if args.SandboxID == "" || args.Path == "" {
				return models.FileReadResponse{}, mcpInvalid("sandbox_id and path are required")
			}
			content, err := d.ReadFile(ctx, args.SandboxID, args.Path)
			return models.FileReadResponse{Path: args.Path, Content: content}, err
		})

	addMCPTool(server, "file_write", "Write a file in a sandbox", mcpChange,
		func(ctx context.Context, args fileWriteArgs) (mcpFileWritten, error) {
			if args.SandboxID == "" || args.Path == "" {
				return mcpFileWritten{}, mcpInvalid("sandbox_id and path are required")
			}
			return mcpFileWritten{args.Path, "written"}, d.WriteFile(ctx, args.SandboxID, args.Path, args.Content)
		})

	addMCPTool(server, "file_delete", "Delete a file or directory in a sandbox", mcpChange,
		func(ctx context.Context, args fileReadArgs) (mcpStatus, error) {
			if args.SandboxID == "" || args.Path == "" {
				return mcpStatus{}, mcpInvalid("sandbox_id and path are required")
			}
			return mcpStatus{"deleted"}, d.DeleteFile(ctx, args.SandboxID, args.Path)
		})

	addMCPTool(server, "file_list", "List directory content in a sandbox", mcpRead,
		func(ctx context.Context, args fileListArgs) (models.FileListResponse, error) {
			if args.SandboxID == "" {
				return models.FileListResponse{}, mcpInvalid("sandbox_id is required")
			}
			path := args.Path
			if path == "" {
				path = "/"
			}
			output, err := d.ListDir(ctx, args.SandboxID, path)
			return models.FileListResponse{Path: path, Output: output}, err
		})
}
