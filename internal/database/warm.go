package database

import (
	"database/sql"
	"time"

	"opensbx/internal/sandbox"

	"gorm.io/gorm"
)

// WarmNativeID is only a lock key. The caller must revalidate the full owner
// after taking the native lock, even for a discard.
func (r *Repository) WarmNativeID(id string) (string, error) {
	var native string
	err := r.db.Raw("SELECT native_id FROM sandboxes WHERE id=? AND warm=1", id).Row().Scan(&native)
	if err == sql.ErrNoRows {
		return "", sandbox.ErrNotFound
	}
	return native, err
}

const noAttachments = `NOT EXISTS (SELECT 1 FROM volume_attachments WHERE sandbox_id=sandboxes.id)`

// WarmOwner excludes even dangling attachments before native work. Discard
// still uses the ordinary owner lookup so rejected reserves can be removed.
func (r *Repository) WarmOwner(native string) (*Sandbox, error) {
	return (&Repository{db: r.db.Where("warm=1 AND " + noAttachments)}).FindByNativeID(native)
}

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
		if err := (&Repository{db: tx}).RequireOwnerIdle(&row); err != nil {
			return err
		}
		if err := checkName(tx, row.RuntimeKind, row.Name, row.ID); err != nil {
			return err
		}
		p := row.SnapshotPolicy
		result := tx.Exec(`UPDATE sandboxes SET warm=0, ephemeral=?, expires_at=?, name=?,
			snapshot_on_stop=?, snapshot_keep_last=?, snapshot_expiration=?
			WHERE id=? AND native_id=? AND runtime_kind=? AND attempt_token=?
			AND warm=1 AND ephemeral=1 AND expires_at>? AND image_root=? AND image_manifest=?
			AND `+noAttachments,
			ephemeral, deadline, row.Name, p.OnStop, p.KeepLast, p.Expiration,
			row.ID, row.NativeID, row.RuntimeKind, row.AttemptToken, now, row.ImageRoot, row.ImageManifest)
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
