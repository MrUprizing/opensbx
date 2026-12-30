package database

import (
	"time"

	"opensbx/internal/sandbox"

	"gorm.io/gorm"
)

// The daemon holds the execution DB lock. Save the preference and bounded
// most-recently-used list together so a restart sees a consistent decision.
type WarmHistory struct {
	Runtime  string `gorm:"primaryKey"`
	Disabled bool
	Recent   []sandbox.WarmUsage `gorm:"serializer:json;type:text"`
}

func (r *Repository) LoadWarmHistory(runtime string) (WarmHistory, error) {
	h := WarmHistory{Runtime: runtime}
	err := r.db.Where("runtime = ?", runtime).Find(&h).Error
	return h, err
}

func (r *Repository) SaveWarmHistory(h WarmHistory) error {
	return r.db.Save(&h).Error
}

func (r *Repository) ClearWarmHistory(h WarmHistory) error {
	h.Recent = nil
	return r.db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Save(&h).Error; err != nil {
			return err
		}
		return tx.Exec("DELETE FROM image_metrics WHERE runtime_kind = ?", h.Runtime).Error
	})
}

// ClaimWarm runs under the native lifecycle lock. Only this transition may
// replace an idle deadline and transfer ownership to a persistent sandbox.
func (r *Repository) ClaimWarm(row Sandbox, ephemeral bool, now, deadline time.Time) error {
	return r.eventTransaction(true, func(tx *gorm.DB) error {
		if err := (&Repository{db: tx}).RequireIdle(row.RuntimeKind, row.NativeID); err != nil {
			return err
		}
		if err := checkName(tx, row.RuntimeKind, row.Name, row.ID); err != nil {
			return err
		}
		fields := map[string]any{"warm": false, "ephemeral": ephemeral, "expires_at": deadline, "name": row.Name}
		setSnapshotPolicy(fields, row.SnapshotPolicy)
		result := tx.Model(&Sandbox{}).
			Where("id = ? AND native_id = ? AND runtime_kind = ? AND attempt_token = ?", row.ID, row.NativeID, row.RuntimeKind, row.AttemptToken).
			Where("warm = ? AND ephemeral = ? AND expires_at > ?", true, true, now).
			Where("image_root = ? AND image_manifest = ?", row.ImageRoot, row.ImageManifest).
			Updates(fields)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return sandbox.ErrNotFound
		}
		if err := replaceTags(tx, row.ID, row.Tags); err != nil {
			return err
		}
		row.ExpiresAt = &deadline
		return publishMetadata(tx, row, true, now)
	})
}
