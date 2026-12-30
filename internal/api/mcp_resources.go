package api

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

var mcpResourceID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

func mcpJSONResource(uri string, value any, err error) (*mcp.ReadResourceResult, error) {
	if err != nil {
		safe := mcpError(err)
		if safe.Code == "NOT_FOUND" {
			return nil, mcp.ResourceNotFoundError(uri)
		}
		return nil, errors.New(safe.Message)
	}
	data, err := json.Marshal(value)
	if err != nil {
		return nil, errors.New("cannot encode resource")
	}
	return &mcp.ReadResourceResult{Contents: []*mcp.ResourceContents{{
		URI: uri, MIMEType: "application/json", Text: string(data),
	}}}, nil
}

func markdownResource(uri, text string) mcp.ResourceHandler {
	return func(_ context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
		if req.Params.URI != uri {
			return nil, mcp.ResourceNotFoundError(req.Params.URI)
		}
		return &mcp.ReadResourceResult{Contents: []*mcp.ResourceContents{{
			URI: uri, MIMEType: "text/markdown", Text: text,
		}}}, nil
	}
}

func addMCPContext(server *mcp.Server, d *facade) {
	server.AddResource(&mcp.Resource{
		Name: "system-capabilities", URI: "opensbx://system/capabilities", MIMEType: "application/json",
		Description: "Current runtime capabilities and minimum security profile",
	}, func(ctx context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		caps, err := d.capabilities(ctx)
		return mcpJSONResource(req.Params.URI, caps, err)
	})

	const prefix = "opensbx://sandboxes/"
	server.AddResourceTemplate(&mcp.ResourceTemplate{
		Name: "sandbox", URITemplate: prefix + "{id}", MIMEType: "application/json",
		Description: "Live sandbox details by public sandbox ID",
	}, func(ctx context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
		id, ok := strings.CutPrefix(req.Params.URI, prefix)
		if !ok || !mcpResourceID.MatchString(id) {
			return nil, mcp.ResourceNotFoundError(req.Params.URI)
		}
		detail, err := d.Inspect(ctx, id)
		return mcpJSONResource(req.Params.URI, detail, err)
	})

	const howItWorks = "opensbx://docs/how-it-works"
	server.AddResource(&mcp.Resource{
		Name:        "opensbx-how-it-works",
		Title:       "Opensbx MCP: How It Works",
		Description: "Operational model and best practices for using Opensbx tools",
		URI:         howItWorks,
		MIMEType:    "text/markdown",
	}, markdownResource(howItWorks, mcpHowItWorksDoc()))

	const quickstart = "opensbx://docs/quickstart"
	server.AddResource(&mcp.Resource{
		Name:        "opensbx-quickstart",
		Title:       "Opensbx MCP: Quickstart",
		Description: "Fast workflow and command templates for common tasks",
		URI:         quickstart,
		MIMEType:    "text/markdown",
	}, markdownResource(quickstart, mcpQuickstartDoc()))

	addMCPPrompts(server)
}

func mcpHowItWorksDoc() string {
	return `# Opensbx MCP: How It Works

Opensbx exposes tools to manage isolated local sandboxes.

## Core mental model
- Check system_capabilities before choosing isolation or snapshot features.
- ` + "`sandbox_run`" + ` runs one command in a disposable sandbox and returns its exit code and bounded UTF-8 output after cleanup.
- ` + "`sandbox_create`" + ` provisions a container. Use security.profile=restricted for offline, read-only execution with bounded /tmp, fewer privileges and a process limit. Use sandbox_get to inspect security and resources.
- ` + "`sandbox_ensure`" + ` requires name and image. Both create and ensure return action and sandbox; read the ID from sandbox.id.
- ` + "`sandbox_list`" + ` matches all supplied tags. ` + "`sandbox_set_tags`" + ` replaces the entire tag set; pass an empty object to clear it.
- ` + "`command_run`" + ` waits for a foreground command in an existing sandbox and returns exit_code, stdout and stderr (8 MiB combined).
- ` + "`command_exec`" + ` starts a tracked command for later inspection.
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
- Passing command env as an array instead of an object map. Sandbox creation uses KEY=VALUE strings.
- Automatically retrying a mutation after cancellation or an error. Inspect current state first.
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
