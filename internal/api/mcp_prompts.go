package api

import (
	"context"
	"fmt"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func addMCPPrompts(server *mcp.Server) {
	server.AddPrompt(&mcp.Prompt{
		Name:        "sandbox_workflow",
		Title:       "Sandbox Workflow",
		Description: "Guidance prompt for creating a sandbox and running tasks safely",
		Arguments: []*mcp.PromptArgument{
			{Name: "goal", Description: "What the user wants to achieve", Required: true},
			{Name: "sandbox_id", Description: "Existing sandbox id, if already created"},
		},
	}, func(_ context.Context, req *mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
		goal := req.Params.Arguments["goal"]
		sandboxID := req.Params.Arguments["sandbox_id"]
		if sandboxID == "" {
			sandboxID = "<create_one_first>"
		}
		text := fmt.Sprintf(`You are using Opensbx over MCP.

Goal: %s
Sandbox ID: %s

Workflow:
1) If sandbox_id is missing, call sandbox_create with image/ports/timeout and requested security settings. Never relax a requested policy on failure.
2) Verify with sandbox_get or sandbox_list.
3) Run commands only inside the sandbox with command_exec.
4) For long processes (e.g., dev servers), use command_exec with wait=false and then command_logs / command_get.
5) For file edits, use file_read then file_write in the detected project directory.
6) Confirm result by reading logs and, if exposed, the sandbox URL.

Important:
- command_exec.env is an object map, e.g. {"NODE_ENV":"development"}.
- Most failures after creation are wrong cwd or missing script.
- Detect the correct working directory before running app-specific commands.
`, goal, sandboxID)
		return &mcp.GetPromptResult{
			Description: "Opensbx best-practice workflow",
			Messages: []*mcp.PromptMessage{{
				Role:    mcp.Role("user"),
				Content: &mcp.TextContent{Text: text},
			}},
		}, nil
	})
}

func mcpServerInstructions() string {
	return `Opensbx MCP exposes local runtime-neutral sandboxes backed by managed OCI images.

Recommended flow:
1) Create sandbox with sandbox_create.
2) Execute work inside it using command_exec.
3) Use command_get/command_logs for status/output.
4) Read/write files with file_read/file_write.

Important details:
- command_exec.env must be an object map (not an array).
- Always use the project directory as cwd (discover it first with file_list).
- Create does not run your app automatically; run the app command after creation.`
}
