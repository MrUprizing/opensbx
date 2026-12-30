package models

import "time"

// SnapshotPolicy applies only to persistent sandboxes. Files can contain secrets.
type SnapshotPolicy struct {
	OnStop            bool  `json:"on_stop"`
	KeepLast          int   `json:"keep_last,omitempty" minimum:"1" example:"3"`
	ExpirationSeconds int64 `json:"expiration_seconds,omitempty" minimum:"1" example:"604800"`
}

type SnapshotTree struct {
	Nodes []SnapshotNode `json:"nodes"`
}

type SnapshotNode struct {
	Snapshot      Snapshot `json:"snapshot"`
	Depth         int      `json:"depth"`
	MissingParent bool     `json:"missing_parent"`
}

type PruneRequest struct {
	DryRun  bool `json:"dry_run,omitempty"`
	Confirm bool `json:"confirm,omitempty"`
}

type PruneItem struct {
	ID        string `json:"id"`
	SandboxID string `json:"sandbox_id"`
	Size      int64  `json:"size"`
	Reason    string `json:"reason"`
}

type PruneReport struct {
	DryRun           bool        `json:"dry_run"`
	BudgetBytes      int64       `json:"budget_bytes"`
	UsedBytes        int64       `json:"used_bytes"`
	ReclaimableBytes int64       `json:"reclaimable_bytes"`
	OverBudgetBytes  int64       `json:"over_budget_bytes"`
	Candidates       []PruneItem `json:"candidates"`
	Protected        []PruneItem `json:"protected"`
	Deferred         []string    `json:"deferred"`
}

type CreateSnapshotRequest struct {
	Name string `json:"name,omitempty"`
}

// RestoreRequest is shared by direct clones and snapshot restores. Absent
// limits inherit the source. Guest ports must be published explicitly.
type RestoreRequest struct {
	Confirm        bool              `json:"confirm,omitempty"` // Required for snapshot restore; omit for direct clones.
	SnapshotPolicy *SnapshotPolicy   `json:"snapshot_policy,omitempty"`
	Name           string            `json:"name,omitempty"` // Optional name for the new sandbox.
	Tags           map[string]string `json:"tags,omitempty"` // Tags for the new sandbox.
	Security       *SecurityOptions  `json:"security,omitempty"`
	Resources      *ResourceLimits   `json:"resources,omitempty"`
	Timeout        int               `json:"timeout,omitempty"`
	Env            []string          `json:"env,omitempty"`
	Ports          []string          `json:"ports,omitempty"`
}

type Snapshot struct {
	Trigger          string         `json:"trigger" enums:"manual,stop,ttl"`
	ParentSnapshotID string         `json:"parent_snapshot_id,omitempty"`
	ClonedFrom       string         `json:"cloned_from,omitempty"`
	SourceGeneration int64          `json:"source_generation"`
	ExpiresAt        *time.Time     `json:"expires_at,omitempty"`
	KeepLast         int            `json:"keep_last,omitempty"`
	ID               string         `json:"id"`
	Name             string         `json:"name"`
	SandboxID        string         `json:"sandbox_id"`
	Runtime          string         `json:"runtime"`
	Platform         string         `json:"platform"`
	Digest           string         `json:"digest"`
	Size             int64          `json:"size"`
	CreatedAt        time.Time      `json:"created_at"`
	Security         SecurityPolicy `json:"security"`
	Resources        ResourceLimits `json:"resources"`
}
