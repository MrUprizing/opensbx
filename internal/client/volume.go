package client

import (
	"context"
	"errors"
	"net/http"

	"opensbx/internal/client/resourceid"
	"opensbx/internal/sandbox"
	"opensbx/models"
)

func (c *Client) CreateVolume(ctx context.Context, req models.CreateVolumeRequest) (models.Volume, error) {
	if req.SizeMiB != nil && (*req.SizeMiB < 1 || *req.SizeMiB > (1<<63-1)>>20) {
		return models.Volume{}, errors.New("invalid volume size in MiB")
	}
	return c.createVolume(ctx, req.Name, req)
}

func (c *Client) CreateVolumeVersion(ctx context.Context, parent string, req models.CreateVolumeVersionRequest) (models.Volume, error) {
	return c.createVolume(ctx, req.Name, req, parent, "versions")
}

func (c *Client) ListVolumes(ctx context.Context) ([]models.Volume, error) {
	return c.listVolumes(ctx)
}

func (c *Client) ListVolumeVersions(ctx context.Context, parent string) ([]models.Volume, error) {
	return c.listVolumes(ctx, parent, "versions")
}

func (c *Client) InspectVolume(ctx context.Context, ref string) (models.Volume, error) {
	return c.inspectVolume(ctx, ref)
}

func (c *Client) InspectVolumeVersion(ctx context.Context, parent, ref string) (models.Volume, error) {
	return c.inspectVolume(ctx, parent, "versions", ref)
}

func (c *Client) DeleteVolume(ctx context.Context, ref string) error {
	return c.volumeRequest(ctx, http.MethodDelete, nil, nil, ref)
}

func (c *Client) DeleteVolumeVersion(ctx context.Context, parent, ref string) error {
	return c.volumeRequest(ctx, http.MethodDelete, nil, nil, parent, "versions", ref)
}

func (c *Client) volumeRequest(ctx context.Context, method string, body, result any, parts ...string) error {
	for _, part := range parts {
		if !resourceid.Valid(part) {
			return errors.New("invalid volume or version name or ID")
		}
	}
	return c.Request(ctx, method, Path(append([]string{"volumes"}, parts...)...), body, result)
}

func (c *Client) createVolume(ctx context.Context, name string, req any, parts ...string) (models.Volume, error) {
	var item models.Volume
	if !sandbox.ValidVolumeName(name) {
		return item, errors.New("invalid volume or version name: use 1-64 letters, digits, dots, underscores or hyphens starting with a letter or digit; volume IDs are reserved")
	}
	err := c.volumeRequest(ctx, http.MethodPost, req, &item, parts...)
	if err == nil && !resourceid.Valid(item.ID) {
		err = c.failure(errors.New("invalid volume ID in create response"), http.MethodPost, true)
	}
	return item, err
}

func (c *Client) inspectVolume(ctx context.Context, parts ...string) (models.Volume, error) {
	var item models.Volume
	err := c.volumeRequest(ctx, http.MethodGet, nil, &item, parts...)
	if err == nil && !resourceid.Valid(item.ID) {
		err = errors.New("invalid volume ID in inspect response")
	}
	return item, err
}

func (c *Client) listVolumes(ctx context.Context, parts ...string) ([]models.Volume, error) {
	var items []models.Volume
	if err := c.volumeRequest(ctx, http.MethodGet, nil, &items, parts...); err != nil {
		return nil, err
	}
	for _, item := range items {
		if !resourceid.Valid(item.ID) {
			return nil, errors.New("invalid volume ID in list response")
		}
	}
	return items, nil
}
