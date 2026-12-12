package api

import (
	"context"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func addMCPContext(server *mcp.Server) {
	server.AddResource(&mcp.Resource{
		Name:        "opensbx-how-it-works",
		Title:       "Opensbx MCP: How It Works",
		Description: "Operational model and best practices for using Opensbx tools",
		URI:         "opensbx://docs/how-it-works",
		MIMEType:    "text/markdown",
	}, func(_ context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
		if req.Params.URI != "opensbx://docs/how-it-works" {
			return nil, mcp.ResourceNotFoundError(req.Params.URI)
		}
		return &mcp.ReadResourceResult{Contents: []*mcp.ResourceContents{{
			URI:      req.Params.URI,
			MIMEType: "text/markdown",
			Text:     mcpHowItWorksDoc(),
		}}}, nil
	})

	server.AddResource(&mcp.Resource{
		Name:        "opensbx-quickstart",
		Title:       "Opensbx MCP: Quickstart",
		Description: "Fast workflow and command templates for common tasks",
		URI:         "opensbx://docs/quickstart",
		MIMEType:    "text/markdown",
	}, func(_ context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
		if req.Params.URI != "opensbx://docs/quickstart" {
			return nil, mcp.ResourceNotFoundError(req.Params.URI)
		}
		return &mcp.ReadResourceResult{Contents: []*mcp.ResourceContents{{
			URI:      req.Params.URI,
			MIMEType: "text/markdown",
			Text:     mcpQuickstartDoc(),
		}}}, nil
	})

	addMCPPrompts(server)
}

func mcpHowItWorksDoc() string {
	return `# Opensbx MCP: How It Works

Opensbx exposes tools to manage isolated local sandboxes.

## Core mental model
- ` + "`sandbox_run`" + ` runs one command in a disposable sandbox and returns its exit code and bounded UTF-8 output after cleanup.
- ` + "`sandbox_create`" + ` provisions a container. Use security.profile=restricted for offline, read-only execution with bounded /tmp, fewer privileges and a process limit. Use sandbox_get to inspect security and resources.
- ` + "`command_exec`" + ` runs processes inside that container.
- ` + "`file_read`" + ` / ` + "`file_write`" + ` edits files in the container filesystem.
- ` + "`file_push`" + ` writes base64 binary or tar to a new guest path. ` + "`file_pull`" + ` returns base64 tar. Use CLI transfers for larger payloads.
- ` + "`sandbox_delete`" + ` destroys the environment.

## Typical workflow
1. Create sandbox with the right image.
2. Identify the correct project directory (for example by listing ` + "`/`" + `, then likely app folders).
3. Run command (` + "`bun run dev`" + `, ` + "`npm run dev`" + `, tests, etc.) with ` + "`command_exec`" + `.
4. Inspect output with ` + "`command_logs`" + `.
5. Modify files and rerun checks.

## Frequent mistakes
- Running commands in ` + "`/`" + ` instead of project directory.
- Passing ` + "`env`" + ` as array instead of object map.
- Assuming create auto-starts your app.
`
}

func mcpQuickstartDoc() string {
	return `# Opensbx MCP Quickstart

## Start project app
1. ` + "`sandbox_create`" + ` with your image.
2. Discover project directory with ` + "`file_list`" + ` on ` + "`/`" + ` and candidate folders.
3. ` + "`command_exec`" + ` with:
   - ` + "`cwd`" + `: ` + "`<project_dir>`" + `
   - ` + "`command`" + `: ` + "`bun`" + `
   - ` + "`args`" + `: [` + "`run`" + `, ` + "`dev`" + `]
   - ` + "`wait`" + `: false
4. ` + "`command_logs`" + ` to verify ready status.

## Edit a file safely
1. Locate file with ` + "`file_list`" + `.
2. Read current content with ` + "`file_read`" + `.
3. Write updated content with ` + "`file_write`" + `.
4. Re-run command or check logs for validation.
`
}
