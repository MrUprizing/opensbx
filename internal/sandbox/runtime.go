package sandbox

import (
	"context"
	"io"
	"time"
)

type CommandID string
type ImageID string
type CreateOptions struct {
	HistoryImage        *WarmImage `json:"-"` // Set only by the service for eligible allocations.
	ProvisioningStarted time.Time  // Set by the service, including on warm claims.
	SnapshotPolicy      SnapshotPolicy
	Mounts              []Mount
	Name                string
	Tags                map[string]string
	Security            SecurityOptions
	Image               string
	Ports               []Port
	Timeout             time.Duration
	Resources           ResourceLimits
	Env                 []string
}
type RunOptions struct {
	Mounts    []ResolvedMount
	Name      string
	Tags      map[string]string
	Warm      bool
	Ephemeral bool
	ImageRef  string
	Security  SecurityPolicy
	ID        SandboxID
	Image     PreparedImage
	Ports     []Port
	Timeout   time.Duration
	Resources ResourceLimits
	Env       []string
}
type Created struct {
	Action string
	Image  string
	State  string
	Tags   map[string]string
	ID     SandboxID
	Name   string
	Ports  []Port
	URL    string
}
type Summary struct {
	Tags          map[string]string
	ImageRef      string
	ID            SandboxID
	Name          string
	Image         ImageID
	Status, State string
	Ports         []Port
	ExpiresAt     *time.Time
	URL           string
}

type Identity struct {
	ID   SandboxID
	Name string
}

// IdentityService manages persistent public identities independently of native IDs.
type IdentityService interface {
	ResolveTarget(context.Context, string) ([]Identity, error)
	Ensure(context.Context, CreateOptions, bool) (Created, error)
	ListFiltered(context.Context, map[string]string) ([]Summary, error)
	SetTags(context.Context, SandboxID, map[string]string) error
}
type Detail struct {
	Summary
	Metadata              Metadata
	SnapshotStatus        string
	SnapshotTrigger       string
	SnapshotError         string
	LastSnapshotID        SnapshotID
	SnapshotPolicy        SnapshotPolicy
	ParentSnapshotID      SnapshotID
	ClonedFrom            SandboxID
	Mounts                []Mount
	Security              *SecurityPolicy
	Running               bool
	Resources             ResourceLimits
	StartedAt, FinishedAt string
}
type Started struct {
	Status    string
	Ports     []Port
	ExpiresAt *time.Time
}
type PublishedPort struct {
	Guest Port
	Host  uint16
}
type Network struct {
	Main  Port
	Ports []PublishedPort
}
type Route struct {
	Running bool
	Network Network
}
type ProcessRequest struct {
	Command string
	Args    []string
	Cwd     string
	Env     map[string]string
}
type Command struct {
	ID         CommandID
	SandboxID  SandboxID
	Name       string
	Args       []string
	Cwd        string
	ExitCode   *int
	Unobserved bool
	StartedAt  int64
	FinishedAt *int64
}

// CommandCursor is an exclusive position in one sandbox's chronological history.
type CommandCursor struct {
	StartedAt int64
	ID        CommandID
}

// CommandPage requests 1 to MaxCommandPageSize commands after an optional cursor.
type CommandPage struct {
	Limit int
	After *CommandCursor
}

const (
	DefaultCommandPageSize = 50
	MaxCommandPageSize     = 200
)

type Logs struct {
	Stdout, Stderr string
	ExitCode       *int
}
type MemoryUsage struct {
	Usage, Limit uint64
	Percent      float64
}
type Stats struct {
	Counters Counters
	CPU      float64
	Memory   MemoryUsage
	PIDs     uint64
}

// Counters are cumulative since boot. Missing values differ from measured zero.
type Counters struct {
	CPUNS, RXBytes, TXBytes *uint64
}
type ImageSummary struct {
	ID   ImageID
	Tags []string
	Size int64
}
type ImageDetail struct {
	ImageSummary
	Created, Architecture, OS string
}
type Provenance struct {
	Publication                                Publication
	Root, Manifest, CacheVersion, BaseManifest string
	SnapshotPolicy                             SnapshotPolicy
	ParentSnapshotID                           SnapshotID
	ClonedFrom                                 SandboxID
}

// Publication describes the user's allocation, independent of any idle reserve.
type Publication struct {
	HistoryImage  *WarmImage
	Baseline      Counters
	WarmAttempted bool
	Started       time.Time
	Resources     ResourceLimits
	TTL           time.Duration
	Workspace     WorkspaceMetadata
}

type WorkspaceMetadata struct {
	Commit, Destination, Digest string
	SizeBytes                   int64
}

// Metadata records confirmed management transitions, not live native state.
type Metadata struct {
	Activity                                  Activity
	CreatedAt, LastStartedAt, LastStoppedAt   *time.Time
	StopReason, SourceType                    string
	InitialTTLSeconds, ProvisioningDurationMS int64
	Prewarmed                                 bool
	InitialResources                          ResourceLimits
	Workspace                                 WorkspaceMetadata
}

type Activity struct {
	Commands, FailedCommands int64
	PeakMemoryBytes          *int64
	ActiveTimeMS             int64
	ActiveSinceMS            *int64
}

// Provisioned is a bounded creation transaction. Its native reference remains
// inside the adapter; compensation cannot be redirected to an arbitrary ID.
type Provisioned interface {
	Sandbox() Created
	Adopt(context.Context, Provenance) error
	Rollback(context.Context) error
	Recover(context.Context, Provenance, error) error
}
type PreparedImage interface{ Identity() Provenance }

type Runtime interface {
	Process
	Filesystem
	Ping(context.Context) error
	Create(context.Context, RunOptions) (Provisioned, error)
	List(context.Context) ([]Summary, error)
	Inspect(context.Context, SandboxID) (Detail, error)
	Start(context.Context, SandboxID) (Started, error)
	Stop(context.Context, SandboxID) error
	Restart(context.Context, SandboxID) (Started, error)
	GetNetwork(context.Context, SandboxID) (Network, error)
	Routing(context.Context, SandboxID) (Route, error)
	Remove(context.Context, SandboxID) error
	Pause(context.Context, SandboxID) error
	Resume(context.Context, SandboxID) error
	RenewExpiration(context.Context, SandboxID, time.Duration) error
	Stats(context.Context, SandboxID) (Stats, error)
}
type Process interface {
	ExecCommand(context.Context, SandboxID, ProcessRequest) (Command, error)
	GetCommand(context.Context, SandboxID, CommandID) (Command, error)
	ListCommands(context.Context, SandboxID, CommandPage) ([]Command, *CommandCursor, error)
	KillCommand(context.Context, SandboxID, CommandID, int) (Command, error)
	WaitCommand(context.Context, SandboxID, CommandID) (Command, error)
	StreamCommandLogs(context.Context, SandboxID, CommandID) (io.ReadCloser, io.ReadCloser, error)
	GetCommandLogs(context.Context, SandboxID, CommandID) (Logs, error)
}
type Filesystem interface {
	ReadFile(context.Context, SandboxID, string) (string, error)
	WriteFile(context.Context, SandboxID, string, string) error
	DeleteFile(context.Context, SandboxID, string) error
	ListDir(context.Context, SandboxID, string) (string, error)
}

// Application has no native-reference or provisioning-handle surface.
type Application interface {
	Process
	Filesystem
	Ping(context.Context) error
	Create(context.Context, CreateOptions) (Created, error)
	List(context.Context) ([]Summary, error)
	Inspect(context.Context, SandboxID) (Detail, error)
	Start(context.Context, SandboxID) (Started, error)
	Stop(context.Context, SandboxID) error
	Restart(context.Context, SandboxID) (Started, error)
	GetNetwork(context.Context, SandboxID) (Network, error)
	Remove(context.Context, SandboxID) error
	Pause(context.Context, SandboxID) error
	Resume(context.Context, SandboxID) error
	RenewExpiration(context.Context, SandboxID, time.Duration) error
	Stats(context.Context, SandboxID) (Stats, error)
	PullImage(context.Context, string) error
	RemoveImage(context.Context, string, bool) error
	InspectImage(context.Context, string) (ImageDetail, error)
	ListImages(context.Context) ([]ImageSummary, error)
}
