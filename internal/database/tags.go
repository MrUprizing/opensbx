package database

import (
	"context"

	"opensbx/internal/sandbox"

	"gorm.io/gorm"
)

// The primary key supports reading/replacing an owner's tags. The covering
// index finds public IDs for exact key/value filters in either runtime.
type sandboxTag struct {
	SandboxID string `gorm:"primaryKey;index:idx_sandbox_tags_lookup,priority:3"`
	Key       string `gorm:"primaryKey;index:idx_sandbox_tags_lookup,priority:1"`
	Value     string `gorm:"not null;index:idx_sandbox_tags_lookup,priority:2"`
}

func insertTags(tx *gorm.DB, id string, tags map[string]string) error {
	if len(tags) == 0 {
		return nil
	}
	if err := sandbox.ValidateTags(tags); err != nil {
		return err
	}
	rows := make([]sandboxTag, 0, len(tags))
	for k, v := range tags {
		rows = append(rows, sandboxTag{SandboxID: id, Key: k, Value: v})
	}
	return tx.Create(&rows).Error
}

func replaceTags(tx *gorm.DB, id string, tags map[string]string) error {
	if err := tx.Delete(&sandboxTag{}, "sandbox_id = ?", id).Error; err != nil {
		return err
	}
	return insertTags(tx, id, tags)
}

// SetTags replaces the entire set for a confirmed public ID. An empty set
// clears it; pending lifecycle work excludes concurrent metadata changes.
func (r *Repository) SetTags(runtime, id string, tags map[string]string) error {
	return r.db.Transaction(func(tx *gorm.DB) error {
		row, err := NewRepository(tx).FindByID(id)
		if err != nil {
			return err
		}
		if row == nil || row.RuntimeKind != runtime {
			return sandbox.ErrNotFound
		}
		pending, err := metadataPending(tx, runtime, row.Name, row)
		if err != nil {
			return err
		}
		if pending || row.unavailable() {
			return sandbox.ErrConflict
		}
		return replaceTags(tx, id, tags)
	})
}

// Tags is keyed by public ID, including when invoked through a native view.
func (r *Repository) Tags(id string) (map[string]string, error) {
	var rows []sandboxTag
	if err := r.db.Where("sandbox_id = ?", id).Find(&rows).Error; err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, nil
	}
	tags := make(map[string]string, len(rows))
	for _, tag := range rows {
		tags[tag.Key] = tag.Value
	}
	return tags, nil
}

// ListTagged pins only matching owners for native enrichment. Both queries
// observe the same snapshot, with no native IO and no per-owner tag reads.
func (r *Repository) ListTagged(ctx context.Context, runtime string, filters map[string]string) (context.Context, []Sandbox, error) {
	if err := sandbox.ValidateTags(filters); err != nil {
		return ctx, nil, err
	}
	var rows []Sandbox
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		visible := runtimeOwners(tx, runtime).Where("warm = ? OR warm IS NULL", false)
		for k, v := range filters {
			match := tx.Model(&sandboxTag{}).Select("sandbox_id").Where("key = ? AND value = ?", k, v)
			visible = visible.Where("id IN (?)", match)
		}
		if err := visible.Session(&gorm.Session{}).Find(&rows).Error; err != nil || len(rows) == 0 {
			return err
		}
		query := tx.Where("sandbox_id IN (?)", visible.Select("id"))
		var tags []sandboxTag
		if err := query.Find(&tags).Error; err != nil {
			return err
		}
		byID := make(map[string]*Sandbox, len(rows))
		for i := range rows {
			byID[rows[i].ID] = &rows[i]
		}
		for _, tag := range tags {
			row := byID[tag.SandboxID]
			if row.Tags == nil {
				row.Tags = make(map[string]string)
			}
			row.Tags[tag.Key] = tag.Value
		}
		return nil
	})
	if err != nil {
		return ctx, nil, err
	}
	return context.WithValue(ctx, inventoryKey{r.db}, rows), rows, nil
}
