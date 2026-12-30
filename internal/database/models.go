package database

import (
	"database/sql/driver"
	"encoding/json"
	"fmt"
	"time"

	"opensbx/internal/sandbox"
)

// JSONMap is a map[string]string that serializes to/from JSON in SQLite.
type JSONMap map[string]string

func (j JSONMap) Value() (driver.Value, error) {
	if j == nil {
		return "null", nil
	}
	b, err := json.Marshal(j)
	return string(b), err
}

func (j *JSONMap) Scan(src any) error {
	if src == nil {
		*j = nil
		return nil
	}
	var bytes []byte
	switch v := src.(type) {
	case string:
		bytes = []byte(v)
	case []byte:
		bytes = v
	default:
		return fmt.Errorf("unsupported type for JSONMap: %T", src)
	}
	return json.Unmarshal(bytes, j)
}

// Sandbox persists the container ID, metadata, and its assigned host ports.
type Sandbox struct {
	Publication      *sandbox.Publication `gorm:"-"`
	SnapshotStatus   string
	SnapshotTrigger  string
	SnapshotAttempts int
	SnapshotRetryAt  *time.Time
	SnapshotError    string
	LastSnapshotID   sandbox.SnapshotID
	SnapshotPolicy   sandbox.SnapshotPolicy `gorm:"embedded;embeddedPrefix:snapshot_"`
	ParentSnapshotID sandbox.SnapshotID
	ClonedFrom       sandbox.SandboxID
	Warm             bool                    `gorm:"not null"` // Private, unclaimed reserve. Always ephemeral until claimed.
	Ephemeral        bool                    // One-off run or idle reserve; restart must remove it even before its TTL.
	ImageRef         string                  // Display only; never used to resolve or restore an image.
	Security         *sandbox.SecurityPolicy `gorm:"serializer:json;type:text;not null;check:(json_extract(security,'$.Version') = 1 AND json_extract(security,'$.Profile') IN ('compatible','restricted') AND json_extract(security,'$.Network') IN ('default','none')) IS TRUE"`
	ID               string                  `gorm:"primaryKey;not null;check:id <> ''"`         // Stable public ID.
	NativeID         string                  `gorm:"uniqueIndex;not null;check:native_id <> ''"` // Private backend reference.
	ImageRoot        string                  // Canonical OCI root.
	ImageManifest    string                  // Selected platform manifest, distinct from native image ID.
	BaseManifest     string                  // Original OCI configuration source for descendants of a snapshot.
	NativeImage      string                  // Verified private cache handle.
	CacheVersion     string                  // Runtime version and cache translation provenance.
	RecoveryError    string                  // Private post-create compensation failure; never a public DTO.
	RuntimeKind      string                  `gorm:"not null;check:runtime_kind <> ''"`
	Isolation        string                  `gorm:"not null;check:runtime_kind <> 'docker' OR isolation IN ('default','gvisor')"`
	AttemptToken     string                  `gorm:"not null;check:attempt_token <> ''"`
	Generation       int64                   `gorm:"not null"` // Advances with each committed lifecycle transition.
	ExpiresAt        *time.Time              // Absolute deadline, not the next transient retry time.
	Name             string                  `gorm:"index"`
	Tags             map[string]string       `gorm:"-"`
	Ports            JSONMap                 `gorm:"type:json"` // e.g. {"3000/tcp": "32768"}
	Port             string                  // container port exposed, e.g. "3000/tcp"
}

// Operation is a write-ahead intent, not evidence that a native call completed.
// NativeName and Token identify even a create whose response was lost.
type Operation struct {
	FinalSample     *UsageSample `gorm:"-"`
	PreviousBoot    string
	CreatedAt       int64  `gorm:"autoCreateTime:milli;not null"`
	RetryCount      int    `gorm:"not null"`
	LastAttemptAt   int64  `gorm:"not null"`
	LastErrorCode   string `gorm:"not null"`
	StopReason      string
	SnapshotTrigger string
	StopObserved    bool
	ID              string `gorm:"primaryKey;not null;check:id <> ''"`
	RuntimeKind     string `gorm:"index;not null;check:runtime_kind <> ''"`
	PublicID        string `gorm:"index;not null;check:public_id <> ''"`
	PublicName      string `gorm:"not null"`       // Reserved public name, independent of the native recovery reference.
	NativeID        string `gorm:"index;not null"` // Empty while a create response is unknown.
	NativeName      string `gorm:"not null"`
	Token           string `gorm:"not null;check:token <> ''"`
	Kind            string `gorm:"not null;check:kind <> ''"`
	Deadline        *time.Time
}

// Command persists an executed command's metadata and result.
type Command struct {
	SessionID  int64  `gorm:"->"`
	ID         string `gorm:"primaryKey;index:idx_commands_history,priority:3"` // cmd_<hex>
	SandboxID  string `gorm:"index:idx_commands_history,priority:1"`            // Public sandbox ID
	Name       string // executable name
	Args       string `gorm:"type:json"` // JSON-encoded []string
	Cwd        string // working directory
	ExitCode   *int   // nil while running
	StartedAt  int64  `gorm:"index:idx_commands_history,priority:2"` // unix milliseconds
	FinishedAt *int64 // unix milliseconds
}
