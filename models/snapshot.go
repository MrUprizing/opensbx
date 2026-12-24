package models

import "time"

type CreateSnapshotRequest struct {
	Name string `json:"name,omitempty"`
}

// RestoreRequest is shared by direct clones and snapshot restores. Absent
// limits inherit the source. Guest ports must be published explicitly.
type RestoreRequest struct {
	Name      string            `json:"name,omitempty"` // Optional name for the new sandbox.
	Tags      map[string]string `json:"tags,omitempty"` // Tags for the new sandbox.
	Security  *SecurityOptions  `json:"security,omitempty"`
	Resources *ResourceLimits   `json:"resources,omitempty"`
	Timeout   int               `json:"timeout,omitempty"`
	Env       []string          `json:"env,omitempty"`
	Ports     []string          `json:"ports,omitempty"`
}

type Snapshot struct {
	ID        string         `json:"id"`
	Name      string         `json:"name"`
	SandboxID string         `json:"sandbox_id"`
	Runtime   string         `json:"runtime"`
	Platform  string         `json:"platform"`
	Digest    string         `json:"digest"`
	Size      int64          `json:"size"`
	CreatedAt time.Time      `json:"created_at"`
	Security  SecurityPolicy `json:"security"`
	Resources ResourceLimits `json:"resources"`
}
