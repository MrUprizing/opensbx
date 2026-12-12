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
	return c.restore(ctx, Path("snapshots", ref, "restore"), req)
}

func (c *Client) CloneSandbox(ctx context.Context, sandboxID string, req models.RestoreRequest) (models.CreateSandboxResponse, error) {
	if !resourceid.Valid(sandboxID) {
		return models.CreateSandboxResponse{}, errors.New("invalid sandbox ID")
	}
	return c.restore(ctx, Path("sandboxes", sandboxID, "clone"), req)
}

func (c *Client) restore(ctx context.Context, path string, req models.RestoreRequest) (models.CreateSandboxResponse, error) {
	var result models.CreateSandboxResponse
	err := c.Request(ctx, http.MethodPost, path, req, &result)
	if err == nil && !resourceid.Valid(result.ID) {
		err = c.failure(errors.New("invalid sandbox ID in create response"), http.MethodPost, true)
	}
	return result, err
}
