package api_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"opensbx/models"
)

// ── File Tests ──────────────────────────────────────────────────────────────

func TestReadFile(t *testing.T) {
	r := newRouter(&stub{
		readFile: func(id, path string) (string, error) {
			return "hello world", nil
		},
	})

	w := do(r, "GET", "/v1/sandboxes/abc123/files?path=/app/page.tsx", nil)
	assert.Equal(t, 200, w.Code)
	assert.Contains(t, w.Body.String(), "hello world")
}

func TestReadFile_MissingPath(t *testing.T) {
	r := newRouter(&stub{})

	w := do(r, "GET", "/v1/sandboxes/abc123/files", nil)
	assert.Equal(t, 400, w.Code)
}

func TestTextResponsesRejectInvalidUTF8(t *testing.T) {
	for _, invalid := range []string{"A\xffB", "A\xe2\x82"} {
		r := newRouter(&stub{
			readFile: func(string, string) (string, error) { return invalid, nil },
			listDir:  func(string, string) (string, error) { return invalid, nil },
			getCommandLogs: func(string, string) (models.CommandLogsResponse, error) {
				return models.CommandLogsResponse{Stderr: invalid}, nil
			},
		})
		for _, suffix := range []string{"files?path=/tmp/x", "files/list?path=/tmp", "cmd/test/logs"} {
			w := do(r, "GET", "/v1/sandboxes/abc123/"+suffix, nil)
			assert.Equal(t, 422, w.Code, suffix)
			assert.Contains(t, w.Body.String(), "INVALID_OUTPUT")
			assert.Contains(t, w.Body.String(), "UTF-8")
		}
	}
}

func TestWriteFile(t *testing.T) {
	r := newRouter(&stub{
		writeFile: func(id, path, content string) error { return nil },
	})

	w := do(r, "PUT", "/v1/sandboxes/abc123/files?path=/app/page.tsx", map[string]any{"content": "hello"})
	assert.Equal(t, 200, w.Code)
	assert.Contains(t, w.Body.String(), "written")
}

func TestDeleteFile(t *testing.T) {
	r := newRouter(&stub{
		deleteFile: func(id, path string) error { return nil },
	})

	w := do(r, "DELETE", "/v1/sandboxes/abc123/files?path=/app/page.tsx", nil)
	assert.Equal(t, 204, w.Code)
}

func TestListDir(t *testing.T) {
	r := newRouter(&stub{
		listDir: func(id, path string) (string, error) {
			return "page.tsx\nlayout.tsx\n", nil
		},
	})

	w := do(r, "GET", "/v1/sandboxes/abc123/files/list?path=/app/src", nil)
	assert.Equal(t, 200, w.Code)
	assert.Contains(t, w.Body.String(), "page.tsx")
}
