package api

import (
	"context"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"opensbx/models"
)

func addMCPVolumeTools(server *mcp.Server, d *facade) {
	type volumeRef struct {
		ID string `json:"id" jsonschema:"volume id or exact name"`
	}
	type versionRef struct {
		ID      string `json:"id" jsonschema:"volume id or exact name"`
		Version string `json:"version" jsonschema:"version id or exact name"`
	}
	type versionCreate struct {
		ID   string `json:"id" jsonschema:"volume id or exact name"`
		Name string `json:"name"`
	}
	type volumeList struct {
		Volumes []models.Volume `json:"volumes"`
	}
	type versionList struct {
		Versions []models.Volume `json:"versions"`
	}
	addMCPTool(server, "volume_create", "Create persistent storage. An explicit size_mib must be enforceable.", mcpAdd,
		func(ctx context.Context, args models.CreateVolumeRequest) (models.Volume, error) {
			return d.createVolume(ctx, "", args)
		})
	addMCPTool(server, "volume_list", "List managed volumes on this runtime", mcpRead,
		func(ctx context.Context, _ noArgs) (volumeList, error) {
			vs, err := d.listVolumes(ctx, "")
			return volumeList{vs}, err
		})
	addMCPTool(server, "volume_get", "Inspect a volume and its attachments", mcpRead,
		func(ctx context.Context, args volumeRef) (models.Volume, error) { return d.getVolume(ctx, "", args.ID) })
	addMCPTool(server, "volume_delete", "Permanently delete a volume without attachments or versions", mcpChange,
		func(ctx context.Context, args volumeRef) (mcpStatus, error) {
			return mcpStatus{"deleted"}, d.deleteVolume(ctx, "", args.ID)
		})
	addMCPTool(server, "volume_version_create", "Copy a volume with no active writer into an immutable version", mcpAdd,
		func(ctx context.Context, args versionCreate) (models.Volume, error) {
			if args.ID == "" {
				return models.Volume{}, mcpInvalid("volume id is required")
			}
			return d.createVolume(ctx, args.ID, models.CreateVolumeRequest{Name: args.Name})
		})
	addMCPTool(server, "volume_version_list", "List immutable versions of a volume", mcpRead,
		func(ctx context.Context, args volumeRef) (versionList, error) {
			if args.ID == "" {
				return versionList{}, mcpInvalid("volume id is required")
			}
			vs, err := d.listVolumes(ctx, args.ID)
			return versionList{vs}, err
		})
	addMCPTool(server, "volume_version_get", "Inspect an immutable volume version", mcpRead,
		func(ctx context.Context, args versionRef) (models.Volume, error) {
			if args.ID == "" {
				return models.Volume{}, mcpInvalid("volume id is required")
			}
			return d.getVolume(ctx, args.ID, args.Version)
		})
	addMCPTool(server, "volume_version_delete", "Permanently delete an unused volume version", mcpChange,
		func(ctx context.Context, args versionRef) (mcpStatus, error) {
			if args.ID == "" {
				return mcpStatus{}, mcpInvalid("volume id is required")
			}
			return mcpStatus{"deleted"}, d.deleteVolume(ctx, args.ID, args.Version)
		})
}
