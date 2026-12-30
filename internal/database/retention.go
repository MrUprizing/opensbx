package database

import "gorm.io/gorm"

// WithRetention serializes planning and unpublication with stop completion.
// The caller holds the restore-pin lock and does no native or filesystem I/O.
func (r *Repository) WithRetention(apply func(*Repository) error) error {
	return r.db.Transaction(func(tx *gorm.DB) error {
		return apply(&Repository{db: tx})
	})
}

func (r *Repository) ProtectedCaptures() ([]string, error) {
	var ids []string
	err := r.db.Model(&Sandbox{}).Where(`last_snapshot_id <> '' AND
		(snapshot_status IN ('pending','failed') OR EXISTS
		(SELECT 1 FROM operations WHERE public_id = sandboxes.id AND snapshot_trigger <> ''))`).
		Pluck("last_snapshot_id", &ids).Error
	return ids, err
}
