package database

import (
	"database/sql"
	"errors"
	"time"

	"opensbx/internal/sandbox"

	"gorm.io/gorm"
)

// Keep inspection-only fields off the ownership and routing read paths.
// Both adoption and warm assignment call this inside the publication transaction.
func publishMetadata(tx *gorm.DB, row Sandbox, warm bool, now time.Time) error {
	p := row.Publication
	if p == nil || p.Started.IsZero() {
		return nil
	}
	source := "image"
	w := p.Workspace
	switch {
	case w.Destination != "":
		source = "workspace"
	case row.ClonedFrom != "":
		source = "clone"
	case row.ParentSnapshotID != "":
		source = "snapshot"
	}
	duration := max(0, now.Sub(p.Started).Milliseconds())
	deadline, warning := sessionDeadline(row.ExpiresAt)
	err := tx.Exec(`INSERT INTO sandbox_metadata
		(sandbox_id,runtime_kind,name,deadline_ms,warning_ms, created_at, last_started_at, active_since_ms, cpu_limit, memory_mib, initial_ttl_seconds,
		 provisioning_duration_ms, prewarmed, source_type, workspace_commit, workspace_destination,
		 workspace_size_bytes, workspace_digest)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, NULLIF(?, ''), NULLIF(?, ''), NULLIF(?, 0), NULLIF(?, ''))`,
		row.ID, row.RuntimeKind, row.Name, deadline, warning, now.UTC(), now.UTC(), now.UnixMilli(), p.Resources.CPUs, p.Resources.MemoryMB, int64(p.TTL/time.Second),
		duration, warm, source, w.Commit, w.Destination, w.SizeBytes, w.Digest).Error
	if err != nil {
		return err
	}
	var baseline *sandbox.Counters
	if warm {
		baseline = &p.Baseline
	}
	if err := openSession(tx, row.ID, baseline); err != nil {
		return err
	}
	reason := source
	if warm {
		reason = "prewarmed"
	}
	if source == "image" && row.ImageRoot != "" {
		if err := recordCreation(tx, row, now, duration, warm, !warm && p.WarmAttempted); err != nil {
			return err
		}
	}
	if err := appendEvent(tx, row.ID, "created", reason, now, &duration, ""); err != nil {
		return err
	}
	if source == "image" && p.HistoryImage != nil {
		return rememberImage(tx, row.RuntimeKind, *p.HistoryImage, now)
	}
	return nil
}

func (r *Repository) Metadata(id string) (sandbox.Metadata, error) {
	var m sandbox.Metadata
	w := &m.Workspace
	a := &m.Activity
	err := r.db.Raw(`SELECT created_at, last_started_at, last_stopped_at, stop_reason,
		cpu_limit, memory_mib, initial_ttl_seconds, provisioning_duration_ms, prewarmed, source_type,
		coalesce(workspace_commit,''), coalesce(workspace_destination,''), coalesce(workspace_size_bytes,0),
		coalesce(workspace_digest,''), active_time_ms, active_since_ms, peak_memory_bytes,
		commands,failed_commands
		FROM sandbox_metadata WHERE sandbox_id = ?`, id).Row().Scan(
		&m.CreatedAt, &m.LastStartedAt, &m.LastStoppedAt, &m.StopReason, &m.InitialResources.CPUs,
		&m.InitialResources.MemoryMB, &m.InitialTTLSeconds, &m.ProvisioningDurationMS, &m.Prewarmed,
		&m.SourceType, &w.Commit, &w.Destination, &w.SizeBytes, &w.Digest,
		&a.ActiveTimeMS, &a.ActiveSinceMS, &a.PeakMemoryBytes, &a.Commands, &a.FailedCommands)
	if errors.Is(err, sql.ErrNoRows) {
		return m, nil
	}
	return m, err
}
