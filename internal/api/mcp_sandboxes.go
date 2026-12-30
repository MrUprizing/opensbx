package api

import (
	"bytes"
	"context"
	"encoding/base64"
	"strings"

	"opensbx/models"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// The SDK flattens anonymous fields even when they carry a JSON name.
// Use an explicit field so its inferred output schema matches the REST body.
type mcpCreated struct {
	Action  string                `json:"action"`
	Sandbox models.CreatedSandbox `json:"sandbox"`
}

func mcpCreation(result models.CreateSandboxResponse, err error) (mcpCreated, error) {
	return mcpCreated{Action: result.Action, Sandbox: result.CreatedSandbox}, err
}

type sandboxOptions struct {
	SnapshotPolicy *models.SnapshotPolicy  `json:"snapshot_policy,omitempty" jsonschema:"Capture after stop and TTL expiry. Files may contain secrets."`
	Mounts         []models.Mount          `json:"mounts,omitempty" jsonschema:"Managed writable volumes or immutable read-only versions"`
	Tags           map[string]string       `json:"tags,omitempty" jsonschema:"Up to 32 tags with string values"`
	Security       *models.SecurityOptions `json:"security,omitempty" jsonschema:"Isolation profile and controls. Network none forbids published ports."`
	Image          string                  `json:"image" jsonschema:"managed OCI image (required), e.g. node:24"`
	Ports          []string                `json:"ports,omitempty" jsonschema:"container ports, e.g. [3000,8080/tcp]"`
	Timeout        int                     `json:"timeout,omitempty" jsonschema:"auto stop timeout in seconds (0 uses default)"`
	Resources      *models.ResourceLimits  `json:"resources,omitempty" jsonschema:"resource limits"`
	Env            []string                `json:"env,omitempty" jsonschema:"environment vars as KEY=VALUE"`
}

func (args sandboxOptions) request() (models.SandboxOptions, error) {
	if strings.TrimSpace(args.Image) == "" {
		return models.SandboxOptions{}, mcpInvalid("image is required")
	}
	if violation := checkCreateLimits(args.Timeout, args.Resources); violation != nil {
		return models.SandboxOptions{}, mcpInvalid(violation.mcp)
	}
	return models.SandboxOptions{
		SnapshotPolicy: args.SnapshotPolicy,
		Mounts:         args.Mounts, Security: args.Security, Image: args.Image,
		Ports: args.Ports, Timeout: args.Timeout, Resources: args.Resources, Env: args.Env,
	}, nil
}

func addMCPSandboxTools(server *mcp.Server, d *facade) {
	type sandboxCreateArgs struct {
		sandboxOptions
		Name string `json:"name,omitempty" jsonschema:"Optional unique lowercase DNS label outside the sbx- namespace"`
	}
	type workspaceArgs struct {
		sandboxCreateArgs
		Destination string `json:"destination,omitempty" jsonschema:"New absolute guest directory; defaults to /workspace"`
		Archive     string `json:"archive" jsonschema:"Base64 tar of project contents, up to 4 MiB decoded and subject to the HTTP request limit"`
	}
	type sandboxEnsureArgs struct {
		sandboxOptions
		Name  string `json:"name" jsonschema:"Unique lowercase DNS label outside the sbx- namespace"`
		Start bool   `json:"start,omitempty" jsonschema:"Start a matching stopped sandbox"`
	}
	type sandboxTagsArgs struct {
		ID string `json:"id" jsonschema:"sandbox id"`
		models.SandboxTags
	}

	type sandboxRenewArgs struct {
		ID      string `json:"id" jsonschema:"sandbox id"`
		Timeout int    `json:"timeout" jsonschema:"new timeout in seconds (>0)"`
	}

	type sandboxListArgs struct {
		Tags map[string]string `json:"tags,omitempty" jsonschema:"Return only sandboxes matching all supplied tags"`
	}
	addMCPTool(server, "sandbox_list", "List sandboxes, optionally filtered by tags", mcpRead,
		func(ctx context.Context, args sandboxListArgs) (sandboxList, error) {
			items, err := d.list(ctx, false, args.Tags)
			return sandboxList{Sandboxes: items}, err
		})

	addMCPTool(server, "sandbox_create", "Create a sandbox with optional compatible or restricted isolation, pids and storage_mib limits. Unsupported restrictions fail.", mcpAdd,
		func(ctx context.Context, args sandboxCreateArgs) (mcpCreated, error) {
			opts, err := args.request()
			if err != nil {
				return mcpCreated{}, err
			}
			return mcpCreation(d.Create(ctx, models.CreateSandboxRequest{SandboxOptions: opts, Name: args.Name, Tags: args.Tags}))
		})

	addMCPTool(server, "sandbox_create_with_workspace", "Create a sandbox with a project tar before publishing it. Requires writable root and no ports.", mcpAdd,
		func(ctx context.Context, args workspaceArgs) (mcpCreated, error) {
			opts, err := args.request()
			if err != nil {
				return mcpCreated{}, err
			}
			if len(args.Archive) > base64.StdEncoding.EncodedLen(maxMCPTransferBytes) {
				return mcpCreated{}, mcpInvalid("MCP transfer exceeds 4 MiB")
			}
			payload, err := base64.StdEncoding.DecodeString(args.Archive)
			if err != nil || len(payload) > maxMCPTransferBytes {
				return mcpCreated{}, mcpInvalid("archive must encode at most 4 MiB")
			}
			ctx, cancel := context.WithTimeout(ctx, transferTimeout)
			defer cancel()
			return mcpCreation(d.createWorkspace(ctx, models.CreateWorkspaceRequest{
				CreateSandboxRequest: models.CreateSandboxRequest{SandboxOptions: opts, Name: args.Name, Tags: args.Tags},
				Destination:          args.Destination,
			}, bytes.NewReader(payload), nil))
		})

	addMCPTool(server, "sandbox_ensure", "Create a named sandbox or reuse one with matching image, isolation, mounts and snapshot policy. Tags apply only on creation. Set start to start a stopped match.", mcpChange,
		func(ctx context.Context, args sandboxEnsureArgs) (mcpCreated, error) {
			opts, err := args.request()
			if err != nil {
				return mcpCreated{}, err
			}
			return mcpCreation(d.Ensure(ctx, models.EnsureSandboxRequest{SandboxOptions: opts, Name: args.Name, Tags: args.Tags, Start: args.Start}))
		})

	addMCPTool(server, "sandbox_set_tags", "Replace all sandbox tags. Pass an empty tags object to clear them.", mcpChange,
		func(ctx context.Context, args sandboxTagsArgs) (models.SandboxTags, error) {
			return d.SetTags(ctx, args.ID, args.SandboxTags)
		})

	addMCPTool(server, "sandbox_get", "Get sandbox details and tags", mcpRead, withSandboxID(d.Inspect))
	addMCPTool(server, "sandbox_events", "Get recent confirmed events and pending lifecycle work", mcpRead, withSandboxID(d.Events))
	addMCPTool(server, "sandbox_stats", "Get sandbox resource stats", mcpRead, withSandboxID(d.Stats))
	addMCPTool(server, "sandbox_network_get", "Get sandbox proxy routing network", mcpRead, withSandboxID(d.GetNetwork))
	addMCPTool(server, "sandbox_start", "Start a sandbox", mcpChange, withSandboxID(d.Start))
	addMCPTool(server, "sandbox_restart", "Restart a sandbox", mcpChange, withSandboxID(d.Restart))

	for _, op := range []struct {
		name, description, status string
		run                       func(context.Context, string) error
	}{
		{"sandbox_delete", "Delete a sandbox", "deleted", d.Remove},
		{"sandbox_stop", "Stop a sandbox", "stopped", d.Stop},
		{"sandbox_pause", "Pause a sandbox", "paused", d.Pause},
		{"sandbox_resume", "Resume a sandbox", "resumed", d.Resume},
	} {
		addMCPTool(server, op.name, op.description, mcpChange, withSandboxID(func(ctx context.Context, id string) (mcpStatus, error) {
			return mcpStatus{op.status}, op.run(ctx, id)
		}))
	}

	addMCPTool(server, "sandbox_renew_expiration", "Renew sandbox expiration", mcpChange,
		func(ctx context.Context, args sandboxRenewArgs) (models.RenewExpirationResponse, error) {
			if args.ID == "" {
				return models.RenewExpirationResponse{}, mcpInvalid("id is required")
			}
			if args.Timeout <= 0 {
				return models.RenewExpirationResponse{}, mcpInvalid("timeout must be > 0")
			}
			return models.RenewExpirationResponse{Status: "renewed", Timeout: args.Timeout}, d.RenewExpiration(ctx, args.ID, args.Timeout)
		})
}

func withSandboxID[Out any](run func(context.Context, string) (Out, error)) func(context.Context, sandboxIDArgs) (Out, error) {
	return func(ctx context.Context, args sandboxIDArgs) (Out, error) {
		if args.ID == "" {
			var zero Out
			return zero, mcpInvalid("id is required")
		}
		return run(ctx, args.ID)
	}
}
