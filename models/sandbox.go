package models

import "time"

// MaxRequestBytes includes the entire encoded management request.
const MaxRequestBytes = 1 << 20

// MaxStreamFrameBytes bounds one encoded NDJSON record without its newline.
const MaxStreamFrameBytes = 1 << 20

type SecurityOptions struct {
	Profile             string `json:"profile,omitempty" enums:"compatible,restricted"`
	Network             string `json:"network,omitempty" enums:"default,none"`
	ReadOnly            *bool  `json:"read_only,omitempty"`
	DropAllCapabilities *bool  `json:"drop_all_capabilities,omitempty"`
	NoNewPrivileges     *bool  `json:"no_new_privileges,omitempty"`
}

// SecurityPolicy describes the enforced creation settings.
type SecurityPolicy struct {
	Version             int    `json:"version"`
	Profile             string `json:"profile"`
	Network             string `json:"network"`
	ReadOnly            bool   `json:"read_only"`
	DropAllCapabilities bool   `json:"drop_all_capabilities"`
	NoNewPrivileges     bool   `json:"no_new_privileges"`
	TmpMiB              int64  `json:"tmp_mib,omitempty"`
}

// ResourceLimits defines CPU, memory, task and writable-layer constraints.
type ResourceLimits struct {
	PIDs       *int64  `json:"pids,omitempty" minimum:"1" example:"128"`
	StorageMiB *int64  `json:"storage_mib,omitempty" minimum:"1" example:"2048"`
	Memory     int64   `json:"memory,omitempty" example:"1024"` // memory limit in MiB. Default: 1024, Max: 8192
	CPUs       float64 `json:"cpus,omitempty" example:"1.0"`    // fractional CPU limit (e.g. 1.5). Default: 1.0, Max: 4.0
}

// SandboxOptions are shared by persistent creation and ephemeral runs.
type SandboxOptions struct {
	SnapshotPolicy *SnapshotPolicy  `json:"snapshot_policy,omitempty"`
	Mounts         []Mount          `json:"mounts,omitempty"`
	Security       *SecurityOptions `json:"security,omitempty"`
	Image          string           `json:"image" binding:"required" example:"node:24"`
	Ports          []string         `json:"ports" example:"3000,8080"` // container ports to expose, e.g. ["3000", "8080/tcp"]. First port is the default for proxy routing.
	Timeout        int              `json:"timeout" example:"900"`     // seconds until auto-stop, 0 = default (900s)
	Resources      *ResourceLimits  `json:"resources"`                 // Defaults: 1 GiB RAM, 1 vCPU and profile-specific limits.
	Env            []string         `json:"env"`                       // extra environment variables (e.g. ["KEY=VALUE"])
}

// CreateSandboxRequest is the body for POST /v1/sandboxes.
type CreateSandboxRequest struct {
	SandboxOptions
	Name string            `json:"name,omitempty" example:"dev-box"` // Optional lowercase DNS label outside the sbx- namespace.
	Tags map[string]string `json:"tags,omitempty"`                   // Up to 32 key/value pairs.
}

// CreateWorkspaceRequest is the JSON config part of a workspace upload.
type CreateWorkspaceRequest struct {
	CreateSandboxRequest
	Destination string `json:"destination,omitempty" example:"/workspace"`
	Commit      string `json:"commit,omitempty"` // Client-resolved revision, for display only.
}

// EnsureSandboxRequest requires both a name and an image.
type EnsureSandboxRequest struct {
	SandboxOptions
	Name  string            `json:"name" binding:"required" example:"dev-box"` // Lowercase DNS label outside the sbx- namespace.
	Tags  map[string]string `json:"tags,omitempty"`                            // Up to 32 key/value pairs, applied only on creation.
	Start bool              `json:"start,omitempty"`                           // Start a matching stopped sandbox.
}

// SandboxTags replaces the complete tag set. An empty object clears all tags.
type SandboxTags struct {
	Tags map[string]string `json:"tags" binding:"required"`
}

type SandboxIdentity struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type SandboxMatches struct {
	Sandboxes []SandboxIdentity `json:"sandboxes"`
}

// CreateSandboxResponse is shared by create, ensure, clone and restore.
type CreateSandboxResponse struct {
	Action         string `json:"action" enums:"created,reused,started"`
	Commit         string `json:"commit,omitempty"`
	CreatedSandbox `json:"sandbox"`
}

type CreatedSandbox struct {
	ID    string            `json:"id"`
	Name  string            `json:"name"`
	Image string            `json:"image"`
	State string            `json:"state"`
	Ports []string          `json:"ports"` // exposed container ports, e.g. ["3000/tcp", "8080/tcp"]
	URL   string            `json:"url"`   // proxy URL, e.g. "http://eager-turing.localhost"
	Tags  map[string]string `json:"tags"`
}

// SandboxSummary is a concise view of a sandbox for list endpoints.
type SandboxSummary struct {
	Tags      map[string]string `json:"tags"`
	ImageRef  string            `json:"image_ref,omitempty"`
	ID        string            `json:"id"`
	Name      string            `json:"name"`
	Image     string            `json:"image"`
	Status    string            `json:"status"`
	State     string            `json:"state"`
	Ports     []string          `json:"ports"`
	ExpiresAt *time.Time        `json:"expires_at,omitempty"`
	URL       string            `json:"url,omitempty"`
}

type WorkspaceMetadata struct {
	Commit      string `json:"commit,omitempty"` // Client-reported, not verified by the daemon.
	Destination string `json:"destination"`
	SizeBytes   int64  `json:"size_bytes"`
	Digest      string `json:"digest"` // SHA-256 of the normalized upload.
}

// SandboxDetail is the full inspect response with only relevant fields.
type SandboxActivity struct {
	ActiveTimeMS    int64  `json:"active_time_ms"`
	PeakMemoryBytes *int64 `json:"peak_memory_bytes,omitempty"`
	Commands        int64  `json:"commands"`
	FailedCommands  int64  `json:"failed_commands"`
}

type SandboxDetail struct {
	Activity               *SandboxActivity   `json:"activity,omitempty"`
	CreatedAt              *time.Time         `json:"created_at,omitempty"`
	LastStartedAt          *time.Time         `json:"last_started_at,omitempty"`
	LastStoppedAt          *time.Time         `json:"last_stopped_at,omitempty"`
	StopReason             string             `json:"stop_reason,omitempty" enums:"manual,ttl_expired,shutdown"`
	SourceType             string             `json:"source_type,omitempty" enums:"image,workspace,snapshot,clone"`
	InitialResources       *ResourceLimits    `json:"initial_resources,omitempty"`
	InitialTTLSeconds      int64              `json:"initial_ttl_seconds,omitempty"`
	ProvisioningDurationMS int64              `json:"provisioning_duration_ms"`
	Prewarmed              bool               `json:"prewarmed"`
	Workspace              *WorkspaceMetadata `json:"workspace,omitempty"`
	SnapshotPolicy         *SnapshotPolicy    `json:"snapshot_policy,omitempty"`
	SnapshotStatus         string             `json:"snapshot_status,omitempty" enums:"pending,failed,ready"`
	SnapshotError          string             `json:"snapshot_error,omitempty"`
	SnapshotTrigger        string             `json:"snapshot_trigger,omitempty" enums:"stop,ttl"`
	LastSnapshotID         string             `json:"last_snapshot_id,omitempty"`
	ParentSnapshotID       string             `json:"parent_snapshot_id,omitempty"`
	ClonedFrom             string             `json:"cloned_from,omitempty"`
	Mounts                 []Mount            `json:"mounts,omitempty"`
	Tags                   map[string]string  `json:"tags"`
	Security               *SecurityPolicy    `json:"security,omitempty"`
	ID                     string             `json:"id"`
	Name                   string             `json:"name"`
	Image                  string             `json:"image"`
	Status                 string             `json:"status"`
	Running                bool               `json:"running"`
	Ports                  []string           `json:"ports"`
	Resources              ResourceLimits     `json:"resources"`
	StartedAt              string             `json:"started_at"`
	FinishedAt             string             `json:"finished_at"`
	ExpiresAt              *time.Time         `json:"expires_at,omitempty"`
	URL                    string             `json:"url,omitempty"`
}

// RestartResponse is the response for POST /v1/sandboxes/:id/restart
type RestartResponse struct {
	Status    string     `json:"status"`
	Ports     []string   `json:"ports"`
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
}

// SandboxNetwork is the network/routing view for a sandbox.
type SandboxNetwork struct {
	MainPort string            `json:"main_port"` // selected container port for proxy routing (e.g. "3000/tcp")
	PortsMap map[string]string `json:"ports_map"` // map of guest port -> loopback host port
}

// ExecCommandRequest is the body for POST /v1/sandboxes/:id/cmd
type ExecCommandRequest struct {
	Command string            `json:"command" binding:"required" example:"npm"` // executable name (e.g. "npm")
	Args    []string          `json:"args" example:"install"`                   // arguments (e.g. ["install"])
	Cwd     string            `json:"cwd" example:"/app"`                       // working directory
	Env     map[string]string `json:"env"`                                      // extra environment variables
}

// CommandDetail represents a command executed in a sandbox.
type CommandDetail struct {
	ID         string   `json:"id"`                    // cmd_<hex>
	Name       string   `json:"name"`                  // executable name
	Args       []string `json:"args"`                  // arguments
	Cwd        string   `json:"cwd"`                   // working directory
	SandboxID  string   `json:"sandbox_id"`            // parent sandbox container ID
	ExitCode   *int     `json:"exit_code,omitempty"`   // omitted until confirmed
	Unobserved bool     `json:"unobserved,omitempty"`  // no active observer or confirmed exit; process state unknown
	StartedAt  int64    `json:"started_at"`            // unix milliseconds
	FinishedAt *int64   `json:"finished_at,omitempty"` // unix milliseconds, omitted when unknown
}

// CommandResponse wraps a single command.
type CommandResponse struct {
	Command CommandDetail `json:"command"`
}

// CommandListResponse wraps a list of commands.
type CommandListResponse struct {
	Commands   []CommandDetail `json:"commands"`
	NextCursor string          `json:"next_cursor,omitempty"`
}

// CommandLogsResponse is the response for GET /v1/sandboxes/:id/cmd/:cmdId/logs (non-stream).
type CommandLogsResponse struct {
	Stdout   string `json:"stdout"`              // captured stdout text
	Stderr   string `json:"stderr"`              // captured stderr text
	ExitCode *int   `json:"exit_code,omitempty"` // nil while command is still running
}

// KillCommandRequest is the body for POST /v1/sandboxes/:id/cmd/:cmdId/kill
type KillCommandRequest struct {
	Signal int `json:"signal" binding:"required" example:"15"` // POSIX signal number (15=SIGTERM, 9=SIGKILL)
}

// FileReadResponse is the response for GET /v1/sandboxes/:id/files
type FileReadResponse struct {
	Path    string `json:"path"`
	Content string `json:"content"`
}

// FileWriteRequest is the body for PUT /v1/sandboxes/:id/files
type FileWriteRequest struct {
	Content string `json:"content" binding:"required" example:"console.log('hello')"`
}

// FileListResponse is the response for GET /v1/sandboxes/:id/files/list
type FileListResponse struct {
	Path   string `json:"path"`
	Output string `json:"output"`
}

// RenewExpirationRequest is the body for POST /v1/sandboxes/:id/renew-expiration
type RenewExpirationRequest struct {
	Timeout int `json:"timeout" binding:"required" example:"900"` // new TTL in seconds
}

// RenewExpirationResponse is the response for POST /v1/sandboxes/:id/renew-expiration
type RenewExpirationResponse struct {
	Status  string `json:"status"`
	Timeout int    `json:"timeout"`
}

// ImagePullRequest is the body for POST /v1/images/pull
type ImagePullRequest struct {
	Image string `json:"image" binding:"required" example:"node:22"` // image name with optional tag (e.g. "nginx:latest")
}

// ImagePullResponse is the response for POST /v1/images/pull
type ImagePullResponse struct {
	Status string `json:"status"`
	Image  string `json:"image"`
}

// SandboxStats is a curated snapshot of container resource usage.
type SandboxStats struct {
	CPU    float64     `json:"cpu_percent"` // CPU usage percentage
	Memory MemoryUsage `json:"memory"`      // memory usage and limit
	PIDs   uint64      `json:"pids"`        // number of running processes
}

// MemoryUsage holds memory consumption details.
type MemoryUsage struct {
	Usage   uint64  `json:"usage"`   // bytes currently used
	Limit   uint64  `json:"limit"`   // bytes limit
	Percent float64 `json:"percent"` // usage / limit * 100
}

// ImageDetail describes an OpenSBX-managed OCI image; ID is its root digest.
type ImageDetail struct {
	ID           string   `json:"id"`
	Tags         []string `json:"tags"`
	Size         int64    `json:"size"`         // bytes
	Created      string   `json:"created"`      // RFC3339
	Architecture string   `json:"architecture"` // e.g. "amd64"
	OS           string   `json:"os"`           // e.g. "linux"
}

// ImageSummary is a concise view of a managed OCI root, independent of runtime caches.
type ImageSummary struct {
	ID   string   `json:"id"`
	Tags []string `json:"tags"`
	Size int64    `json:"size"` // bytes
}
