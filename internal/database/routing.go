package database

import (
	"opensbx/internal/sandbox"

	"gorm.io/gorm"
)

func runtimeOwners(tx *gorm.DB, runtime string) *gorm.DB {
	return tx.Model(&Sandbox{}).Where("runtime_kind = ?", runtime)
}

// ResolveTarget uses the same visibility snapshot as List. Two matches are
// enough to report ambiguity, even for a prefix shared by the entire inventory.
func (r *Repository) ResolveTarget(runtime, target string) ([]sandbox.Identity, error) {
	var matches []sandbox.Identity
	err := r.db.Transaction(func(tx *gorm.DB) error {
		visible := published(runtimeOwners(tx, runtime)).Select("id", "name").Limit(2).Session(&gorm.Session{})
		if err := visible.Where("id = ? OR name = ?", target, target).Find(&matches).Error; err != nil || len(matches) != 0 {
			return err
		}
		// Public IDs are ASCII. A binary range uses the primary key index
		// and treats wildcard characters in the target literally.
		return visible.Where("id >= ? AND id < ?", target, target+"\x7f").Order("id").Find(&matches).Error
	})
	return matches, err
}

// A name may be reserved before a native ID is known.
// Public IDs are global; native IDs, attempt tokens and names are runtime-local.
func metadataPending(tx *gorm.DB, runtime, name string, owner *Sandbox) (bool, error) {
	query := tx.Model(&Operation{}).Where("runtime_kind = ? AND public_name <> '' AND public_name = ?", runtime, name)
	if owner != nil {
		query = query.Or("public_id = ? OR (runtime_kind = ? AND (native_id = ? OR token = ?))",
			owner.ID, runtime, owner.NativeID, owner.AttemptToken)
	}
	var count int64
	err := query.Count(&count).Error
	return count != 0, err
}

// checkName runs in the same transaction as the reservation or warm claim.
// A reserve may retain its existing name, but never take another owner's.
func checkName(tx *gorm.DB, runtime, name, reserveID string) error {
	if name == "" {
		return nil
	}
	query := runtimeOwners(tx, runtime).Where("name = ?", name)
	if reserveID != "" {
		query = query.Where("id <> ?", reserveID)
	}
	var count int64
	if err := query.Count(&count).Error; err != nil {
		return err
	}
	if count != 0 {
		return sandbox.ErrConflict
	}
	pending, err := metadataPending(tx, runtime, name, nil)
	if pending {
		return sandbox.ErrConflict
	}
	return err
}

func namedRow(tx *gorm.DB, runtime, name string) (*Sandbox, error) {
	var rows []Sandbox
	err := runtimeOwners(tx, runtime).Where("name <> '' AND name = ?", name).Limit(2).Find(&rows).Error
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	if len(rows) != 1 {
		return nil, sandbox.ErrConflict
	}
	return &rows[0], nil
}

func (s Sandbox) unavailable() bool {
	return s.Warm || s.Ephemeral || s.RecoveryError != ""
}

// NamedOwner reads confirmation and tags from one snapshot. Expiry and
// native state are checked by the service after this transaction ends.
func (r *Repository) NamedOwner(runtime, name string) (*Sandbox, error) {
	var owner *Sandbox
	err := r.db.Transaction(func(tx *gorm.DB) error {
		row, err := namedRow(tx, runtime, name)
		if err != nil {
			return err
		}
		pending, err := metadataPending(tx, runtime, name, row)
		if err != nil {
			return err
		}
		if pending || (row != nil && row.unavailable()) {
			return sandbox.ErrConflict
		}
		if row != nil {
			row.Tags, err = NewRepository(tx).Tags(row.ID)
		}
		owner = row
		return err
	})
	if err != nil {
		return nil, err
	}
	return owner, nil
}

// FindRoutingState reads public ownership and its pending work in one short DB
// snapshot. Admission policy belongs to the service, not to native adapters.
func (r *Repository) FindRoutingState(name, runtime string) (owner *Sandbox, pending bool, err error) {
	err = r.db.Transaction(func(tx *gorm.DB) error {
		var err error
		owner, err = namedRow(tx, runtime, name)
		if err != nil || owner == nil {
			return err
		}
		pending, err = metadataPending(tx, runtime, name, owner)
		return err
	})
	return
}
