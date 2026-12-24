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
	type pullResult struct {
		Path   string `json:"path"`
		Format string `json:"format"`
		Data   string `json:"data_base64"`
	}
	addMCPTool(server, "file_push", "Write bounded base64 binary or tar content to a sandbox path", mcpChange,
		func(ctx context.Context, args pushArgs) (mcpFileWritten, error) {
			if args.SandboxID == "" || args.Path == "" {
				return mcpFileWritten{}, mcpInvalid("sandbox_id and path are required")
			}
			if len(args.Data) > base64.StdEncoding.EncodedLen(maxMCPTransferBytes)+4 {
				return mcpFileWritten{}, mcpInvalid("MCP transfer exceeds 4 MiB")
			}
			payload, err := base64.StdEncoding.DecodeString(args.Data)
			if err != nil || len(payload) > maxMCPTransferBytes {
				return mcpFileWritten{}, mcpInvalid("data_base64 must encode at most 4 MiB")
			}
			media := "0644"
			if args.Format == "tar" {
				media = "tar"
			} else if args.Format != "" && args.Format != "binary" {
				return mcpFileWritten{}, mcpInvalid("format must be binary or tar")
			}
			err = d.transferPush(ctx, args.SandboxID, args.Path, media, bytes.NewReader(payload))
			return mcpFileWritten{args.Path, "written"}, err
		})
	addMCPTool(server, "file_pull", "Read bounded sandbox file or directory data as base64 tar", mcpRead,
		func(ctx context.Context, args pullArgs) (pullResult, error) {
			if args.SandboxID == "" || args.Path == "" {
				return pullResult{}, mcpInvalid("sandbox_id and path are required")
			}
			var output limitedBuffer
			err := d.transfer(ctx, args.SandboxID, args.Path, getScript, nil, &output)
			if err != nil {
				return pullResult{}, err
			}
			var clean limitedBuffer
			if err := transfer.NormalizeDownload(&output.buf, &clean, args.Path); err != nil {
				return pullResult{}, err
			}
			return pullResult{args.Path, "tar", base64.StdEncoding.EncodeToString(clean.buf.Bytes())}, nil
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
