package models

import "time"

type SandboxEvent struct {
	ID         int64      `json:"id"`
	SandboxID  string     `json:"sandbox_id"`
	Name       string     `json:"name,omitempty"`
	SessionID  int64      `json:"session_id"`
	CommandID  string     `json:"command_id,omitempty"`
	ExitCode   *int       `json:"exit_code,omitempty"`
	ExpiresAt  *time.Time `json:"expires_at,omitempty"`
	Type       string     `json:"type"`
	Reason     string     `json:"reason"`
	OccurredAt time.Time  `json:"occurred_at"`
	DurationMS *int64     `json:"duration_ms,omitempty"`
	SnapshotID string     `json:"snapshot_id,omitempty"`
}

type SessionRecord struct {
	ID              int64      `json:"id"`
	StartedAt       time.Time  `json:"started_at"`
	EndedAt         *time.Time `json:"ended_at,omitempty"`
	Reason          string     `json:"reason,omitempty"`
	DurationMS      *int64     `json:"duration_ms,omitempty"`
	Commands        int64      `json:"commands"`
	FailedCommands  int64      `json:"failed_commands"`
	MemoryMiB       int64      `json:"memory_mib"`
	PeakMemoryBytes *int64     `json:"peak_memory_bytes,omitempty"`
	CPUNS           *int64     `json:"cpu_ns,omitempty"`
	RXBytes         *int64     `json:"rx_bytes,omitempty"`
	TXBytes         *int64     `json:"tx_bytes,omitempty"`
	SampledAt       *time.Time `json:"sampled_at,omitempty"`
}

type PendingOperation struct {
	Kind          string     `json:"kind"`
	CreatedAt     time.Time  `json:"created_at"`
	RetryCount    int        `json:"retry_count"`
	LastAttemptAt *time.Time `json:"last_attempt_at,omitempty"`
	LastErrorCode string     `json:"last_error_code,omitempty"`
}

type SandboxEvents struct {
	Events   []SandboxEvent    `json:"events"`
	Sessions []SessionRecord   `json:"sessions,omitempty"`
	Pending  *PendingOperation `json:"pending,omitempty"`
}
