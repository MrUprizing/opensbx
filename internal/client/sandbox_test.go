package client

import (
	"io"
	"net/http"
	"net/url"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"opensbx/models"
)

func TestListSandboxesCombinesDisplayAndTagFilters(t *testing.T) {
	c := servingClient(t, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "GET /v1/sandboxes", r.Method+" "+r.URL.Path)
		assert.Equal(t, url.Values{"tag": {"project=web", "note=one&tag=two"}, "display": {"true"}}, r.URL.Query())
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"sandboxes":[{"id":"sbx-1","image_ref":"node:22","tags":{"project":"web","note":"one&tag=two"}}]}`)
	})
	list, err := c.ListSandboxes(t.Context(), []string{"project=web", "note=one&tag=two"}, true)
	require.NoError(t, err)
	require.Len(t, list.Sandboxes, 1)
	require.Equal(t, "node:22", list.Sandboxes[0].ImageRef)
	require.Equal(t, "one&tag=two", list.Sandboxes[0].Tags["note"])
}

func TestEnsureRejectsMissingAction(t *testing.T) {
	c := servingClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"sandbox":{"id":"sbx-1","name":"dev"}}`)
	})
	req := models.EnsureSandboxRequest{Name: "dev", SandboxOptions: models.SandboxOptions{Image: "local"}}
	_, err := c.EnsureSandbox(t.Context(), req)
	require.ErrorContains(t, err, "outcome is uncertain")
}

func TestSandboxIdentityGuardsBeforeDispatch(t *testing.T) {
	c := servingClient(t, func(_ http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected request: %s %s", r.Method, r.RequestURI)
	})
	ctx := t.Context()
	_, err := c.SandboxTags(ctx, "..")
	require.ErrorContains(t, err, "invalid sandbox ID")
	_, err = c.ReplaceSandboxTags(ctx, "a/b", map[string]string{})
	require.ErrorContains(t, err, "invalid sandbox ID")
	_, err = c.ReplaceSandboxTags(ctx, "sbx-1", nil)
	require.ErrorContains(t, err, "empty map")
}

func TestSandboxTagResponseErrors(t *testing.T) {
	c := servingClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/sandboxes/missing":
			w.WriteHeader(http.StatusNotFound)
			return
		case "/v1/sandboxes/empty":
			_, _ = io.WriteString(w, `{"id":"empty","tags":{}}`)
			return
		}
		_, _ = io.WriteString(w, `{"tags":null}`)
	})
	empty, err := c.SandboxTags(t.Context(), "empty")
	require.NoError(t, err)
	require.Equal(t, map[string]string{}, empty.Tags)
	_, err = c.SandboxTags(t.Context(), "missing")
	require.ErrorContains(t, err, "HTTP 404")
	_, err = c.SandboxTags(t.Context(), "sbx-1")
	require.ErrorContains(t, err, "missing tags")
	_, err = c.ReplaceSandboxTags(t.Context(), "sbx-1", map[string]string{})
	require.ErrorContains(t, err, "outcome is uncertain")
}
