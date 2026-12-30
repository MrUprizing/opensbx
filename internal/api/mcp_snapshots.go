package api

import (
	"context"
	"strings"

	"opensbx/models"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func addMCPSnapshotTools(server *mcp.Server, d *facade) {
	type captureArgs struct {
		SandboxID string `json:"sandbox_id" jsonschema:"stopped sandbox id"`
		Name      string `json:"name,omitempty" jsonschema:"unique optional snapshot name"`
	}
	type snapshotRef struct {
		ID string `json:"id" jsonschema:"snapshot id or exact name"`
	}
	type snapshotList struct {
		Snapshots []models.Snapshot `json:"snapshots"`
	}
	type restoreArgs struct {
		ID string `json:"id" jsonschema:"source id"`
		models.RestoreRequest
	}
	addMCPTool(server, "snapshot_create", "Capture a stopped sandbox filesystem, including any secrets written to disk. Excludes memory, processes and injected environment.", mcpAdd,
		func(ctx context.Context, args captureArgs) (models.Snapshot, error) {
			if args.SandboxID == "" {
				return models.Snapshot{}, mcpInvalid("sandbox_id is required")
			}
			return d.createSnapshot(ctx, args.SandboxID, args.Name)
		})
	addMCPTool(server, "snapshot_list", "List available filesystem snapshots", mcpRead,
		func(ctx context.Context, _ noArgs) (snapshotList, error) {
			items, err := d.listSnapshots(ctx)
			return snapshotList{items}, err
		})
	addMCPTool(server, "snapshot_tree", "List snapshot ancestry in parent-first order, marking deleted parents", mcpRead,
		func(ctx context.Context, _ noArgs) (models.SnapshotTree, error) {
			return d.snapshotTree(ctx)
		})
	addMCPTool(server, "snapshot_prune", "Preview automatic retention with dry_run=true. Use confirm=true only after approval to delete eligible automatic snapshots.", mcpChange, d.pruneSnapshots)
	addMCPTool(server, "snapshot_get", "Inspect a snapshot by id or name", mcpRead,
		func(ctx context.Context, args snapshotRef) (models.Snapshot, error) {
			return d.getSnapshot(ctx, args.ID)
		})
	addMCPTool(server, "snapshot_delete", "Delete a persistent snapshot without removing existing sandboxes", mcpChange,
		func(ctx context.Context, args snapshotRef) (mcpStatus, error) {
			return mcpStatus{"deleted"}, d.deleteSnapshot(ctx, args.ID)
		})
	addMCPTool(server, "snapshot_restore", "Create a new sandbox from a snapshot id or name. Files may contain secrets. Obtain approval and set confirm=true. Security is inherited; specify the new name, tags, ports and injected env as needed.", mcpAdd,
		func(ctx context.Context, args restoreArgs) (mcpCreated, error) {
			return mcpCreation(d.restore(ctx, args.ID, args.RestoreRequest, false))
		})
	addMCPTool(server, "sandbox_clone", "Create an independent copy of a stopped sandbox with optional name and tags, without retaining a snapshot", mcpAdd,
		func(ctx context.Context, args restoreArgs) (mcpCreated, error) {
			return mcpCreation(d.restore(ctx, args.ID, args.RestoreRequest, true))
		})
	const prefix = "opensbx://snapshots/"
	server.AddResourceTemplate(&mcp.ResourceTemplate{
		Name: "snapshot", URITemplate: prefix + "{id}", MIMEType: "application/json",
		Description: "Snapshot metadata and inherited security policy",
	}, func(ctx context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
		uri := req.Params.URI
		ref, ok := strings.CutPrefix(uri, prefix)
		if !ok || !mcpResourceID.MatchString(ref) {
			return nil, mcp.ResourceNotFoundError(uri)
		}
		item, err := d.getSnapshot(ctx, ref)
		return mcpJSONResource(uri, item, err)
	})
}
