package api

import (
	"context"
	"encoding/json"
	"net/http"

	"opensbx/internal/sandbox"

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
	addMCPContext(server)
	return mcp.NewStreamableHTTPHandler(func(_ *http.Request) *mcp.Server {
		return server
	}, &mcp.StreamableHTTPOptions{})
}

type noArgs struct{}

type sandboxIDArgs struct {
	ID string `json:"id" jsonschema:"sandbox id"`
}

func addMCPTools(server *mcp.Server, d *facade) {
	mcp.AddTool(server, &mcp.Tool{Name: "system_health", Description: "Check selected local runtime health"},
		func(ctx context.Context, _ *mcp.CallToolRequest, _ noArgs) (*mcp.CallToolResult, any, error) {
			if err := d.Ping(ctx); err != nil {
				return nil, nil, err
			}
			return mcpJSON(map[string]any{"status": "healthy"})
		})

	addMCPSandboxTools(server, d)
	addMCPCommandTools(server, d)
	addMCPFileTools(server, d)
	addMCPRunTool(server, d)
	addMCPTransferTools(server, d)
	addMCPImageTools(server, d)
}

func mcpJSON(v any) (*mcp.CallToolResult, any, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return nil, nil, err
	}
	return &mcp.CallToolResult{
		Content: []mcp.Content{
			&mcp.TextContent{Text: string(b)},
		},
	}, nil, nil
}
