package client

import (
	"context"
	"errors"
	"net/http"
	"net/url"

	"opensbx/internal/client/resourceid"
	"opensbx/models"
)

func (c *Client) CreateSandbox(ctx context.Context, req models.CreateSandboxRequest) (models.CreateSandboxResponse, error) {
	return c.postSandbox(ctx, Path("sandboxes"), req)
}

func (c *Client) EnsureSandbox(ctx context.Context, req models.EnsureSandboxRequest) (models.CreateSandboxResponse, error) {
	return c.postSandbox(ctx, Path("sandboxes", "ensure"), req)
}

func (c *Client) postSandbox(ctx context.Context, path string, req any) (models.CreateSandboxResponse, error) {
	var result models.CreateSandboxResponse
	if err := c.Request(ctx, http.MethodPost, path, req, &result); err != nil {
		return models.CreateSandboxResponse{}, err
	}
	return c.createdSandbox(result)
}

func (c *Client) createdSandbox(result models.CreateSandboxResponse) (models.CreateSandboxResponse, error) {
	if !resourceid.Valid(result.ID) || result.Action == "" {
		return models.CreateSandboxResponse{}, c.failure(errors.New("invalid or missing sandbox ID or action in response"), http.MethodPost, true)
	}
	return result, nil
}

type SandboxList struct {
	Sandboxes []models.SandboxSummary `json:"sandboxes"`
}

func (c *Client) ListSandboxes(ctx context.Context, tags []string, display bool) (SandboxList, error) {
	query := url.Values{}
	for _, tag := range tags {
		query.Add("tag", tag)
	}
	if display {
		query.Set("display", "true")
	}
	path := Path("sandboxes")
	if len(query) != 0 {
		path += "?" + query.Encode()
	}
	var result SandboxList
	err := c.Request(ctx, http.MethodGet, path, nil, &result)
	return result, err
}

// SandboxTags reads just the tags from the sandbox detail response.
func (c *Client) SandboxTags(ctx context.Context, id string) (models.SandboxTags, error) {
	var result models.SandboxTags
	if !resourceid.Valid(id) {
		return result, errors.New("invalid sandbox ID")
	}
	if err := c.Request(ctx, http.MethodGet, Path("sandboxes", id), nil, &result); err != nil {
		return models.SandboxTags{}, err
	}
	if result.Tags == nil {
		return result, errors.New("missing tags in sandbox detail")
	}
	return result, nil
}

func (c *Client) ReplaceSandboxTags(ctx context.Context, id string, tags map[string]string) (models.SandboxTags, error) {
	var result models.SandboxTags
	if !resourceid.Valid(id) {
		return result, errors.New("invalid sandbox ID")
	}
	if tags == nil {
		return result, errors.New("tags must be an object; use an empty map to clear")
	}
	err := c.Request(ctx, http.MethodPut, Path("sandboxes", id, "tags"), models.SandboxTags{Tags: tags}, &result)
	if err == nil && result.Tags == nil {
		err = c.failure(errors.New("missing tags in response"), http.MethodPut, true)
	}
	return result, err
}
