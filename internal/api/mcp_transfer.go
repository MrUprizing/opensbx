package api

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"opensbx/internal/transfer"
)

const maxMCPTransferBytes = 4 << 20

func addMCPTransferTools(server *mcp.Server, d *facade) {
	type pushArgs struct {
		SandboxID string `json:"sandbox_id" jsonschema:"sandbox id"`
		Path      string `json:"path" jsonschema:"exact destination path inside sandbox"`
		Data      string `json:"data_base64" jsonschema:"base64 binary content or tar archive"`
		Format    string `json:"format" jsonschema:"binary or tar"`
	}
	type pullArgs struct {
		SandboxID string `json:"sandbox_id" jsonschema:"sandbox id"`
		Path      string `json:"path" jsonschema:"file or directory path inside sandbox"`
	}
	mcp.AddTool(server, &mcp.Tool{Name: "file_push", Description: "Write bounded base64 binary or tar content to a sandbox path"},
		func(ctx context.Context, _ *mcp.CallToolRequest, args pushArgs) (*mcp.CallToolResult, any, error) {
			if args.SandboxID == "" || args.Path == "" {
				return nil, nil, fmt.Errorf("sandbox_id, path, and data_base64 are required")
			}
			if len(args.Data) > base64.StdEncoding.EncodedLen(maxMCPTransferBytes)+4 {
				return nil, nil, fmt.Errorf("MCP transfer exceeds %d byte limit", maxMCPTransferBytes)
			}
			payload, err := base64.StdEncoding.DecodeString(args.Data)
			if err != nil || len(payload) > maxMCPTransferBytes {
				return nil, nil, fmt.Errorf("data_base64 must encode at most %d bytes", maxMCPTransferBytes)
			}
			media := "0644"
			if args.Format == "tar" {
				media = "tar"
			} else if args.Format != "" && args.Format != "binary" {
				return nil, nil, fmt.Errorf("format must be binary or tar")
			}
			if err := d.transferPush(ctx, args.SandboxID, args.Path, media, bytes.NewReader(payload)); err != nil {
				return nil, nil, err
			}
			return mcpJSON(map[string]string{"path": args.Path, "status": "written"})
		})
	mcp.AddTool(server, &mcp.Tool{Name: "file_pull", Description: "Read bounded sandbox file or directory data as base64 tar"},
		func(ctx context.Context, _ *mcp.CallToolRequest, args pullArgs) (*mcp.CallToolResult, any, error) {
			if args.SandboxID == "" || args.Path == "" {
				return nil, nil, fmt.Errorf("sandbox_id and path are required")
			}
			var output limitedBuffer
			err := d.transfer(ctx, args.SandboxID, args.Path, getScript, nil, &output)
			if err != nil {
				return nil, nil, err
			}
			var clean limitedBuffer
			if err := transfer.NormalizeTar(&output.buf, &clean); err != nil {
				return nil, nil, err
			}
			return mcpJSON(map[string]string{"path": args.Path, "format": "tar", "data_base64": base64.StdEncoding.EncodeToString(clean.buf.Bytes())})
		})
}

// Do not expose bytes.Buffer.ReadFrom: io.Copy must always honor Write's cap.
type limitedBuffer struct{ buf bytes.Buffer }

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if len(p) > maxMCPTransferBytes-b.buf.Len() {
		return 0, fmt.Errorf("MCP transfer exceeds %d byte limit", maxMCPTransferBytes)
	}
	return b.buf.Write(p)
}
