package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"opensbx/internal/sandbox"
	"opensbx/models"
)

func (f *facade) executeSession(ctx context.Context, id string, req models.ExecCommandRequest, create *models.CreateSandboxRequest, streams sandbox.Session) (int, error) {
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
	opts, err := creationOptions(*create)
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
// @Description Streams NDJSON stdout/stderr (base64 data), followed by exit after cleanup or error.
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
	dec := json.NewDecoder(c.Request.Body)
	dec.DisallowUnknownFields()
	if dec.Decode(&req) != nil || dec.Decode(new(any)) != io.EOF || req.Sandbox.Image == "" || req.Exec.Command == "" {
		badRequest(c, "expected one run request with sandbox.image and exec.command")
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
	mcp.AddTool(server, &mcp.Tool{Name: "sandbox_run", Description: "Run a command in a disposable sandbox. Returns exit_code and UTF-8 output (8 MiB total) after removal."},
		func(ctx context.Context, _ *mcp.CallToolRequest, args runArgs) (*mcp.CallToolResult, any, error) {
			create := models.CreateSandboxRequest{Image: args.Image, Security: args.Security, Resources: args.Resources, Timeout: args.Timeout, Ports: args.Ports}
			req := models.ExecCommandRequest{Command: args.Command, Args: args.Args, Cwd: args.Cwd, Env: args.Env}
			var stdout, stderr bytes.Buffer
			var mu sync.Mutex
			ctx, cancel := context.WithCancelCause(ctx)
			defer cancel(nil)
			capture := func(channel string, data []byte) error {
				mu.Lock()
				defer mu.Unlock()
				if stdout.Len()+stderr.Len()+len(data) > 8<<20 {
					err := errors.New("run output exceeds 8 MiB")
					cancel(err)
					return err
				}
				if channel == "stdout" {
					stdout.Write(data)
				} else {
					stderr.Write(data)
				}
				return nil
			}
			code, err := f.executeSession(ctx, "", req, &create, sandbox.Session{
				Out: runWriter{"stdout", capture}, Err: runWriter{"stderr", capture},
			})
			if err != nil {
				return nil, nil, err
			}
			if code < 0 || code > 255 {
				return nil, nil, errors.New("unconfirmed guest exit status")
			}
			if !utf8.Valid(stdout.Bytes()) || !utf8.Valid(stderr.Bytes()) {
				return nil, nil, errors.New("run output is not UTF-8")
			}
			return mcpJSON(models.RunResult{ExitCode: code, Stdout: stdout.String(), Stderr: stderr.String()})
		})
}
