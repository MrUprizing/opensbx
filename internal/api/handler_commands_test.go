package api_test

import (
	"bytes"
	"encoding/json"
	"io"
	"strings"
	"testing"

	"opensbx/internal/sandbox"
	"opensbx/models"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// ── Command Tests ───────────────────────────────────────────────────────────

func TestExecCommand_OK(t *testing.T) {
	r := newRouter(&stub{
		execCommand: func(sandboxID string, req models.ExecCommandRequest) (models.CommandDetail, error) {
			return models.CommandDetail{
				ID:        "cmd_abc123",
				Name:      req.Command,
				Args:      req.Args,
				Cwd:       req.Cwd,
				SandboxID: sandboxID,
				StartedAt: 1750344501629,
			}, nil
		},
	})

	w := do(r, "POST", "/v1/sandboxes/abc123/cmd", map[string]any{
		"command": "npm",
		"args":    []string{"install"},
		"cwd":     "/app",
	})
	assert.Equal(t, 200, w.Code)
	body := w.Body.String()
	assert.Contains(t, body, "cmd_abc123")
	assert.Contains(t, body, "npm")
	assert.Contains(t, body, `"command"`)
	// exit_code should not be present (omitempty)
	assert.NotContains(t, body, "exit_code")
}

func TestCommandAdmissionBoundsEncodedWaitRecords(t *testing.T) {
	var started int
	var detail models.CommandDetail
	r := newRouter(&stub{
		execCommand: func(id string, req models.ExecCommandRequest) (models.CommandDetail, error) {
			started++
			detail = models.CommandDetail{ID: "cmd_" + strings.Repeat("a", 40), SandboxID: id,
				Name: req.Command, Args: req.Args, Cwd: req.Cwd, StartedAt: 1750344501629}
			return detail, nil
		},
		getCommand: func(string, string) (models.CommandDetail, error) { return detail, nil },
		waitCommand: func(string, string) (models.CommandDetail, error) {
			detail.ExitCode, detail.FinishedAt = new(255), new(int64(1750344501630))
			return detail, nil
		},
	})
	path := "/v1/sandboxes/sbx_" + strings.Repeat("a", 32) + "/cmd"
	arg := strings.Repeat("<", 87368)
	req := models.ExecCommandRequest{Command: "echo", Args: []string{arg, arg}}
	body, err := json.Marshal(req)
	require.NoError(t, err)
	require.Less(t, len(body), models.MaxRequestBytes)
	for _, suffix := range []string{"", "?wait=true"} {
		w := do(r, "POST", path+suffix, req)
		require.Equal(t, 400, w.Code)
		require.Contains(t, w.Body.String(), "1 MiB")
	}
	require.Zero(t, started)
	req.Args[1] = arg[:len(arg)-20]
	w := do(r, "POST", path+"?wait=true", req)
	require.Equal(t, 200, w.Code)
	require.Equal(t, 1, started)
	lines := bytes.Split(bytes.TrimSpace(w.Body.Bytes()), []byte{'\n'})
	require.Len(t, lines, 2)
	for _, line := range lines {
		require.LessOrEqual(t, len(line), 1<<20)
	}
}

func TestExecCommand_MissingCommand(t *testing.T) {
	r := newRouter(&stub{})

	w := do(r, "POST", "/v1/sandboxes/abc123/cmd", map[string]any{})
	assert.Equal(t, 400, w.Code)
	assert.Contains(t, w.Body.String(), "BAD_REQUEST")
}

func TestExecCommand_SandboxNotRunning(t *testing.T) {
	r := newRouter(&stub{
		execCommand: func(string, models.ExecCommandRequest) (models.CommandDetail, error) {
			return models.CommandDetail{}, sandbox.ErrNotRunning
		},
	})

	w := do(r, "POST", "/v1/sandboxes/abc123/cmd", map[string]any{"command": "echo"})
	assert.Equal(t, 409, w.Code)
	assert.Contains(t, w.Body.String(), "CONFLICT")
}

func TestExecCommand_SandboxNotFound(t *testing.T) {
	r := newRouter(&stub{
		execCommand: func(string, models.ExecCommandRequest) (models.CommandDetail, error) {
			return models.CommandDetail{}, sandbox.ErrNotFound
		},
	})

	w := do(r, "POST", "/v1/sandboxes/nope/cmd", map[string]any{"command": "echo"})
	assert.Equal(t, 404, w.Code)
	assert.Contains(t, w.Body.String(), "NOT_FOUND")
}

func TestListCommands_OK(t *testing.T) {
	r := newRouter(&stub{
		listCommands: func(sandboxID string) ([]models.CommandDetail, error) {
			ec := 0
			return []models.CommandDetail{
				{ID: "cmd_1", Name: "echo", SandboxID: sandboxID, ExitCode: &ec, StartedAt: 1000},
				{ID: "cmd_2", Name: "npm", SandboxID: sandboxID, StartedAt: 2000},
			}, nil
		},
	})

	w := do(r, "GET", "/v1/sandboxes/abc123/cmd", nil)
	assert.Equal(t, 200, w.Code)
	body := w.Body.String()
	assert.Contains(t, body, "cmd_1")
	assert.Contains(t, body, "cmd_2")
	assert.Contains(t, body, `"commands"`)
}

func TestListCommands_Empty(t *testing.T) {
	r := newRouter(&stub{
		listCommands: func(string) ([]models.CommandDetail, error) {
			return []models.CommandDetail{}, nil
		},
	})

	w := do(r, "GET", "/v1/sandboxes/abc123/cmd", nil)
	assert.Equal(t, 200, w.Code)
	assert.Contains(t, w.Body.String(), `"commands":[]`)
}

func TestGetCommand_OK(t *testing.T) {
	ec := 0
	r := newRouter(&stub{
		getCommand: func(sandboxID, cmdID string) (models.CommandDetail, error) {
			return models.CommandDetail{
				ID:        cmdID,
				Name:      "echo",
				SandboxID: sandboxID,
				ExitCode:  &ec,
				StartedAt: 1000,
			}, nil
		},
	})

	w := do(r, "GET", "/v1/sandboxes/abc123/cmd/cmd_xyz", nil)
	assert.Equal(t, 200, w.Code)
	body := w.Body.String()
	assert.Contains(t, body, "cmd_xyz")
	assert.Contains(t, body, `"exit_code"`)
}

func TestGetCommand_NotFound(t *testing.T) {
	r := newRouter(&stub{
		getCommand: func(string, string) (models.CommandDetail, error) {
			return models.CommandDetail{}, sandbox.ErrCommandNotFound
		},
	})

	w := do(r, "GET", "/v1/sandboxes/abc123/cmd/nope", nil)
	assert.Equal(t, 404, w.Code)
	assert.Contains(t, w.Body.String(), "NOT_FOUND")
}

func TestKillCommand_OK(t *testing.T) {
	ec := 137
	r := newRouter(&stub{
		killCommand: func(sandboxID, cmdID string, signal int) (models.CommandDetail, error) {
			assert.Equal(t, 15, signal)
			return models.CommandDetail{
				ID:        cmdID,
				Name:      "sleep",
				SandboxID: sandboxID,
				ExitCode:  &ec,
				StartedAt: 1000,
			}, nil
		},
	})

	w := do(r, "POST", "/v1/sandboxes/abc123/cmd/cmd_xyz/kill", map[string]any{"signal": 15})
	assert.Equal(t, 200, w.Code)
	body := w.Body.String()
	assert.Contains(t, body, "cmd_xyz")
	assert.Contains(t, body, "137")
}

func TestKillCommand_AlreadyFinished(t *testing.T) {
	r := newRouter(&stub{
		killCommand: func(string, string, int) (models.CommandDetail, error) {
			return models.CommandDetail{}, sandbox.ErrCommandFinished
		},
	})

	w := do(r, "POST", "/v1/sandboxes/abc123/cmd/cmd_xyz/kill", map[string]any{"signal": 9})
	assert.Equal(t, 409, w.Code)
	assert.Contains(t, w.Body.String(), "CONFLICT")
}

func TestKillCommand_NotFound(t *testing.T) {
	r := newRouter(&stub{
		killCommand: func(string, string, int) (models.CommandDetail, error) {
			return models.CommandDetail{}, sandbox.ErrCommandNotFound
		},
	})

	w := do(r, "POST", "/v1/sandboxes/abc123/cmd/nope/kill", map[string]any{"signal": 9})
	assert.Equal(t, 404, w.Code)
	assert.Contains(t, w.Body.String(), "NOT_FOUND")
}

func TestKillCommand_MissingSignal(t *testing.T) {
	r := newRouter(&stub{})

	w := do(r, "POST", "/v1/sandboxes/abc123/cmd/cmd_xyz/kill", map[string]any{})
	assert.Equal(t, 400, w.Code)
	assert.Contains(t, w.Body.String(), "BAD_REQUEST")
}

// ── Command Logs Tests ──────────────────────────────────────────────────────

func TestGetCommandLogs_Snapshot(t *testing.T) {
	ec := 0
	r := newRouter(&stub{
		getCommandLogs: func(sandboxID, cmdID string) (models.CommandLogsResponse, error) {
			assert.Equal(t, "abc123", sandboxID)
			assert.Equal(t, "cmd_xyz", cmdID)
			return models.CommandLogsResponse{
				Stdout:   "hello world\n",
				Stderr:   "some warning\n",
				ExitCode: &ec,
			}, nil
		},
	})

	w := do(r, "GET", "/v1/sandboxes/abc123/cmd/cmd_xyz/logs", nil)
	assert.Equal(t, 200, w.Code)
	assert.Contains(t, w.Body.String(), "hello world")
	assert.Contains(t, w.Body.String(), "some warning")
	assert.Contains(t, w.Body.String(), `"exit_code":0`)
}

func TestGetCommandLogs_NotFound(t *testing.T) {
	r := newRouter(&stub{
		getCommandLogs: func(sandboxID, cmdID string) (models.CommandLogsResponse, error) {
			return models.CommandLogsResponse{}, sandbox.ErrCommandNotFound
		},
	})

	w := do(r, "GET", "/v1/sandboxes/abc123/cmd/cmd_xyz/logs", nil)
	assert.Equal(t, 404, w.Code)
}

func TestGetCommandLogs_StreamMode(t *testing.T) {
	r := newRouter(&stub{
		streamCommandLogs: func(sandboxID, cmdID string) (io.ReadCloser, io.ReadCloser, error) {
			return io.NopCloser(bytes.NewReader([]byte("line1\n"))),
				io.NopCloser(bytes.NewReader([]byte("err1\n"))),
				nil
		},
	})

	w := do(r, "GET", "/v1/sandboxes/abc123/cmd/cmd_xyz/logs?stream=true", nil)
	assert.Equal(t, 200, w.Code)
	assert.Contains(t, w.Header().Get("Content-Type"), "application/x-ndjson")
	assert.Contains(t, w.Body.String(), "stdout")
}
