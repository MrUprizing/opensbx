package api

import (
	"context"
	"encoding/json"
	"errors"

	"opensbx/internal/sandbox"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Only static, locally authored validation messages may cross the MCP boundary.
type mcpInvalid string

func (e mcpInvalid) Error() string { return string(e) }

var (
	errMCPOutputLimit = errors.New("combined command output exceeds 8 MiB")
	errMCPExit        = errors.New("unconfirmed guest exit status")
)

func mcpError(err error) ErrorResponse {
	switch {
	case errors.Is(err, context.Canceled):
		return ErrorResponse{"CANCELLED", "operation cancelled"}
	case errors.Is(err, context.DeadlineExceeded):
		return ErrorResponse{"TIMEOUT", "operation timed out"}
	case errors.Is(err, sandbox.ErrInvalidInput):
		return ErrorResponse{"BAD_REQUEST", "invalid input; check the tool arguments"}
	case errors.Is(err, errStageBusy):
		return ErrorResponse{"BUSY", errStageBusy.Error()}
	case errors.Is(err, sandbox.ErrUnsupported):
		return ErrorResponse{"UNSUPPORTED", "requested capability unavailable"}
	case errors.Is(err, sandbox.ErrImageNotFound):
		return ErrorResponse{"NOT_FOUND", "image not found locally; check image_list"}
	case errors.Is(err, sandbox.ErrPathNotFound):
		return ErrorResponse{"NOT_FOUND", "guest path not found"}
	case errors.Is(err, sandbox.ErrNotFound), errors.Is(err, sandbox.ErrCommandNotFound), errors.Is(err, sandbox.ErrSnapshotNotFound), errors.Is(err, sandbox.ErrVolumeNotFound):
		return ErrorResponse{"NOT_FOUND", "resource not found"}
	case errors.Is(err, sandbox.ErrSnapshotBusy):
		return ErrorResponse{"BUSY", "snapshot capture capacity exhausted"}
	case errors.Is(err, sandbox.ErrSnapshotTooLarge):
		return ErrorResponse{"REQUEST_TOO_LARGE", sandbox.ErrSnapshotTooLarge.Error()}
	case errors.Is(err, sandbox.ErrSnapshotConflict):
		return ErrorResponse{"CONFLICT", "check snapshot names, pending captures and the source sandbox state"}
	case errors.Is(err, sandbox.ErrConflict), errors.Is(err, sandbox.ErrAlreadyRunning), errors.Is(err, sandbox.ErrAlreadyStopped),
		errors.Is(err, sandbox.ErrAlreadyPaused), errors.Is(err, sandbox.ErrNotPaused),
		errors.Is(err, sandbox.ErrNotRunning), errors.Is(err, sandbox.ErrCommandFinished):
		return ErrorResponse{"CONFLICT", "operation conflicts with the current resource state"}
	case errors.Is(err, errMCPOutputLimit), errors.Is(err, sandbox.ErrLogTruncated):
		return ErrorResponse{"OUTPUT_LIMIT", "output exceeded the capture limit"}
	case errors.Is(err, errMCPExit):
		return ErrorResponse{"INVALID_OUTPUT", errMCPExit.Error()}
	}
	if invalid, ok := err.(encodingError); ok {
		return ErrorResponse{"INVALID_OUTPUT", invalid.Error()}
	}
	if invalid, ok := err.(mcpInvalid); ok {
		return ErrorResponse{"BAD_REQUEST", invalid.Error()}
	}
	return ErrorResponse{"INTERNAL_ERROR", "operation failed; inspect current state before further changes"}
}

func mcpFailure(err error) *mcp.CallToolResult {
	body, _ := json.Marshal(mcpError(err))
	return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: string(body)}}}
}

func mcpToolMiddleware(next mcp.MethodHandler) mcp.MethodHandler {
	return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
		call, ok := req.(*mcp.CallToolRequest)
		if !ok {
			return next(ctx, method, req)
		}
		if call.Params == nil {
			return nil, &jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: "missing tool parameters"}
		}
		switch call.Params.Name {
		case "sandbox_create", "sandbox_create_with_workspace", "sandbox_ensure", "sandbox_list", "sandbox_set_tags", "snapshot_restore", "snapshot_prune", "sandbox_clone", "sandbox_run",
			"volume_create", "volume_get", "volume_delete", "volume_version_create", "volume_version_list", "volume_version_get", "volume_version_delete":
			if args := call.Params.Arguments; len(args) != 0 && !uniqueFields(args, validSandboxField) {
				return mcpFailure(sandbox.ErrInvalidInput), nil
			}
		}
		token := call.Params.GetProgressToken()
		switch token.(type) {
		case nil, string, float64, json.Number:
		default:
			return nil, &jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: "progressToken must be a string or number"}
		}
		// Notifications are advisory. A failed notification must never cause a
		// second invocation or turn a completed mutation into a failure.
		progress := func(value float64, message string) {
			if token != nil && ctx.Err() == nil {
				_ = call.Session.NotifyProgress(ctx, &mcp.ProgressNotificationParams{
					ProgressToken: token, Progress: value, Total: 1, Message: message,
				})
			}
		}
		progress(0, "Starting operation")
		if err := ctx.Err(); err != nil {
			return mcpFailure(err), nil
		}
		result, err := next(ctx, method, req)
		if err != nil {
			// Schema errors can contain argument values. Preserve the protocol
			// error code without echoing input or backend diagnostics.
			var rpc *jsonrpc.Error
			if errors.As(err, &rpc) && rpc.Code == jsonrpc.CodeInvalidParams {
				return nil, &jsonrpc.Error{Code: rpc.Code, Message: "unknown tool or invalid arguments; check tools/list"}
			}
			return mcpFailure(err), nil
		}
		if res := result.(*mcp.CallToolResult); res.IsError {
			return mcpFailure(res.GetError()), nil
		}
		progress(1, "Operation completed")
		return result, nil
	}
}
