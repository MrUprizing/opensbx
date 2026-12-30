package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"opensbx/internal/sandbox"
	"opensbx/models"
)

func (f *facade) executeSession(ctx context.Context, id string, req models.ExecCommandRequest, create *models.SandboxOptions, streams sandbox.Session) (int, error) {
	app, ok := f.app.(sandbox.RunService)
	if !ok {
		return 0, sandbox.ErrUnsupported
	}
	if req.Command == "" {
		return 0, fmt.Errorf("%w: exec.command is required", sandbox.ErrInvalidInput)
	}
	process := sandbox.ProcessRequest(req)
	if create == nil {
		if id == "" {
			return 0, sandbox.ErrInvalidInput
		}
		return app.Session(ctx, sandbox.SandboxID(id), process, streams)
	}
	if id != "" || create.Image == "" {
		return 0, fmt.Errorf("%w: sandbox.image is required for a run only", sandbox.ErrInvalidInput)
	}
	opts, err := creationOptions(models.CreateSandboxRequest{SandboxOptions: *create})
	if err != nil {
		return 0, err
	}
	return app.Run(ctx, opts, process, streams)
}

// Both streams share a single ordered transport and one failure boundary.
type runWriter struct {
	channel string
	write   func(string, []byte) error
}

func (w runWriter) Write(data []byte) (int, error) {
	n := 0
	for n < len(data) {
		end := min(n+32*1024, len(data))
		if err := w.write(w.channel, data[n:end]); err != nil {
			return n, err
		}
		n = end
	}
	return n, nil
}

func finalEvent(code int, err error) models.RunEvent {
	if err != nil {
		return models.RunEvent{Type: "error", Error: err.Error()}
	}
	if code < 0 || code > 255 {
		return models.RunEvent{Type: "error", Error: "unconfirmed guest exit status"}
	}
	return models.RunEvent{Type: "exit", ExitCode: &code}
}

// @Summary Run one command and remove its ephemeral sandbox
// @Description Streams NDJSON stdout/stderr (base64 data), followed by exit after cleanup or error. Ephemeral sandboxes reject name and tags.
// @Tags commands
// @Accept json
// @Produce application/x-ndjson
// @Param body body models.RunRequest true "Sandbox creation options and guest command"
// @Success 200 {object} models.RunEvent
// @Failure 400,408,413,500 {object} ErrorResponse
// @Security ApiKeyAuth
// @Router /runs [post]
func (h *Handler) run(c *gin.Context) {
	var req models.RunRequest
	if decodeSandboxJSON(c.Request.Body, &req) != nil || req.Sandbox.Image == "" || req.Exec.Command == "" {
		badRequest(c, "expected one run request with sandbox.image and exec.command, without sandbox.name or sandbox.tags")
		return
	}
	enc := json.NewEncoder(c.Writer)
	ctx, cancel := context.WithCancelCause(c.Request.Context())
	defer cancel(nil)
	controller := http.NewResponseController(c.Writer)
	var mu sync.Mutex
	write := func(event models.RunEvent) error {
		mu.Lock()
		defer mu.Unlock()
		_ = controller.SetWriteDeadline(time.Now().Add(30 * time.Second))
		defer controller.SetWriteDeadline(time.Time{})
		if err := enc.Encode(event); err != nil {
			return err
		}
		return controller.Flush()
	}
	stream := func(channel string, data []byte) error {
		err := write(models.RunEvent{Type: channel, Data: data})
		if err != nil {
			cancel(err)
		}
		return err
	}
	code, err := h.app.executeSession(ctx, "", req.Exec, &req.Sandbox, sandbox.Session{
		Ready: func() error {
			c.Header("Content-Type", "application/x-ndjson")
			return controller.Flush()
		},
		Out: runWriter{"stdout", stream}, Err: runWriter{"stderr", stream},
	})
	if err != nil && !c.Writer.Written() {
		internalError(c, err)
		return
	}
	_ = write(finalEvent(code, err))
}

func addMCPRunTool(server *mcp.Server, f *facade) {
	type runArgs struct {
		Mounts    []models.Mount          `json:"mounts,omitempty"`
		Image     string                  `json:"image"`
		Security  *models.SecurityOptions `json:"security,omitempty"`
		Resources *models.ResourceLimits  `json:"resources,omitempty"`
		Timeout   int                     `json:"timeout,omitempty"`
		Ports     []string                `json:"ports,omitempty"`
		Command   string                  `json:"command"`
		Args      []string                `json:"args,omitempty"`
		Cwd       string                  `json:"cwd,omitempty"`
		Env       map[string]string       `json:"env,omitempty"`
	}
	addMCPTool(server, "sandbox_run", "Run a command in a disposable sandbox. Returns exit_code and UTF-8 output (8 MiB total) after removal.", mcpExternal,
		func(ctx context.Context, args runArgs) (models.RunResult, error) {
			create := models.SandboxOptions{Mounts: args.Mounts, Image: args.Image, Security: args.Security, Resources: args.Resources, Timeout: args.Timeout, Ports: args.Ports}
			req := models.ExecCommandRequest{Command: args.Command, Args: args.Args, Cwd: args.Cwd, Env: args.Env}
			return runMCPCommand(ctx, f, "", req, &create)
		})
}
