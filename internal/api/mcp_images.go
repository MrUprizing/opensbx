package api

import (
	"context"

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

	type imageList struct {
		Images []models.ImageSummary `json:"images"`
	}
	addMCPTool(server, "image_list", "List OpenSBX-managed OCI images", mcpRead,
		func(ctx context.Context, _ noArgs) (imageList, error) {
			images, err := d.ListImages(ctx)
			return imageList{images}, err
		})

	addMCPTool(server, "image_get", "Inspect a managed OCI image; ID is the source root descriptor digest", mcpRead,
		func(ctx context.Context, args imageIDArgs) (models.ImageDetail, error) {
			if args.ID == "" {
				return models.ImageDetail{}, mcpInvalid("id is required")
			}
			return d.InspectImage(ctx, args.ID)
		})

	addMCPTool(server, "image_pull", "Explicitly prepare the selected runtime platform from a registry in the common OCI store", mcpExternal,
		func(ctx context.Context, args imagePullArgs) (models.ImagePullResponse, error) {
			if args.Image == "" {
				return models.ImagePullResponse{}, mcpInvalid("image is required")
			}
			return models.ImagePullResponse{Status: "pulled", Image: args.Image}, d.PullImage(ctx, args.Image)
		})

	addMCPTool(server, "image_delete", "Unreference a managed image without deleting native images, sandboxes or pinned blobs", mcpChange,
		func(ctx context.Context, args imageDeleteArgs) (mcpStatus, error) {
			if args.ID == "" {
				return mcpStatus{}, mcpInvalid("id is required")
			}
			return mcpStatus{"deleted"}, d.RemoveImage(ctx, args.ID, args.Force)
		})
}
