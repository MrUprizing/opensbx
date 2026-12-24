package database

import (
	"context"
	"slices"

	"gorm.io/gorm"
	"opensbx/internal/sandbox"
)

// Repository provides CRUD operations for persisted sandboxes.
type Repository struct {
	db     *gorm.DB
	native bool
}

// NativeView translates only the adapter's view. Stored primary keys and
// command backreferences remain public IDs. Public lookups never accept aliases.
func (r *Repository) NativeView() *Repository { return &Repository{db: r.db, native: true} }
func (r *Repository) PublicView() *Repository { return &Repository{db: r.db} }
func (s Sandbox) RuntimeID() string {
	if s.NativeID != "" {
		return s.NativeID
	}
	return s.ID
}

func (r *Repository) FindByNativeID(id string) (*Sandbox, error) {
	var s Sandbox
	err := r.db.Where("native_id = ? OR ((native_id = '' OR native_id IS NULL) AND id = ?)", id, id).First(&s).Error
	if err == gorm.ErrRecordNotFound {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &s, nil
}

// resolveID returns the stored key and any owner read during native translation.
// Public operations and orphaned command references use the supplied key as-is.
func (r *Repository) resolveID(id string) (string, *Sandbox, error) {
	if !r.native {
		return id, nil, nil
	}
	s, err := r.FindByNativeID(id)
	if err != nil || s == nil {
		return id, nil, err
	}
	return s.ID, s, nil
}

// NewRepository creates a Repository backed by the given database.
func NewRepository(db *gorm.DB) *Repository {
	return &Repository{db: db}
}

// Save creates or updates a sandbox record.
func (r *Repository) Save(s Sandbox) error {
	if r.native && (s.NativeID == "" || s.ID == s.NativeID) {
		stored, err := r.FindByNativeID(s.ID)
		if err != nil {
			return err
		}
		if stored != nil {
			s.ID = stored.ID
			if s.NativeID == "" {
				s.NativeID = stored.NativeID
			}
		}
	}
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
			s.ID = s.RuntimeID()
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

// ListInventory pins public ownership for one List call, including native
// enrichment. Never use this read-only snapshot for authorization or mutations.
// No transaction is held while the runtime performs IO.
func (r *Repository) ListInventory(ctx context.Context) (context.Context, []Sandbox, error) {
	key := inventoryKey{r.db}
	if rows, ok := ctx.Value(key).([]Sandbox); ok {
		return ctx, rows, nil
	}
	rows, err := r.PublicView().WithContext(ctx).FindAll()
	if err != nil {
		return ctx, nil, err
	}
	rows = slices.DeleteFunc(rows, func(row Sandbox) bool { return row.Warm })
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
			sandboxes[i].ID = sandboxes[i].RuntimeID()
		}
	}
	return sandboxes, nil
}

// UpdatePorts updates the port mappings for an existing sandbox.
func (r *Repository) UpdatePorts(id string, ports JSONMap) error {
	id, _, err := r.resolveID(id)
	if err != nil {
		return err
	}
	return r.db.Model(&Sandbox{}).Where("id = ?", id).Update("ports", ports).Error
}

// FindByName returns a sandbox by its name, or nil if not found.
func (r *Repository) FindByName(name string) (*Sandbox, error) {
	var s Sandbox
	if err := r.db.First(&s, "name = ?", name).Error; err != nil {
		if err == gorm.ErrRecordNotFound {
			return nil, nil
		}
		return nil, err
	}
	if r.native {
		s.ID = s.RuntimeID()
	}
	return &s, nil
}

// Delete removes a sandbox record using the selected view's identity.
func (r *Repository) Delete(id string) error {
	id, _, err := r.resolveID(id)
	if err != nil {
		return err
	}
	return r.db.Delete(&Sandbox{}, "id = ?", id).Error
}

// DeleteSandbox removes ownership and history in the same transaction.
func (r *Repository) DeleteSandbox(id string) error {
	return r.db.Transaction(func(tx *gorm.DB) error {
		stored, _, err := (&Repository{db: tx, native: r.native}).resolveID(id)
		if err != nil {
			return err
		}
		repo := NewRepository(tx)
		if err := repo.DeleteCommandsBySandbox(stored); err != nil {
			return err
		}
		return repo.Delete(stored)
	})
}

// SaveCommand creates a new command record.
func (r *Repository) SaveCommand(cmd Command) error {
	id, _, err := r.resolveID(cmd.SandboxID)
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
		if owner != nil {
			cmd.SandboxID = owner.RuntimeID()
		}
	}
	return &cmd, nil
}

// FindCommandsBySandbox returns the full history in chronological order.
func (r *Repository) FindCommandsBySandbox(sandboxID string) ([]Command, error) {
	cmds, _, err := r.FindCommandPage(sandboxID, nil)
	return cmds, err
}

func (r *Repository) FindCommandPage(sandboxID string, page *sandbox.CommandPage) ([]Command, *sandbox.CommandCursor, error) {
	if page != nil && (page.Limit < 1 || page.Limit > sandbox.MaxCommandPageSize) {
		return nil, nil, sandbox.ErrInvalidInput
	}
	stored, owner, err := r.resolveID(sandboxID)
	if err != nil {
		return nil, nil, err
	}
	query := r.db.Where("sandbox_id = ?", stored).Order("started_at ASC, id ASC")
	if page != nil {
		if after := page.After; after != nil {
			query = query.Where("(started_at, id) > (?, ?)", after.StartedAt, string(after.ID))
		}
		query = query.Limit(page.Limit + 1)
	}
	var cmds []Command
	if err := query.Find(&cmds).Error; err != nil {
		return nil, nil, err
	}
	var next *sandbox.CommandCursor
	if page != nil && len(cmds) > page.Limit {
		cmds = cmds[:page.Limit]
		last := &cmds[len(cmds)-1]
		next = &sandbox.CommandCursor{StartedAt: last.StartedAt, ID: sandbox.CommandID(last.ID)}
	}
	if !r.native || len(cmds) == 0 {
		return cmds, next, nil
	}
	// Every row has the same stored key. A native miss may have fallen back
	// to a public key or an orphan, so translate that key once as well.
	if owner == nil {
		owner, err = r.PublicView().FindByID(stored)
		if err != nil {
			return nil, nil, err
		}
	}
	if owner != nil {
		native := owner.RuntimeID()
		for i := range cmds {
			cmds[i].SandboxID = native
		}
	}
	return cmds, next, nil
}

// UpdateCommandFinished marks a command as finished with its exit code.
func (r *Repository) UpdateCommandFinished(id string, exitCode int, finishedAt int64) error {
	return r.db.Model(&Command{}).Where("id = ?", id).Updates(map[string]any{
		"exit_code":   exitCode,
		"finished_at": finishedAt,
	}).Error
}

// DeleteCommandsBySandbox removes all command records for a sandbox.
func (r *Repository) DeleteCommandsBySandbox(sandboxID string) error {
	sandboxID, _, err := r.resolveID(sandboxID)
	if err != nil {
		return err
	}
	return r.db.Where("sandbox_id = ?", sandboxID).Delete(&Command{}).Error
}
