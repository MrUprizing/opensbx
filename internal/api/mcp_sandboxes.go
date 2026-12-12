package api

import (
	"context"
	"errors"
	"fmt"

	"opensbx/models"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func addMCPSandboxTools(server *mcp.Server, d *facade) {
	type sandboxCreateArgs struct {
		Security  *models.SecurityOptions `json:"security,omitempty" jsonschema:"Isolation profile and controls. Network none forbids published ports."`
		Image     string                  `json:"image" jsonschema:"managed OCI image (required), e.g. node:24"`
		Ports     []string                `json:"ports,omitempty" jsonschema:"container ports, e.g. [3000,8080/tcp]"`
		Timeout   int                     `json:"timeout,omitempty" jsonschema:"auto stop timeout in seconds (0 uses default)"`
		Resources *models.ResourceLimits  `json:"resources,omitempty" jsonschema:"resource limits"`
		Env       []string                `json:"env,omitempty" jsonschema:"environment vars as KEY=VALUE"`
	}

	type sandboxRenewArgs struct {
		ID      string `json:"id" jsonschema:"sandbox id"`
		Timeout int    `json:"timeout" jsonschema:"new timeout in seconds (>0)"`
	}

	mcp.AddTool(server, &mcp.Tool{Name: "sandbox_list", Description: "List all sandboxes"},
		func(ctx context.Context, _ *mcp.CallToolRequest, _ noArgs) (*mcp.CallToolResult, any, error) {
			items, err := d.List(ctx)
			if err != nil {
				return nil, nil, err
			}
			return mcpJSON(map[string]any{"sandboxes": items})
		})

	mcp.AddTool(server, &mcp.Tool{Name: "sandbox_create", Description: "Create a sandbox with optional compatible or restricted isolation, pids and storage_mib limits. Unsupported restrictions fail."},
		func(ctx context.Context, _ *mcp.CallToolRequest, args sandboxCreateArgs) (*mcp.CallToolResult, any, error) {
			if args.Image == "" {
				return nil, nil, fmt.Errorf("image is required")
			}
			if violation := checkCreateLimits(args.Timeout, args.Resources); violation != nil {
				return nil, nil, errors.New(violation.mcp)
			}

			resp, err := d.Create(ctx, models.CreateSandboxRequest{
				Security:  args.Security,
				Image:     args.Image,
				Ports:     args.Ports,
				Timeout:   args.Timeout,
				Resources: args.Resources,
				Env:       args.Env,
			})
			if err != nil {
				return nil, nil, err
			}
			return mcpJSON(resp)
		})

	mcp.AddTool(server, &mcp.Tool{Name: "sandbox_get", Description: "Get sandbox details"},
		func(ctx context.Context, _ *mcp.CallToolRequest, args sandboxIDArgs) (*mcp.CallToolResult, any, error) {
			if args.ID == "" {
				return nil, nil, fmt.Errorf("id is required")
			}
			resp, err := d.Inspect(ctx, args.ID)
			if err != nil {
				return nil, nil, err
			}
			return mcpJSON(resp)
		})

	mcp.AddTool(server, &mcp.Tool{Name: "sandbox_delete", Description: "Delete a sandbox"},
		func(ctx context.Context, _ *mcp.CallToolRequest, args sandboxIDArgs) (*mcp.CallToolResult, any, error) {
			if args.ID == "" {
				return nil, nil, fmt.Errorf("id is required")
			}
			if err := d.Remove(ctx, args.ID); err != nil {
				return nil, nil, err
			}
			return mcpJSON(map[string]string{"status": "deleted"})
		})

	mcp.AddTool(server, &mcp.Tool{Name: "sandbox_start", Description: "Start a sandbox"},
		func(ctx context.Context, _ *mcp.CallToolRequest, args sandboxIDArgs) (*mcp.CallToolResult, any, error) {
			if args.ID == "" {
				return nil, nil, fmt.Errorf("id is required")
			}
			resp, err := d.Start(ctx, args.ID)
			if err != nil {
				return nil, nil, err
			}
			return mcpJSON(resp)
		})

	mcp.AddTool(server, &mcp.Tool{Name: "sandbox_stop", Description: "Stop a sandbox"},
		func(ctx context.Context, _ *mcp.CallToolRequest, args sandboxIDArgs) (*mcp.CallToolResult, any, error) {
			if args.ID == "" {
				return nil, nil, fmt.Errorf("id is required")
			}
			if err := d.Stop(ctx, args.ID); err != nil {
				return nil, nil, err
			}
			return mcpJSON(map[string]string{"status": "stopped"})
		})

	mcp.AddTool(server, &mcp.Tool{Name: "sandbox_restart", Description: "Restart a sandbox"},
		func(ctx context.Context, _ *mcp.CallToolRequest, args sandboxIDArgs) (*mcp.CallToolResult, any, error) {
			if args.ID == "" {
				return nil, nil, fmt.Errorf("id is required")
			}
			resp, err := d.Restart(ctx, args.ID)
			if err != nil {
				return nil, nil, err
			}
			return mcpJSON(resp)
		})

	mcp.AddTool(server, &mcp.Tool{Name: "sandbox_pause", Description: "Pause a sandbox"},
		func(ctx context.Context, _ *mcp.CallToolRequest, args sandboxIDArgs) (*mcp.CallToolResult, any, error) {
			if args.ID == "" {
				return nil, nil, fmt.Errorf("id is required")
			}
			if err := d.Pause(ctx, args.ID); err != nil {
				return nil, nil, err
			}
			return mcpJSON(map[string]string{"status": "paused"})
		})

	mcp.AddTool(server, &mcp.Tool{Name: "sandbox_resume", Description: "Resume a sandbox"},
		func(ctx context.Context, _ *mcp.CallToolRequest, args sandboxIDArgs) (*mcp.CallToolResult, any, error) {
			if args.ID == "" {
				return nil, nil, fmt.Errorf("id is required")
			}
			if err := d.Resume(ctx, args.ID); err != nil {
				return nil, nil, err
			}
			return mcpJSON(map[string]string{"status": "resumed"})
		})

	mcp.AddTool(server, &mcp.Tool{Name: "sandbox_renew_expiration", Description: "Renew sandbox expiration"},
		func(ctx context.Context, _ *mcp.CallToolRequest, args sandboxRenewArgs) (*mcp.CallToolResult, any, error) {
			if args.ID == "" {
				return nil, nil, fmt.Errorf("id is required")
			}
			if args.Timeout <= 0 {
				return nil, nil, fmt.Errorf("timeout must be > 0")
			}
			if err := d.RenewExpiration(ctx, args.ID, args.Timeout); err != nil {
				return nil, nil, err
			}
			return mcpJSON(models.RenewExpirationResponse{Status: "renewed", Timeout: args.Timeout})
		})

	mcp.AddTool(server, &mcp.Tool{Name: "sandbox_stats", Description: "Get sandbox resource stats"},
		func(ctx context.Context, _ *mcp.CallToolRequest, args sandboxIDArgs) (*mcp.CallToolResult, any, error) {
			if args.ID == "" {
				return nil, nil, fmt.Errorf("id is required")
			}
			stats, err := d.Stats(ctx, args.ID)
			if err != nil {
				return nil, nil, err
			}
			return mcpJSON(stats)
		})

	mcp.AddTool(server, &mcp.Tool{Name: "sandbox_network_get", Description: "Get sandbox proxy routing network"},
		func(ctx context.Context, _ *mcp.CallToolRequest, args sandboxIDArgs) (*mcp.CallToolResult, any, error) {
			if args.ID == "" {
				return nil, nil, fmt.Errorf("id is required")
			}
			network, err := d.GetNetwork(ctx, args.ID)
			if err != nil {
				return nil, nil, err
			}
			return mcpJSON(network)
		})

}
