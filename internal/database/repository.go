package database

import (
	"context"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"opensbx/internal/sandbox"
	"time"
)

// Repository provides CRUD operations for persisted sandboxes.
type Repository struct {
	db      *gorm.DB
	native  bool
	signals *signals
}

// NativeView translates only the adapter's view. Stored primary keys and
// command backreferences remain public IDs. Public lookups never accept aliases.
func (r *Repository) NativeView() *Repository {
	return &Repository{db: r.db, native: true, signals: r.signals}
}
func (r *Repository) PublicView() *Repository { return &Repository{db: r.db, signals: r.signals} }

func (r *Repository) FindByNativeID(id string) (*Sandbox, error) {
	var s Sandbox
	err := r.db.Where("native_id = ?", id).First(&s).Error
	if err == gorm.ErrRecordNotFound {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &s, nil
}

// Native callers must resolve an owner before using a public storage key.
func (r *Repository) resolveID(id string) (string, error) {
	if !r.native {
		return id, nil
	}
	s, err := r.FindByNativeID(id)
	if err != nil {
		return "", err
	}
	if s == nil {
		return "", sandbox.ErrNotFound
	}
	return s.ID, nil
}

// NewRepository creates a Repository backed by the given database.
func NewRepository(db *gorm.DB) *Repository {
	return &Repository{db: db, signals: &signals{}}
}

// Save creates or updates a sandbox record.
func (r *Repository) Save(s Sandbox) error {
	// A row loaded without tags must not erase them on a metadata save.
	if s.Tags == nil {
		return r.db.Save(&s).Error
	}
	return r.db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Save(&s).Error; err != nil {
			return err
		}
		return replaceTags(tx, s.ID, s.Tags)
	})
}

// CreateOwnership is insert-only: a newly created native resource must never
// overwrite an existing public identity or its historical metadata.
func (r *Repository) CreateOwnership(s Sandbox) error {
	return r.db.Transaction(func(tx *gorm.DB) error { return insertOwner(tx, s) })
}

func insertOwner(tx *gorm.DB, s Sandbox) error {
	if err := tx.Create(&s).Error; err != nil {
		return err
	}
	return insertTags(tx, s.ID, s.Tags)
}

// FindByID looks up a public ID, or a native reference in an adapter-only view.
func (r *Repository) FindByID(id string) (*Sandbox, error) {
	if r.native {
		s, err := r.FindByNativeID(id)
		if s != nil {
			s.ID = s.NativeID
		}
		return s, err
	}
	var s Sandbox
	if err := r.db.First(&s, "id = ?", id).Error; err != nil {
		if err == gorm.ErrRecordNotFound {
			return nil, nil
		}
		return nil, err
	}
	return &s, nil
}

type inventoryKey struct{ db *gorm.DB }

// Public queries share one visibility predicate. A rollback can change a
// create intent to delete before removing its unadopted owner.
func published(tx *gorm.DB) *gorm.DB {
	return tx.Where("warm = ? AND recovery_error = ?", false, "").
		Where("NOT EXISTS (SELECT 1 FROM operations WHERE public_id = sandboxes.id AND kind = 'create')")
}

func (r *Repository) PublishedOwner(id string) (*Sandbox, error) {
	var row Sandbox
	err := published(r.db).First(&row, "id = ?", id).Error
	if err == gorm.ErrRecordNotFound {
		return nil, sandbox.ErrNotFound
	}
	return &row, err
}

// ListInventory pins public ownership for one List call, including native
// enrichment. Never use this read-only snapshot for authorization or mutations.
// No transaction is held while the runtime performs IO.
func (r *Repository) ListInventory(ctx context.Context) (context.Context, []Sandbox, error) {
	key := inventoryKey{r.db}
	if rows, ok := ctx.Value(key).([]Sandbox); ok {
		return ctx, rows, nil
	}
	var rows []Sandbox
	if err := published(r.db.WithContext(ctx)).Find(&rows).Error; err != nil {
		return ctx, nil, err
	}
	return context.WithValue(ctx, key, rows), rows, nil
}

// FindAll returns all persisted sandboxes.
func (r *Repository) FindAll() ([]Sandbox, error) {
	var sandboxes []Sandbox
	if err := r.db.Find(&sandboxes).Error; err != nil {
		return nil, err
	}
	if r.native {
		for i := range sandboxes {
			sandboxes[i].ID = sandboxes[i].NativeID
		}
	}
	return sandboxes, nil
}

// UpdatePorts updates the port mappings for an existing sandbox.
func (r *Repository) UpdatePorts(id string, ports JSONMap) error {
	id, err := r.resolveID(id)
	if err != nil {
		return err
	}
	return r.db.Model(&Sandbox{}).Where("id = ?", id).Update("ports", ports).Error
}

// Delete removes a sandbox record using the selected view's identity.
func (r *Repository) Delete(id string) error {
	id, err := r.resolveID(id)
	if err != nil {
		return err
	}
	return r.db.Delete(&Sandbox{}, "id = ?", id).Error
}

// DeleteSandbox removes ownership and history in the same transaction.
func (r *Repository) DeleteSandbox(id string) error {
	return r.eventTransaction(true, func(tx *gorm.DB) error {
		stored, err := (&Repository{db: tx, native: r.native}).resolveID(id)
		if err != nil {
			return err
		}
		repo := NewRepository(tx)
		if err := appendEvent(tx, stored, "deleted", "removed", time.Now(), nil, ""); err != nil {
			return err
		}
		if err := repo.DeleteCommandsBySandbox(stored); err != nil {
			return err
		}
		return repo.Delete(stored)
	})
}

// SaveCommand creates a new command record.
func (r *Repository) SaveCommand(cmd Command) error {
	id, err := r.resolveID(cmd.SandboxID)
	if err != nil {
		return err
	}
	cmd.SandboxID = id
	return r.db.Create(&cmd).Error
}

// FindCommandByID returns a command by ID, or nil if not found.
func (r *Repository) FindCommandByID(id string) (*Command, error) {
	var cmd Command
	if err := r.db.First(&cmd, "id = ?", id).Error; err != nil {
		if err == gorm.ErrRecordNotFound {
			return nil, nil
		}
		return nil, err
	}
	if r.native {
		owner, err := r.PublicView().FindByID(cmd.SandboxID)
		if err != nil {
			return nil, err
		}
		if owner == nil {
			return nil, sandbox.ErrNotFound
		}
		cmd.SandboxID = owner.NativeID
	}
	return &cmd, nil
}

// FindCommandPage returns commands in chronological order and a cursor if more remain.
func (r *Repository) FindCommandPage(sandboxID string, page sandbox.CommandPage) ([]Command, *sandbox.CommandCursor, error) {
	if page.Limit < 1 || page.Limit > sandbox.MaxCommandPageSize {
		return nil, nil, sandbox.ErrInvalidInput
	}
	stored, err := r.resolveID(sandboxID)
	if err != nil {
		return nil, nil, err
	}
	query := r.db.Where("sandbox_id = ?", stored).Order("started_at ASC, id ASC")
	if after := page.After; after != nil {
		query = query.Where("(started_at, id) > (?, ?)", after.StartedAt, string(after.ID))
	}
	var cmds []Command
	if err := query.Limit(page.Limit + 1).Find(&cmds).Error; err != nil {
		return nil, nil, err
	}
	var next *sandbox.CommandCursor
	if len(cmds) > page.Limit {
		cmds = cmds[:page.Limit]
		last := &cmds[len(cmds)-1]
		next = &sandbox.CommandCursor{StartedAt: last.StartedAt, ID: sandbox.CommandID(last.ID)}
	}
	if r.native {
		for i := range cmds {
			cmds[i].SandboxID = sandboxID
		}
	}
	return cmds, next, nil
}

// UpdateCommandFinished marks a command as finished with its exit code.
func (r *Repository) UpdateCommandFinished(id string, exitCode int, finishedAt int64) error {
	return r.eventTransaction(false, func(tx *gorm.DB) error {
		var row Command
		q := tx.Model(&row).Clauses(clause.Returning{Columns: []clause.Column{{Name: "sandbox_id"}, {Name: "session_id"}, {Name: "started_at"}}}).
			Where("id = ? AND exit_code IS NULL", id).Updates(map[string]any{"exit_code": exitCode, "finished_at": finishedAt})
		if q.Error != nil || q.RowsAffected == 0 || row.SessionID == 0 {
			return q.Error
		}
		duration := max(0, finishedAt-row.StartedAt)
		return insertEvent(tx, sandbox.Event{SandboxID: row.SandboxID, SessionID: row.SessionID, Type: "command.completed", CommandID: id, ExitCode: &exitCode, OccurredAt: time.UnixMilli(finishedAt), DurationMS: &duration})
	})
}

// DeleteCommandsBySandbox removes all command records for a sandbox.
func (r *Repository) DeleteCommandsBySandbox(sandboxID string) error {
	sandboxID, err := r.resolveID(sandboxID)
	if err != nil {
		return err
	}
	return r.db.Where("sandbox_id = ?", sandboxID).Delete(&Command{}).Error
}
