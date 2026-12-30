package database

import (
	"errors"
	"time"

	"opensbx/internal/sandbox"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

func setSnapshotPolicy(fields map[string]any, policy sandbox.SnapshotPolicy) {
	fields["snapshot_on_stop"] = policy.OnStop
	fields["snapshot_keep_last"] = policy.KeepLast
	fields["snapshot_expiration"] = policy.Expiration
}

// Ready is the publication boundary. Before capture and after unpublication,
// the row is a durable intent to remove its private directory on recovery.
type Snapshot struct {
	Trigger          string
	ParentSnapshotID sandbox.SnapshotID
	ClonedFrom       sandbox.SandboxID
	SourceGeneration int64
	ExpiresAt        *time.Time
	KeepLast         int
	ID               string `gorm:"primaryKey"`
	Name             string `gorm:"uniqueIndex"`
	Version          int
	Ready            bool
	SandboxID        string
	Runtime          string
	BaseManifest     string
	Platform         sandbox.Platform `gorm:"serializer:json;type:text"`
	Digest           string
	Size             int64
	CreatedAt        time.Time
	Security         sandbox.SecurityPolicy `gorm:"serializer:json;type:text"`
	Resources        sandbox.ResourceLimits `gorm:"serializer:json;type:text"`
}

func (r *Repository) ReserveSnapshot(row *Snapshot) error {
	result := r.db.Clauses(clause.OnConflict{DoNothing: true}).Create(row)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != 1 {
		return sandbox.ErrSnapshotConflict
	}
	return nil
}

func (r *Repository) PublishSnapshot(row Snapshot) error {
	return r.eventTransaction(false, func(tx *gorm.DB) error { return publishSnapshot(tx, row) })
}

func publishSnapshot(tx *gorm.DB, row Snapshot) error {
	row.Ready = true
	result := tx.Model(&Snapshot{}).Where("id = ? AND ready = ?", row.ID, false).
		Select("Ready", "Digest", "Size", "Resources").Updates(&row)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != 1 {
		return sandbox.ErrSnapshotConflict
	}
	now := time.Now()
	duration := max(0, now.Sub(row.CreatedAt).Milliseconds())
	return appendEvent(tx, row.SandboxID, "snapshot", row.Trigger, now, &duration, row.ID)
}

func (r *Repository) FindSnapshot(ref string) (Snapshot, error) {
	var row Snapshot
	err := r.db.Where("ready = ? AND (id = ? OR name = ?)", true, ref, ref).First(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return Snapshot{}, sandbox.ErrSnapshotNotFound
	}
	return row, err
}

func (r *Repository) Snapshots(ready bool) ([]Snapshot, error) {
	var rows []Snapshot
	err := r.db.Where("ready = ?", ready).Order("created_at DESC, id").Find(&rows).Error
	return rows, err
}

func (r *Repository) UnpublishSnapshot(id string) error {
	result := r.db.Model(&Snapshot{}).Where("id = ? AND ready = ?", id, true).Update("ready", false)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != 1 {
		return sandbox.ErrSnapshotNotFound
	}
	return nil
}

func (r *Repository) ForgetSnapshot(id string) error {
	return r.db.Where("id = ? AND ready = ?", id, false).Delete(&Snapshot{}).Error
}
