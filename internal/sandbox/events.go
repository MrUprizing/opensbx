package sandbox

import (
	"context"
	"time"
)

type Event struct {
	ID                       int64
	Type, Reason, SnapshotID string
	OccurredAt               time.Time
	DurationMS               *int64
}

type PendingOperation struct {
	Kind, LastErrorCode string
	CreatedAt           time.Time
	LastAttemptAt       *time.Time
	RetryCount          int
}

type History struct {
	Events  []Event
	Pending *PendingOperation
}

type RecoverySummary struct {
	Pending, Retrying int
	OldestAgeSeconds  int64
}

type Diagnostics interface {
	Events(context.Context, SandboxID) (History, error)
	RecoverySummary(context.Context) (RecoverySummary, error)
}
