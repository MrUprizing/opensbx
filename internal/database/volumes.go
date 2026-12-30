package database

import (
	"errors"
	"fmt"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"opensbx/internal/sandbox"
)

// Versions share the same lifecycle as their parent but own independent
// storage. An unpublished row is a durable cleanup intent, including when
// the daemon never received the result of a native create.
type Volume struct {
	ID          string `gorm:"primaryKey;not null"`
	Token       string `gorm:"not null"`
	Runtime     string `gorm:"not null;uniqueIndex:volume_name"`
	ParentID    string `gorm:"not null;uniqueIndex:volume_name"`
	Name        string `gorm:"not null;uniqueIndex:volume_name"`
	SizeMiB     int64  `gorm:"column:size_mib;not null"`
	CapacityMiB int64  `gorm:"column:capacity_mib;not null"`
	Ready       bool   `gorm:"not null"`
	CreatedAt   time.Time
}

func (v Volume) Ref() sandbox.VolumeRef {
	return sandbox.VolumeRef{ID: v.ID, Token: v.Token, SizeMiB: v.SizeMiB, CapacityMiB: v.CapacityMiB}
}

type volumeAttachment struct {
	SandboxID   string `gorm:"primaryKey;not null"`
	VolumeID    string `gorm:"primaryKey;not null;index"`
	Destination string `gorm:"not null"`
	ReadOnly    bool   `gorm:"not null"`
}

func (r *Repository) FindVolume(runtime, parent, ref string) (Volume, error) {
	var v Volume
	err := r.db.Where("runtime = ? AND parent_id = ? AND ready = ? AND (id = ? OR name = ?)", runtime, parent, true, ref, ref).First(&v).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return Volume{}, sandbox.ErrVolumeNotFound
	}
	return v, err
}

func (r *Repository) Volumes(runtime, parent string, ready bool) ([]Volume, error) {
	var rows []Volume
	q := r.db.Where("runtime = ? AND ready = ?", runtime, ready)
	if ready {
		q = q.Where("parent_id = ?", parent)
	}
	err := q.Order("name, id").Find(&rows).Error
	return rows, err
}

func (r *Repository) VolumeUsers(id string, publishedOnly bool) ([]string, error) {
	var ids []string
	q := r.db.Model(&volumeAttachment{}).Where("volume_id = ?", id)
	if publishedOnly {
		q = q.Where("sandbox_id IN (?)", published(r.db.Model(&Sandbox{})).Select("id"))
	}
	err := q.Order("sandbox_id").Pluck("sandbox_id", &ids).Error
	return ids, err
}

// Pin the source against new writers and start/restart before the service
// inspects the native state. Already pending mutations preclude capture.
func (r *Repository) ReserveVolume(v *Volume) error {
	return r.db.Transaction(func(tx *gorm.DB) error {
		if v.ParentID != "" {
			repo := &Repository{db: tx}
			if _, err := repo.FindVolume(v.Runtime, "", v.ParentID); err != nil {
				return err
			}
			var n int64
			if err := tx.Model(&Operation{}).Where("public_id IN (?)", tx.Model(&volumeAttachment{}).Select("sandbox_id").Where("volume_id = ?", v.ParentID)).Count(&n).Error; err != nil {
				return err
			}
			if n != 0 {
				return fmt.Errorf("%w: writer has a pending operation", sandbox.ErrConflict)
			}
		}
		result := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(v)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return fmt.Errorf("%w: volume name reserved", sandbox.ErrConflict)
		}
		return nil
	})
}

func (r *Repository) PublishVolume(v Volume) error {
	result := r.db.Model(&Volume{}).Where("id = ? AND token = ? AND ready = ?", v.ID, v.Token, false).Updates(map[string]any{"ready": true, "capacity_mib": v.CapacityMiB})
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != 1 {
		return sandbox.ErrConflict
	}
	return nil
}

func (r *Repository) UnpublishVolume(v Volume) error {
	result := r.db.Model(&Volume{}).Where("id = ? AND token = ? AND ready = ?", v.ID, v.Token, true).
		Where("NOT EXISTS (SELECT 1 FROM volume_attachments WHERE volume_id = ?)", v.ID).
		Where("NOT EXISTS (SELECT 1 FROM volumes WHERE parent_id = ?)", v.ID).Update("ready", false)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != 1 {
		return fmt.Errorf("%w: volume in use, has versions or is being removed", sandbox.ErrConflict)
	}
	return nil
}

func (r *Repository) ForgetVolume(v Volume) error {
	return r.db.Where("id = ? AND token = ? AND ready = ?", v.ID, v.Token, false).Delete(&Volume{}).Error
}

func checkVolumeCopies(tx *gorm.DB, id string) error {
	var n int64
	if err := tx.Model(&Volume{}).Where("ready = ? AND parent_id IN (?)", false, tx.Model(&volumeAttachment{}).Select("volume_id").Where("sandbox_id = ?", id)).Count(&n).Error; err != nil {
		return err
	}
	if n != 0 {
		return fmt.Errorf("%w: volume version operation pending", sandbox.ErrConflict)
	}
	return nil
}

func attachVolumes(tx *gorm.DB, op Operation, mounts []sandbox.ResolvedMount) error {
	for _, m := range mounts {
		var row Volume
		err := tx.Where("id = ? AND runtime = ? AND ready = ?", m.Ref.ID, op.RuntimeKind, true).First(&row).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return sandbox.ErrVolumeNotFound
		}
		if err != nil {
			return err
		}
		if row.Ref() != m.Ref || m.ReadOnly != (row.ParentID != "") {
			return sandbox.ErrConflict
		}
		a := volumeAttachment{SandboxID: op.PublicID, VolumeID: row.ID, Destination: m.Destination, ReadOnly: m.ReadOnly}
		result := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&a)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return fmt.Errorf("%w: volume already attached", sandbox.ErrConflict)
		}
	}
	if len(mounts) == 0 {
		return nil
	}
	return checkVolumeCopies(tx, op.PublicID)
}

// VolumeMounts always accepts a public sandbox ID, including during creation.
func (r *Repository) VolumeMounts(publicID string) ([]sandbox.ResolvedMount, error) {
	var rows []struct {
		Volume                  `gorm:"embedded"`
		ParentName, Destination string
		ReadOnly                bool
	}
	err := r.db.Table("volume_attachments AS a").
		Select("v.*, p.name AS parent_name, a.destination, a.read_only").
		Joins("LEFT JOIN volumes AS v ON v.id = a.volume_id").
		Joins("LEFT JOIN volumes AS p ON p.id = v.parent_id AND p.ready = ?", true).
		Where("a.sandbox_id = ?", publicID).Order("a.destination").Scan(&rows).Error
	if err != nil {
		return nil, err
	}
	var mounts []sandbox.ResolvedMount
	for _, row := range rows {
		if !row.Ready || !row.Ref().Valid() || row.ReadOnly != (row.ParentID != "") || row.ReadOnly && row.ParentName == "" {
			return nil, errors.New("inconsistent volume attachment")
		}
		m := sandbox.Mount{Volume: row.Name, Destination: row.Destination, ReadOnly: row.ReadOnly}
		if row.ReadOnly {
			m.Volume, m.Version = row.ParentName, row.Name
		}
		mounts = append(mounts, sandbox.ResolvedMount{Mount: m, Ref: row.Ref()})
	}
	return mounts, nil
}
