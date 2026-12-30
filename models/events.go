package models

import "time"

type SandboxEvent struct {
	ID         int64     `json:"id"`
	Type       string    `json:"type"`
	Reason     string    `json:"reason"`
	OccurredAt time.Time `json:"occurred_at"`
	DurationMS *int64    `json:"duration_ms,omitempty"`
	SnapshotID string    `json:"snapshot_id,omitempty"`
}

type PendingOperation struct {
	Kind          string     `json:"kind"`
	CreatedAt     time.Time  `json:"created_at"`
	RetryCount    int        `json:"retry_count"`
	LastAttemptAt *time.Time `json:"last_attempt_at,omitempty"`
	LastErrorCode string     `json:"last_error_code,omitempty"`
}

type SandboxEvents struct {
	Events  []SandboxEvent    `json:"events"`
	Pending *PendingOperation `json:"pending,omitempty"`
}
