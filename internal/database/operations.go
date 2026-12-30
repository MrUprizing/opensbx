package database

import (
	"context"
	"crypto/rand"
	"database/sql"
	"fmt"
	"time"

	"opensbx/internal/sandbox"

	"gorm.io/gorm"
)

func (r *Repository) WithContext(ctx context.Context) *Repository {
	return &Repository{db: r.db.WithContext(ctx), native: r.native, signals: r.signals}
}

func (r *Repository) Operations(runtime string) ([]Operation, error) {
	var ops []Operation
	err := r.db.Where("runtime_kind = ?", runtime).Order("id").Find(&ops).Error
	return ops, err
}

func (r *Repository) FindOperation(id string) (*Operation, error) {
	var op Operation
	err := r.db.First(&op, "id = ?", id).Error
	if err == gorm.ErrRecordNotFound {
		return nil, nil
	}
	return &op, err
}

func (r *Repository) Pending(runtime, native string) (*Operation, error) {
	owner, err := r.FindByNativeID(native)
	if err != nil {
		return nil, err
	}
	return r.pendingForOwner(runtime, native, owner)
}

// Binding a create response can itself fail. Match its public identity or
// attempt token too, so a later mutation cannot bypass that older intent.
func (r *Repository) pendingForOwner(runtime, native string, owner *Sandbox) (*Operation, error) {
	query := r.db.Where("runtime_kind = ?", runtime)
	if owner == nil {
		query = query.Where("native_id = ?", native)
	} else {
		query = query.Where("(native_id = ? OR public_id = ? OR token = ?)", native, owner.ID, owner.AttemptToken)
	}
	var op Operation
	err := query.First(&op).Error
	if err == gorm.ErrRecordNotFound {
		return nil, nil
	}
	return &op, err
}

func (r *Repository) RequireIdle(runtime, native string) error {
	row, err := r.FindByNativeID(native)
	if err != nil {
		return err
	}
	if row == nil || row.RuntimeKind != runtime {
		return sandbox.ErrNotFound
	}
	return r.RequireOwnerIdle(row)
}

// RequireOwnerIdle uses the identity already read under the native lock.
// ClaimWarm repeats this check and matches all three keys in its UPDATE.
func (r *Repository) RequireOwnerIdle(row *Sandbox) error {
	var kind string
	err := r.db.Raw(`SELECT kind FROM operations WHERE runtime_kind=?
		AND (native_id=? OR public_id=? OR token=?) LIMIT 1`,
		row.RuntimeKind, row.NativeID, row.ID, row.AttemptToken).Row().Scan(&kind)
	if err == sql.ErrNoRows {
		return nil
	}
	if err != nil {
		return err
	}
	return fmt.Errorf("sandbox %s has pending %s; run startup recovery", row.ID, kind)
}

func (r *Repository) FindByAttempt(runtime, token string) (*Sandbox, error) {
	if token == "" {
		return nil, nil
	}
	var row Sandbox
	err := r.db.Where("runtime_kind = ? AND attempt_token = ?", runtime, token).First(&row).Error
	if err == gorm.ErrRecordNotFound {
		return nil, nil
	}
	return &row, err
}

// ValidateOperation binds recovery to the durable attempt and current owner.
// It must run before native effects; a pending intent is not a license to act
// on an unrelated row that happens to reuse a public identity.
func (r *Repository) ValidateOperation(op Operation) error {
	return r.validateOperation(op, false)
}

// ValidatePreparation requires a committed owner. Recovery also operates on
// create intents from before the native resource was bound or recorded.
func (r *Repository) ValidatePreparation(op Operation) error {
	return r.validateOperation(op, true)
}

func (r *Repository) validateOperation(op Operation, preparing bool) error {
	var stored Operation
	if err := r.db.First(&stored, "id = ?", op.ID).Error; err != nil {
		return err
	}
	if stored.Kind != op.Kind || stored.RuntimeKind != op.RuntimeKind || stored.Token != op.Token || stored.PreviousBoot != op.PreviousBoot ||
		stored.SnapshotTrigger != op.SnapshotTrigger || stored.StopObserved != op.StopObserved || stored.StopReason != op.StopReason ||
		stored.PublicID != op.PublicID || stored.NativeID != op.NativeID || stored.PublicName != op.PublicName || stored.NativeName != op.NativeName {
		return fmt.Errorf("operation %s changed", op.ID)
	}
	row, err := r.PublicView().FindByID(op.PublicID)
	if err != nil {
		return err
	}
	if preparing && (op.Kind != "create" || row == nil || row.unavailable() ||
		row.Name != op.PublicName || op.Deadline == nil || stored.Deadline == nil || row.ExpiresAt == nil ||
		!row.ExpiresAt.Equal(*op.Deadline) || !stored.Deadline.Equal(*op.Deadline)) {
		return sandbox.ErrConflict
	}
	if row == nil {
		if op.Kind == "create" {
			return nil
		}
		return fmt.Errorf("operation %s lacks ownership metadata", op.ID)
	}
	if (op.NativeID != "" && row.NativeID != op.NativeID) || row.RuntimeKind != op.RuntimeKind || row.AttemptToken != op.Token {
		return fmt.Errorf("operation %s ownership changed", op.ID)
	}
	return nil
}

func (r *Repository) BeginCreate(op Operation, mounts ...sandbox.ResolvedMount) error {
	return r.db.Transaction(func(tx *gorm.DB) error {
		if err := checkName(tx, op.RuntimeKind, op.PublicName, ""); err != nil {
			return err
		}
		var owner Sandbox
		err := tx.First(&owner, "id = ?", op.PublicID).Error
		if err == nil {
			return fmt.Errorf("sandbox %s already has ownership metadata", op.PublicID)
		}
		if err != gorm.ErrRecordNotFound {
			return err
		}
		var count int64
		if err := tx.Model(&Operation{}).Where("public_id = ?", op.PublicID).Count(&count).Error; err != nil {
			return err
		}
		if count != 0 {
			return fmt.Errorf("sandbox %s has pending recovery work", op.PublicID)
		}
		if err := tx.Create(&op).Error; err != nil {
			return err
		}
		return attachVolumes(tx, op, mounts)
	})
}

// BeginOperation requires durable ownership and refuses to overwrite pending work.
// Repeating delete/stop may safely finish the same idempotent operation.
func (r *Repository) BeginOperation(runtime, native, kind string, deadline *time.Time) (*Operation, error) {
	return r.beginOperation(runtime, native, kind, deadline, "")
}

func (r *Repository) BeginStop(runtime, native, trigger string) (*Operation, error) {
	if trigger != "" && trigger != "stop" && trigger != "ttl" {
		return nil, sandbox.ErrInvalidInput
	}
	return r.beginOperation(runtime, native, "stop", nil, trigger)
}

func (r *Repository) beginOperation(runtime, native, kind string, deadline *time.Time, trigger string) (*Operation, error) {
	var op Operation
	err := r.db.Transaction(func(tx *gorm.DB) error {
		repo := &Repository{db: tx, native: true}
		row, err := repo.FindByNativeID(native)
		if err != nil {
			return err
		}
		if row == nil {
			return sandbox.ErrNotFound
		}
		if row.RuntimeKind != runtime {
			return fmt.Errorf("sandbox runtime mismatch")
		}
		if row.Ephemeral && kind != "delete" {
			return fmt.Errorf("%w: cannot change the lifecycle of an ephemeral run", sandbox.ErrInvalidInput)
		}
		if row.SnapshotStatus == "pending" {
			return fmt.Errorf("%w: automatic capture pending", sandbox.ErrSnapshotConflict)
		}
		if kind == "start" || kind == "restart" {
			if err := checkVolumeCopies(tx, row.ID); err != nil {
				return err
			}
		}
		pending, err := repo.pendingForOwner(runtime, native, row)
		if err != nil {
			return err
		}
		if pending != nil {
			// Both records were loaded in this transaction. Never transfer a
			// pending intent to another public owner of a reused native ID.
			if pending.PublicID != row.ID || pending.Token != row.AttemptToken ||
				(pending.NativeID != native && !(pending.Kind == "create" && pending.NativeID == "")) {
				return fmt.Errorf("operation %s ownership changed", pending.ID)
			}
			if kind == "delete" && pending.Kind == "create" {
				// Keep the unadopted owner private throughout compensation,
				// including a daemon restart after the intent becomes delete.
				marked := tx.Model(&Sandbox{}).Where("id = ?", row.ID).Update("recovery_error", "creation rolled back")
				if marked.Error != nil {
					return marked.Error
				}
				if marked.RowsAffected != 1 {
					return fmt.Errorf("cannot mark sandbox %s for creation rollback", row.ID)
				}
				op = *pending
				op.Kind = "delete"
				op.NativeID = native
				converted := tx.Model(&Operation{}).Where("id = ?", op.ID).Updates(map[string]any{"kind": op.Kind, "native_id": native})
				if converted.Error != nil {
					return converted.Error
				}
				if converted.RowsAffected != 1 {
					return fmt.Errorf("cannot convert creation intent %s to delete", op.ID)
				}
				return nil
			}
			if pending.Kind == kind && (kind == "delete" || kind == "stop") {
				op = *pending
				return nil
			}
			return fmt.Errorf("sandbox %s has pending %s; run startup recovery before another mutation", row.ID, pending.Kind)
		}
		op = Operation{ID: runtime + ":" + rand.Text(), RuntimeKind: runtime, PublicID: row.ID, PublicName: row.Name, NativeID: native, Token: row.AttemptToken, Kind: kind, Deadline: deadline}
		if kind == "stop" {
			switch trigger {
			case "stop":
				op.StopReason = "manual"
			case "ttl":
				op.StopReason = "ttl_expired"
			default:
				op.StopReason = "shutdown"
			}
		}
		if row.SnapshotPolicy.OnStop {
			op.SnapshotTrigger = trigger
		}
		return tx.Create(&op).Error
	})
	return &op, err
}

func (r *Repository) BindCreation(op *Operation, native string) error {
	result := r.db.Model(&Operation{}).
		Where("id = ? AND runtime_kind = ? AND token = ? AND kind = 'create'", op.ID, op.RuntimeKind, op.Token).
		Where("public_name = ? AND native_name = ? AND public_id = ? AND native_id IN ('', ?)", op.PublicName, op.NativeName, op.PublicID, native).
		Update("native_id", native)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != 1 {
		return fmt.Errorf("creation intent %s disappeared or changed", op.ID)
	}
	op.NativeID = native
	return nil
}

func (r *Repository) ClearOperation(op Operation) error {
	return r.clearOperation(op, false)
}

func (r *Repository) clearOperation(op Operation, required bool) error {
	// Recovery can discover a missing native ID without binding it. The attempt
	// and reservation must still match before releasing a reused operation ID.
	result := r.db.Where("id = ? AND runtime_kind = ? AND kind = ?", op.ID, op.RuntimeKind, op.Kind).
		Where("token = ? AND public_name = ? AND native_name = ?", op.Token, op.PublicName, op.NativeName).
		Where("public_id = ? AND (native_id = ? OR (kind = 'create' AND native_id = ''))", op.PublicID, op.NativeID).
		Delete(&Operation{})
	if result.Error != nil || result.RowsAffected != 0 {
		return result.Error
	}
	if required {
		return fmt.Errorf("operation %s disappeared or changed", op.ID)
	}
	current, err := r.FindOperation(op.ID)
	if current != nil {
		return fmt.Errorf("operation %s changed", op.ID)
	}
	return err
}

// CommitCreation retains the intent until the service confirms image provenance.
func (r *Repository) CommitCreation(op Operation, row Sandbox) error {
	return r.db.Transaction(func(tx *gorm.DB) error {
		if op.Kind != "create" || op.PublicID != row.ID || op.NativeID != row.NativeID || op.RuntimeKind != row.RuntimeKind || op.Token != row.AttemptToken ||
			op.PublicName != row.Name {
			return fmt.Errorf("creation intent %s does not match ownership", op.ID)
		}
		if err := (&Repository{db: tx}).ValidateOperation(op); err != nil {
			return err
		}
		return insertOwner(tx, row)
	})
}

// CompleteOperation atomically persists the observed state and retires its intent.
func (r *Repository) CompleteOperation(op Operation, ports JSONMap, deadline *time.Time) error {
	return r.completeOperation(op, ports, deadline, false, false)
}

// RememberBoot must precede the native restart. A crash before this write
// leaves no evidence of a new boot, even if the old guest is still running.
func (r *Repository) RememberBoot(op *Operation, boot string) error {
	if boot == "" {
		return nil
	}
	q := r.db.Model(&Operation{}).Where("id=? AND kind='restart' AND token=? AND public_id=? AND previous_boot=''", op.ID, op.Token, op.PublicID).Update("previous_boot", boot)
	if q.Error != nil {
		return q.Error
	}
	if q.RowsAffected != 1 {
		return sandbox.ErrConflict
	}
	op.PreviousBoot = boot
	return nil
}

func (r *Repository) RecoverLaunch(op Operation, ports JSONMap, deadline *time.Time, boot string) error {
	uncertain := op.Kind == "restart" && deadline != nil && (boot == "" || op.PreviousBoot == "" || op.PreviousBoot == boot)
	return r.completeOperation(op, ports, deadline, false, uncertain)
}

func (r *Repository) CompleteMissingStop(op Operation) error {
	if op.Kind != "stop" {
		return sandbox.ErrInvalidInput
	}
	return r.completeOperation(op, nil, nil, true, false)
}

func (r *Repository) completeOperation(op Operation, ports JSONMap, deadline *time.Time, missing, uncertain bool) error {
	return r.eventTransaction(true, func(tx *gorm.DB) error {
		repo := &Repository{db: tx}
		if err := repo.ValidateOperation(op); err != nil {
			return err
		}
		fields := map[string]any{"expires_at": deadline, "generation": gorm.Expr("generation + 1")}
		if ports != nil {
			fields["ports"] = ports
		}
		now := time.Now().UTC()
		var event string
		stopped := !missing && op.Kind == "stop" && op.StopObserved
		started := (op.Kind == "start" || op.Kind == "restart") && deadline != nil
		op.Deadline = deadline
		if uncertain {
			if err := updateDeadline(tx, op.PublicID, deadline); err != nil {
				return err
			}
		} else if err := recordTransition(tx, op, now, started, stopped); err != nil {
			return err
		}
		if stopped {
			event = "stopped"
		} else if started && !uncertain {
			event = op.Kind + "ed"
		}
		if stopped && op.SnapshotTrigger != "" {
			fields["snapshot_status"] = "pending"
			fields["snapshot_trigger"] = op.SnapshotTrigger
			fields["snapshot_attempts"] = 0
			fields["snapshot_error"] = ""
			fields["snapshot_retry_at"] = now
		}
		result := tx.Model(&Sandbox{}).Where("id = ? AND native_id = ? AND runtime_kind = ?", op.PublicID, op.NativeID, op.RuntimeKind).
			Updates(fields)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return fmt.Errorf("operation %s ownership changed", op.ID)
		}
		if event != "" {
			reason := op.StopReason
			if reason == "" {
				reason = "manual"
			}
			duration := max(0, now.UnixMilli()-op.CreatedAt)
			if err := appendEvent(tx, op.PublicID, event, reason, now, &duration, ""); err != nil {
				return err
			}
		}
		return repo.clearOperation(op, true)
	})
}

// DeleteOperation is idempotent, including recovery of an uncommitted creation.
func (r *Repository) DeleteOperation(op Operation) error {
	return r.eventTransaction(true, func(tx *gorm.DB) error {
		repo := &Repository{db: tx}
		row, err := repo.FindByID(op.PublicID)
		if err != nil {
			return err
		}
		if op.Kind != "delete" && op.Kind != "create" {
			return fmt.Errorf("operation %s cannot delete ownership", op.ID)
		}
		if row == nil {
			return repo.ClearOperation(op)
		}
		if row.NativeID != op.NativeID || row.RuntimeKind != op.RuntimeKind || row.AttemptToken != op.Token {
			return fmt.Errorf("operation %s ownership changed", op.ID)
		}
		// Require a live intent before touching ownership or command history.
		if err := repo.clearOperation(op, true); err != nil {
			return err
		}
		return repo.DeleteSandbox(row.ID)
	})
}

func (r *Repository) SetDeadline(id, runtime string, deadline *time.Time) error {
	return r.eventTransaction(true, func(tx *gorm.DB) error {
		repo := &Repository{db: tx, native: true}
		row, err := repo.FindByNativeID(id)
		if err != nil {
			return err
		}
		if row == nil {
			return sandbox.ErrNotFound
		}
		if row.RuntimeKind != runtime {
			return fmt.Errorf("sandbox runtime mismatch")
		}
		if row.Ephemeral {
			return fmt.Errorf("%w: cannot renew an ephemeral run", sandbox.ErrInvalidInput)
		}
		if row.SnapshotStatus == "pending" {
			return sandbox.ErrSnapshotConflict
		}
		op, err := repo.pendingForOwner(runtime, id, row)
		if err != nil {
			return err
		}
		if op != nil {
			return fmt.Errorf("sandbox %s has pending %s; run startup recovery", row.ID, op.Kind)
		}
		if err := tx.Model(&Sandbox{}).Where("id = ?", row.ID).Update("expires_at", deadline).Error; err != nil {
			return err
		}
		if err := updateDeadline(tx, row.ID, deadline); err != nil || deadline == nil {
			return err
		}
		return appendEvent(tx, row.ID, "renewed", "manual", time.Now(), nil, "")
	})
}

// UpdateProvenance never upserts a deleted owner or writes a stale deadline.
func (r *Repository) UpdateProvenance(row Sandbox, adopt bool) error {
	return r.eventTransaction(true, func(tx *gorm.DB) error {
		var pending int64
		if err := tx.Model(&Operation{}).Where("public_id = ? AND kind <> ?", row.ID, "create").Count(&pending).Error; err != nil {
			return err
		}
		if adopt && pending != 0 {
			return fmt.Errorf("sandbox %s has pending lifecycle work", row.ID)
		}
		owner := tx.Model(&Sandbox{}).Where("id = ? AND native_id = ?", row.ID, row.NativeID).
			Where("runtime_kind = ? AND attempt_token = ?", row.RuntimeKind, row.AttemptToken)
		if adopt {
			owner = owner.Where("name = ?", row.Name)
		}
		fields := map[string]any{"image_root": row.ImageRoot, "image_manifest": row.ImageManifest, "base_manifest": row.BaseManifest, "native_image": row.NativeImage, "cache_version": row.CacheVersion, "recovery_error": row.RecoveryError}
		if adopt {
			setSnapshotPolicy(fields, row.SnapshotPolicy)
			fields["parent_snapshot_id"] = row.ParentSnapshotID
			fields["cloned_from"] = row.ClonedFrom
		}
		result := owner.Updates(fields)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return fmt.Errorf("sandbox %s ownership disappeared or changed", row.ID)
		}
		if adopt {
			retired := tx.Where("public_id = ? AND native_id = ? AND kind = ?", row.ID, row.NativeID, "create").
				Where("runtime_kind = ? AND token = ? AND public_name = ?", row.RuntimeKind, row.AttemptToken, row.Name).Delete(&Operation{})
			if retired.Error != nil {
				return retired.Error
			}
			if retired.RowsAffected != 1 {
				return fmt.Errorf("sandbox %s requires exactly one matching creation intent", row.ID)
			}
			if !row.Warm {
				return publishMetadata(tx, row, false, time.Now())
			}
		}
		return nil
	})
}
