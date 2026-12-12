package api

import (
	"context"
	"fmt"

	"opensbx/models"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func addMCPImageTools(server *mcp.Server, d *facade) {
	type imageIDArgs struct {
		ID string `json:"id" jsonschema:"image id or name:tag"`
	}

	type imagePullArgs struct {
		Image string `json:"image" jsonschema:"image name with tag"`
	}

	type imageDeleteArgs struct {
		ID    string `json:"id" jsonschema:"image id or name:tag"`
		Force bool   `json:"force,omitempty" jsonschema:"ignore a missing catalog reference; never delete native images or pinned blobs"`
	}

	mcp.AddTool(server, &mcp.Tool{Name: "image_list", Description: "List OpenSBX-managed OCI images"},
		func(ctx context.Context, _ *mcp.CallToolRequest, _ noArgs) (*mcp.CallToolResult, any, error) {
			images, err := d.ListImages(ctx)
			if err != nil {
				return nil, nil, err
			}
			return mcpJSON(map[string]any{"images": images})
		})

	mcp.AddTool(server, &mcp.Tool{Name: "image_get", Description: "Inspect a managed OCI image; ID is the source root descriptor digest"},
		func(ctx context.Context, _ *mcp.CallToolRequest, args imageIDArgs) (*mcp.CallToolResult, any, error) {
			if args.ID == "" {
				return nil, nil, fmt.Errorf("id is required")
			}
			image, err := d.InspectImage(ctx, args.ID)
			if err != nil {
				return nil, nil, err
			}
			return mcpJSON(image)
		})

	mcp.AddTool(server, &mcp.Tool{Name: "image_pull", Description: "Explicitly prepare the selected runtime platform from a registry in the common OCI store"},
		func(ctx context.Context, _ *mcp.CallToolRequest, args imagePullArgs) (*mcp.CallToolResult, any, error) {
			if args.Image == "" {
				return nil, nil, fmt.Errorf("image is required")
			}
			if err := d.PullImage(ctx, args.Image); err != nil {
				return nil, nil, err
			}
			return mcpJSON(models.ImagePullResponse{Status: "pulled", Image: args.Image})
		})

	mcp.AddTool(server, &mcp.Tool{Name: "image_delete", Description: "Unreference a managed image without deleting native images, sandboxes or pinned blobs"},
		func(ctx context.Context, _ *mcp.CallToolRequest, args imageDeleteArgs) (*mcp.CallToolResult, any, error) {
			if args.ID == "" {
				return nil, nil, fmt.Errorf("id is required")
			}
			if err := d.RemoveImage(ctx, args.ID, args.Force); err != nil {
				return nil, nil, err
			}
			return mcpJSON(map[string]string{"status": "deleted"})
		})
}
