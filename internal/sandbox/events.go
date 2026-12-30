package sandbox

import (
	"context"
	"time"
)

type Event struct {
	ID                         int64
	SandboxID, Name, CommandID string
	SessionID                  int64
	ExitCode                   *int
	ExpiresAt                  *time.Time
	Type, Reason, SnapshotID   string
	OccurredAt                 time.Time
	DurationMS                 *int64
}

type SessionRecord struct {
	ID                       int64
	StartedAt                time.Time
	EndedAt                  *time.Time
	Reason                   string
	DurationMS               *int64
	Commands, FailedCommands int64
}

type PendingOperation struct {
	Kind, LastErrorCode string
	CreatedAt           time.Time
	LastAttemptAt       *time.Time
	RetryCount          int
}

type History struct {
	Events   []Event
	Sessions []SessionRecord
	Pending  *PendingOperation
}

type RecoverySummary struct {
	Pending, Retrying int
	OldestAgeSeconds  int64
}

type Diagnostics interface {
	Events(context.Context, SandboxID) (History, error)
	RecoverySummary(context.Context) (RecoverySummary, error)
}
