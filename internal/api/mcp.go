package api

import (
	"context"
	"net/http"

	"opensbx/internal/sandbox"
	"opensbx/models"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// NewMCPHandler returns a streamable HTTP MCP handler mounted under /v1/mcp.
func NewMCPHandler(app sandbox.Application) http.Handler {
	d := &facade{app: app}
	server := mcp.NewServer(&mcp.Implementation{
		Name:    "opensbx",
		Version: "1.0.0",
	}, &mcp.ServerOptions{Instructions: mcpServerInstructions()})

	addMCPTools(server, d)
	addMCPContext(server, d)
	return mcp.NewStreamableHTTPHandler(func(_ *http.Request) *mcp.Server {
		return server
	}, &mcp.StreamableHTTPOptions{})
}

type noArgs struct{}

type sandboxIDArgs struct {
	ID string `json:"id" jsonschema:"sandbox id"`
}

type mcpStatus struct {
	Status string `json:"status"`
}

var (
	mcpRead     = &mcp.ToolAnnotations{ReadOnlyHint: true, DestructiveHint: new(false), OpenWorldHint: new(false)}
	mcpAdd      = &mcp.ToolAnnotations{DestructiveHint: new(false), OpenWorldHint: new(false)}
	mcpChange   = &mcp.ToolAnnotations{DestructiveHint: new(true), OpenWorldHint: new(false)}
	mcpExternal = &mcp.ToolAnnotations{DestructiveHint: new(true), OpenWorldHint: new(true)}
)

// Concrete output types let the SDK infer and validate outputSchema, and
// produce both structuredContent and the equivalent JSON text for older clients.
func addMCPTool[In, Out any](server *mcp.Server, name, description string, hints *mcp.ToolAnnotations, run func(context.Context, In) (Out, error)) {
	mcp.AddTool(server, &mcp.Tool{Name: name, Description: description, Annotations: hints},
		func(ctx context.Context, _ *mcp.CallToolRequest, args In) (*mcp.CallToolResult, Out, error) {
			out, err := run(ctx, args)
			return nil, out, err
		})
}

func addMCPTools(server *mcp.Server, d *facade) {
	server.AddReceivingMiddleware(mcpToolMiddleware)
	addMCPTool(server, "system_health", "Check selected local runtime health", mcpRead,
		func(ctx context.Context, _ noArgs) (mcpStatus, error) {
			return mcpStatus{"healthy"}, d.Ping(ctx)
		})
	addMCPTool(server, "system_capabilities", "Get runtime, isolation, security controls and feature availability", mcpRead,
		func(ctx context.Context, _ noArgs) (models.CapabilitiesResponse, error) {
			return d.capabilities(ctx)
		})
	addMCPTool(server, "system_events", "List the latest 128 runtime events including removed sandboxes", mcpRead,
		func(ctx context.Context, _ noArgs) (models.SandboxEvents, error) {
			batch, err := d.runtimeEvents(ctx, nil)
			return models.SandboxEvents{Events: eventDTOs(batch.Events)}, err
		})

	addMCPSandboxTools(server, d)
	addMCPCommandTools(server, d)
	addMCPFileTools(server, d)
	addMCPRunTool(server, d)
	addMCPTransferTools(server, d)
	addMCPImageTools(server, d)
	addMCPSnapshotTools(server, d)
	addMCPVolumeTools(server, d)
}
