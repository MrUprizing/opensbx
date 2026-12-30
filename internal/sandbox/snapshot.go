package sandbox

import (
	"context"
	"errors"
	"io"
	"time"
)

var (
	ErrSnapshotNotFound = errors.New("snapshot not found")
	ErrSnapshotConflict = errors.New("snapshot conflict")
	ErrSnapshotBusy     = errors.New("snapshot capture capacity exhausted")
	ErrSnapshotTooLarge = errors.New("snapshot export exceeds 4 GiB or 1000000 entries")
)

type SnapshotID string

type SnapshotPolicy struct {
	OnStop     bool
	KeepLast   int
	Expiration time.Duration
}

// SnapshotNode is in parent-first order. Deleted parents are represented by
// their original immutable ID; a reused name never reattaches a branch.
type SnapshotNode struct {
	Snapshot      Snapshot
	Depth         int
	MissingParent bool
}

type Snapshot struct {
	Trigger          string
	ParentSnapshotID SnapshotID
	ClonedFrom       SandboxID
	SourceGeneration int64
	ExpiresAt        *time.Time
	KeepLast         int
	ID               SnapshotID
	Name             string
	SandboxID        SandboxID
	Runtime          string
	Platform         Platform
	Digest           string
	Size             int64
	CreatedAt        time.Time
	Security         SecurityPolicy
	Resources        ResourceLimits
}

type Snapshots interface {
	SnapshotTree(context.Context) ([]SnapshotNode, error)
	PruneSnapshots(context.Context, bool) (PruneReport, error)
	CreateSnapshot(context.Context, SandboxID, string) (Snapshot, error)
	ListSnapshots(context.Context) ([]Snapshot, error)
	GetSnapshot(context.Context, string) (Snapshot, error)
	DeleteSnapshot(context.Context, string) error
	RestoreSnapshot(context.Context, string, CreateOptions) (Created, error)
	Clone(context.Context, SandboxID, CreateOptions) (Created, error)
}

// RootFSExporter streams the stopped, owned filesystem, without the container
// configuration (which can contain credentials injected during creation).
type RootFSExporter interface {
	ExportRootFS(context.Context, SandboxID, io.Writer) (ResourceLimits, error)
}
