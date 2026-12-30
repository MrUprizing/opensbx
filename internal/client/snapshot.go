package client

import (
	"context"
	"errors"
	"net/http"

	"opensbx/internal/client/resourceid"
	"opensbx/models"
)

func (c *Client) CreateSnapshot(ctx context.Context, sandboxID string, req models.CreateSnapshotRequest) (models.Snapshot, error) {
	var item models.Snapshot
	if !resourceid.Valid(sandboxID) {
		return item, errors.New("invalid sandbox ID")
	}
	if req.Name != "" {
		if err := resourceid.ValidateSnapshot(req.Name); err != nil {
			return item, err
		}
	}
	err := c.Request(ctx, http.MethodPost, Path("sandboxes", sandboxID, "snapshots"), req, &item)
	if err == nil && !resourceid.Valid(item.ID) {
		err = c.failure(errors.New("invalid snapshot ID in create response"), http.MethodPost, true)
	}
	return item, err
}

func (c *Client) ListSnapshots(ctx context.Context) ([]models.Snapshot, error) {
	var items []models.Snapshot
	if err := c.Request(ctx, http.MethodGet, Path("snapshots"), nil, &items); err != nil {
		return nil, err
	}
	for _, item := range items {
		if !resourceid.Valid(item.ID) {
			return nil, errors.New("invalid snapshot ID in list response")
		}
	}
	return items, nil
}

func (c *Client) SnapshotTree(ctx context.Context) (models.SnapshotTree, error) {
	var tree models.SnapshotTree
	if err := c.Request(ctx, http.MethodGet, Path("snapshots")+"?view=tree", nil, &tree); err != nil {
		return models.SnapshotTree{}, err
	}
	for _, node := range tree.Nodes {
		if !resourceid.Valid(node.Snapshot.ID) {
			return models.SnapshotTree{}, errors.New("invalid snapshot ID in tree response")
		}
	}
	return tree, nil
}

func (c *Client) PruneSnapshots(ctx context.Context, req models.PruneRequest) (models.PruneReport, error) {
	var report models.PruneReport
	if req.DryRun == req.Confirm {
		return report, errors.New("snapshot pruning requires either a dry run or confirmation")
	}
	err := c.Request(ctx, http.MethodPost, Path("snapshots", "prune"), req, &report)
	return report, err
}

func (c *Client) InspectSnapshot(ctx context.Context, ref string) (models.Snapshot, error) {
	var item models.Snapshot
	if err := resourceid.ValidateSnapshot(ref); err != nil {
		return item, err
	}
	err := c.Request(ctx, http.MethodGet, Path("snapshots", ref), nil, &item)
	if err == nil && !resourceid.Valid(item.ID) {
		err = errors.New("invalid snapshot ID in inspect response")
	}
	return item, err
}

func (c *Client) DeleteSnapshot(ctx context.Context, ref string) error {
	if err := resourceid.ValidateSnapshot(ref); err != nil {
		return err
	}
	return c.Request(ctx, http.MethodDelete, Path("snapshots", ref), nil, nil)
}

func (c *Client) RestoreSnapshot(ctx context.Context, ref string, req models.RestoreRequest) (models.CreateSandboxResponse, error) {
	if err := resourceid.ValidateSnapshot(ref); err != nil {
		return models.CreateSandboxResponse{}, err
	}
	if !req.Confirm {
		return models.CreateSandboxResponse{}, errors.New("snapshot restore requires confirmation: files may contain secrets")
	}
	return c.postSandbox(ctx, Path("snapshots", ref, "restore"), req)
}

func (c *Client) CloneSandbox(ctx context.Context, sandboxID string, req models.RestoreRequest) (models.CreateSandboxResponse, error) {
	if !resourceid.Valid(sandboxID) {
		return models.CreateSandboxResponse{}, errors.New("invalid sandbox ID")
	}
	return c.postSandbox(ctx, Path("sandboxes", sandboxID, "clone"), req)
}
