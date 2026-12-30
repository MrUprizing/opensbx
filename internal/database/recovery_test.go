package database

import (
	"context"
	"database/sql"
	"fmt"
	"opensbx/internal/testsupport"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"opensbx/internal/sandbox"

	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func executionRepo(t *testing.T, path string) *Repository {
	t.Helper()
	db, err := Open(path)
	require.NoError(t, err)
	pool, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { _ = pool.Close() })
	return NewRepository(db)
}

func TestOpenReturnsInitializationFailures(t *testing.T) {
	dir := t.TempDir()
	require.Panics(t, func() { New(dir) })
	_, err := Open(dir)
	require.ErrorContains(t, err, "open")
	path := filepath.Join(t.TempDir(), "invalid.db")
	db, err := sql.Open("sqlite", path)
	require.NoError(t, err)
	_, err = db.Exec("CREATE VIEW sandboxes AS SELECT 1 AS id")
	require.NoError(t, err)
	require.NoError(t, db.Close())
	_, err = Open(path)
	require.ErrorContains(t, err, "incompatible execution database")
}

func TestInventorySnapshotIsScopedToListAndRepository(t *testing.T) {
	r := executionRepo(t, ":memory:")
	other := executionRepo(t, ":memory:")
	require.NoError(t, r.CreateOwnership(Sandbox{RuntimeKind: "docker", AttemptToken: "native", Isolation: "default", Security: testsupport.CompatiblePolicy(), ID: "public", NativeID: "native"}))
	ctx, rows, err := r.ListInventory(t.Context())
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.NoError(t, r.DeleteSandbox("public"))
	_, pinned, err := r.NativeView().ListInventory(ctx)
	require.NoError(t, err)
	require.Equal(t, rows, pinned)
	require.Equal(t, "public", pinned[0].ID)
	require.ErrorIs(t, r.WithContext(ctx).RequireIdle("docker", "native"), sandbox.ErrNotFound)
	_, unrelated, err := other.ListInventory(ctx)
	require.NoError(t, err)
	require.Empty(t, unrelated)
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	_, _, err = r.ListInventory(canceled)
	require.ErrorIs(t, err, context.Canceled)
}

func TestCreationCannotRebindOrAdoptAnotherAttempt(t *testing.T) {
	r := executionRepo(t, ":memory:")
	op := Operation{ID: "create", Kind: "create", PublicID: "public", RuntimeKind: "docker", Token: "token"}
	require.NoError(t, r.BeginCreate(op))
	changed := op
	changed.PublicID = "another"
	require.Error(t, r.BindCreation(&changed, "native"))
	require.NoError(t, r.BindCreation(&op, "native"))
	row := Sandbox{Isolation: "default", Security: testsupport.CompatiblePolicy(), ID: "public", NativeID: "native", RuntimeKind: "docker", AttemptToken: "token"}
	changed, replacement := op, row
	changed.NativeID, replacement.NativeID = "another", "another"
	require.Error(t, r.CommitCreation(changed, replacement))
	require.NoError(t, r.CommitCreation(op, row))
	row.AttemptToken = "stale"
	require.Error(t, r.UpdateProvenance(row, true))
	require.Error(t, r.RequireIdle("docker", "native"))
}

func TestCreationRetryAfterFailedBindingAndInsertion(t *testing.T) {
	r := executionRepo(t, ":memory:")
	op := Operation{ID: "attempt", PublicID: "public", Kind: "create", Token: "token", RuntimeKind: "docker"}
	require.NoError(t, r.BeginCreate(op))
	require.NoError(t, r.db.Exec(`CREATE TRIGGER fail_bind BEFORE UPDATE ON operations
		BEGIN SELECT RAISE(ABORT, 'bind failed'); END`).Error)
	require.ErrorContains(t, r.BindCreation(&op, "native"), "bind failed")
	require.Empty(t, op.NativeID)
	require.Equal(t, "public", op.PublicID)
	require.NoError(t, r.db.Exec("DROP TRIGGER fail_bind").Error)
	require.NoError(t, r.BindCreation(&op, "native"))
	row := Sandbox{Isolation: "default", Security: testsupport.CompatiblePolicy(), ID: op.PublicID, NativeID: "native", RuntimeKind: "docker", AttemptToken: op.Token}
	require.NoError(t, r.db.Exec(`CREATE TRIGGER fail_insert BEFORE INSERT ON sandboxes
		BEGIN SELECT RAISE(ABORT, 'insert failed'); END`).Error)
	require.ErrorContains(t, r.CommitCreation(op, row), "insert failed")
	pending, err := r.Pending("docker", "native")
	require.NoError(t, err)
	require.Positive(t, pending.CreatedAt)
	op.CreatedAt = pending.CreatedAt
	require.Equal(t, &op, pending)
	require.NoError(t, r.db.Exec("DROP TRIGGER fail_insert").Error)
	require.NoError(t, r.CommitCreation(op, row))
	require.ErrorContains(t, r.RequireIdle("docker", "native"), "pending create")
	require.NoError(t, r.UpdateProvenance(row, true))
	require.NoError(t, r.RequireIdle("docker", "native"))
	require.ErrorIs(t, r.ValidateOperation(op), gorm.ErrRecordNotFound)
}

func TestPendingCreateCannotDeleteReusedNativeID(t *testing.T) {
	r := executionRepo(t, ":memory:")
	op := Operation{ID: "old", Kind: "create", RuntimeKind: "docker", Token: "old-token", NativeID: "native", PublicID: "old-public"}
	require.NoError(t, r.BeginCreate(op))
	row := Sandbox{Isolation: "default", Security: testsupport.CompatiblePolicy(), ID: "replacement", RuntimeKind: "docker", NativeID: op.NativeID, AttemptToken: "new-token"}
	require.NoError(t, r.CreateOwnership(row))
	_, err := r.BeginOperation("docker", row.NativeID, "delete", nil)
	require.ErrorContains(t, err, "ownership changed")
	stored, err := r.FindOperation(op.ID)
	require.NoError(t, err)
	require.Positive(t, stored.CreatedAt)
	op.CreatedAt = stored.CreatedAt
	require.Equal(t, &op, stored)
}

func TestLifecycleRequiresReadableOwnership(t *testing.T) {
	r := executionRepo(t, ":memory:")
	row := Sandbox{AttemptToken: "native", Isolation: "default", Security: testsupport.CompatiblePolicy(), ID: "owner", NativeID: "native", RuntimeKind: "docker"}
	require.NoError(t, r.CreateOwnership(row))
	op, err := r.BeginOperation("docker", row.NativeID, "stop", nil)
	require.NoError(t, err)
	require.NoError(t, r.Delete(row.ID))
	require.ErrorContains(t, r.ValidateOperation(*op), "lacks ownership metadata")

	require.NoError(t, r.db.Exec("DROP TABLE sandboxes").Error)
	require.ErrorContains(t, r.ValidateOperation(*op), "no such table")
	require.ErrorContains(t, r.DeleteOperation(*op), "no such table")
	require.ErrorContains(t, r.SetDeadline(row.NativeID, "docker", nil), "no such table")
	require.ErrorContains(t, r.BeginCreate(Operation{PublicID: row.ID}), "no such table")
	_, err = r.BeginOperation("docker", row.NativeID, "delete", nil)
	require.ErrorContains(t, err, "no such table")
	got, err := r.FindOperation(op.ID)
	require.NoError(t, err)
	require.Equal(t, op, got)
}

func TestFailedLifecycleWritesRetainPreviousStateAndIntent(t *testing.T) {
	for _, tc := range []struct{ column, failure, want string }{
		{"ports", "ABORT, 'ports failed'", "ports failed"},
		{"expires_at", "ABORT, 'deadline failed'", "deadline failed"},
		{"expires_at", "IGNORE", "ownership changed"},
	} {
		t.Run(tc.want, func(t *testing.T) {
			r := executionRepo(t, ":memory:")
			row := Sandbox{AttemptToken: "native", Isolation: "default", Security: testsupport.CompatiblePolicy(), ID: "public", NativeID: "native", RuntimeKind: "docker", Ports: JSONMap{"80/tcp": "1234"}}
			require.NoError(t, r.CreateOwnership(row))
			deadline := time.Now().UTC().Add(time.Hour)
			op, err := r.BeginOperation("docker", row.NativeID, "restart", &deadline)
			require.NoError(t, err)
			require.NoError(t, r.db.Exec(fmt.Sprintf(`CREATE TRIGGER fail_write BEFORE UPDATE OF %s ON sandboxes
				BEGIN SELECT RAISE(%s); END`, tc.column, tc.failure)).Error)
			require.ErrorContains(t, r.CompleteOperation(*op, JSONMap{"80/tcp": "5678"}, &deadline), tc.want)
			got, err := r.FindByID(row.ID)
			require.NoError(t, err)
			require.Equal(t, &row, got)
			stored, err := r.Pending("docker", row.NativeID)
			require.NoError(t, err)
			require.Equal(t, op, stored)
		})
	}
}

func TestRecoveryProvenanceDoesNotRetireCreation(t *testing.T) {
	r := executionRepo(t, ":memory:")
	op := Operation{ID: "attempt", Kind: "create", PublicID: "public", Token: "token", RuntimeKind: "docker"}
	require.NoError(t, r.BeginCreate(op))
	require.NoError(t, r.BindCreation(&op, "native"))
	row := Sandbox{Isolation: "default", Security: testsupport.CompatiblePolicy(), ID: op.PublicID, NativeID: op.NativeID, RuntimeKind: op.RuntimeKind, AttemptToken: op.Token}
	require.NoError(t, r.CommitCreation(op, row))
	row.RecoveryError = "cleanup failed"
	require.NoError(t, r.UpdateProvenance(row, false))
	require.NoError(t, r.db.Exec(`CREATE TRIGGER fail_adoption BEFORE UPDATE OF image_root ON sandboxes
		BEGIN SELECT RAISE(ABORT, 'adoption failed'); END`).Error)
	row.RecoveryError = ""
	require.ErrorContains(t, r.UpdateProvenance(row, true), "adoption failed")
	got, err := r.FindByID(row.ID)
	require.NoError(t, err)
	require.Equal(t, "cleanup failed", got.RecoveryError)
	require.ErrorContains(t, r.RequireIdle("docker", "native"), "pending create")
}

func TestCommandHistoryDoesNotHideOwnershipAndDeleteFailures(t *testing.T) {
	r := executionRepo(t, ":memory:")
	row := Sandbox{RuntimeKind: "docker", AttemptToken: "native", Isolation: "default", Security: testsupport.CompatiblePolicy(), ID: "public", NativeID: "native"}
	cmd := Command{ID: "cmd", SandboxID: row.ID}
	require.NoError(t, r.CreateOwnership(row))
	require.NoError(t, r.SaveCommand(cmd))
	require.NoError(t, r.db.Exec(`CREATE TRIGGER fail_history BEFORE DELETE ON commands
		BEGIN SELECT RAISE(ABORT, 'history failed'); END`).Error)
	require.ErrorContains(t, r.DeleteSandbox(row.ID), "history failed")
	require.NoError(t, r.db.Exec(`UPDATE sandboxes SET ports = 'invalid' WHERE id = ?`, row.ID).Error)
	native := r.NativeView()
	got, err := native.FindCommandByID(cmd.ID)
	require.ErrorContains(t, err, "invalid character")
	require.Nil(t, got)
	list, _, err := native.FindCommandPage(row.NativeID, sandbox.CommandPage{Limit: sandbox.DefaultCommandPageSize})
	require.ErrorContains(t, err, "invalid character")
	require.Nil(t, list)
	list, _, err = r.FindCommandPage(row.ID, sandbox.CommandPage{Limit: sandbox.DefaultCommandPageSize})
	require.NoError(t, err)
	require.Equal(t, []Command{cmd}, list)
}

func TestCreationRecoveryPreservesPolicyAndRoutingAdmission(t *testing.T) {
	path := filepath.Join(t.TempDir(), "execution.db")
	r := executionRepo(t, path)
	op := Operation{ID: "attempt", Kind: "create", Token: "token", PublicID: "public", PublicName: "demo", RuntimeKind: "docker"}
	require.NoError(t, r.BeginCreate(op))
	other := op
	other.ID = "other"
	other.PublicName = "other"
	require.Error(t, r.BeginCreate(other))
	require.NoError(t, r.BindCreation(&op, "native"))
	require.Error(t, r.BindCreation(&op, "different"))
	require.Error(t, r.BindCreation(&other, "native"))
	deadline := time.Now().UTC().Add(time.Hour)
	row := Sandbox{Isolation: "default", ID: op.PublicID, NativeID: op.NativeID, Name: "demo", RuntimeKind: op.RuntimeKind, AttemptToken: op.Token, ExpiresAt: &deadline,
		Security: &sandbox.SecurityPolicy{Version: 1, Profile: "compatible", Network: "none", PIDs: 64}}
	require.Error(t, r.CommitCreation(other, row))
	require.NoError(t, r.CommitCreation(op, row))
	require.Error(t, r.BeginCreate(other))
	require.Error(t, r.RequireIdle("docker", "native"))
	require.Error(t, r.SetDeadline("native", "docker", nil))
	_, err := r.BeginOperation("docker", "native", "start", &deadline)
	require.Error(t, err)
	_, pending, err := r.FindRoutingState("demo", "docker")
	require.NoError(t, err)
	require.True(t, pending)
	pool, err := r.db.DB()
	require.NoError(t, err)
	require.NoError(t, pool.Close())
	r = executionRepo(t, path)
	stored, err := r.FindByAttempt("docker", "token")
	require.NoError(t, err)
	require.Equal(t, row.Security, stored.Security)
	require.True(t, stored.ExpiresAt.Equal(deadline))
	stored.ImageManifest = "sha256:test"
	stored.ExpiresAt, stored.Security = nil, nil
	require.NoError(t, r.UpdateProvenance(*stored, true))
	require.NoError(t, r.RequireIdle("docker", "native"))
	got, pending, err := r.FindRoutingState("demo", "docker")
	require.NoError(t, err)
	require.False(t, pending)
	require.Equal(t, row.Security, got.Security)
	require.True(t, got.ExpiresAt.Equal(deadline))
	require.Equal(t, stored.ImageManifest, got.ImageManifest)
	missing, err := r.FindOperation(op.ID)
	require.NoError(t, err)
	require.Nil(t, missing)
}

func TestPendingMutationRollbackAndRetry(t *testing.T) {
	r := executionRepo(t, ":memory:")
	row := Sandbox{Isolation: "default", Security: testsupport.CompatiblePolicy(), ID: "public", NativeID: "native", RuntimeKind: "docker", AttemptToken: "token"}
	require.NoError(t, r.CreateOwnership(row))
	deadline := time.Now().UTC().Add(time.Hour)
	op, err := r.BeginOperation("docker", "native", "restart", &deadline)
	require.NoError(t, err)
	require.Error(t, r.UpdateProvenance(row, true))
	stale := *op
	stale.Token = "stale"
	require.Error(t, r.CompleteOperation(stale, nil, nil))
	require.Error(t, r.DeleteOperation(stale))
	require.NoError(t, r.db.Exec(`CREATE TRIGGER fail_commit BEFORE DELETE ON operations BEGIN SELECT RAISE(ABORT,'interrupted'); END`).Error)
	ports := JSONMap{"80/tcp": "3000"}
	require.ErrorContains(t, r.CompleteOperation(*op, ports, &deadline), "interrupted")
	got, err := r.FindByID(row.ID)
	require.NoError(t, err)
	require.Nil(t, got.ExpiresAt)
	require.Empty(t, got.Ports)
	require.NoError(t, r.db.Exec("DROP TRIGGER fail_commit").Error)
	pending, err := r.Pending("docker", "native")
	require.NoError(t, err)
	require.Equal(t, op.ID, pending.ID)
	require.NoError(t, r.CompleteOperation(*pending, ports, &deadline))
	got, err = r.FindByID(row.ID)
	require.NoError(t, err)
	require.Equal(t, ports, got.Ports)
	require.True(t, got.ExpiresAt.Equal(deadline))
	require.NoError(t, r.SetDeadline("native", "docker", nil))
	del, err := r.BeginOperation("docker", "native", "delete", nil)
	require.NoError(t, err)
	again, err := r.BeginOperation("docker", "native", "delete", nil)
	require.NoError(t, err)
	require.Equal(t, del.ID, again.ID)
	require.NoError(t, r.DeleteOperation(*again))
	require.Error(t, r.UpdateProvenance(row, false))
	require.ErrorIs(t, r.RequireIdle("docker", "native"), sandbox.ErrNotFound)
}

func TestUnadoptedOwnerCanOnlyBeRemovedByMatchingAttempt(t *testing.T) {
	r := executionRepo(t, ":memory:")
	op := Operation{ID: "attempt", PublicID: "public", Kind: "create", RuntimeKind: "docker", Token: "token"}
	require.NoError(t, r.BeginCreate(op))
	require.NoError(t, r.ValidateOperation(op))
	require.NoError(t, r.BindCreation(&op, "native"))
	row := Sandbox{Isolation: "default", Security: testsupport.CompatiblePolicy(), ID: op.PublicID, NativeID: "native", RuntimeKind: "docker", AttemptToken: op.Token}
	require.NoError(t, r.CommitCreation(op, row))
	row.AttemptToken = "new-token"
	require.NoError(t, r.Save(row))
	_, err := r.BeginOperation("docker", "native", "delete", nil)
	require.ErrorContains(t, err, "ownership changed")
	row.AttemptToken = op.Token
	require.NoError(t, r.Save(row))
	del, err := r.BeginOperation("docker", "native", "delete", nil)
	require.NoError(t, err)
	require.Equal(t, op.ID, del.ID)
	require.Error(t, r.ValidateOperation(op))
	require.NoError(t, r.DeleteOperation(*del))
}

func TestIndependentDeadlineWritesAndCommandCompletions(t *testing.T) {
	r := executionRepo(t, filepath.Join(t.TempDir(), "concurrent.db"))
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range 16 {
		id := fmt.Sprintf("sandbox-%d", i)
		require.NoError(t, r.CreateOwnership(Sandbox{NativeID: id, RuntimeKind: "docker", AttemptToken: id, Isolation: "default", Security: testsupport.CompatiblePolicy(), ID: id, Name: id}))
		require.NoError(t, r.SaveCommand(Command{ID: id, SandboxID: id}))
		wg.Go(func() {
			<-start
			for range 4 {
				at := time.Now().Add(time.Minute)
				if err := r.SetDeadline(id, "docker", &at); err != nil {
					t.Error(err)
				}
				if err := r.UpdateCommandFinished(id, 0, time.Now().UnixMilli()); err != nil {
					t.Error(err)
				}
			}
		})
	}
	close(start)
	wg.Wait()
	rows, err := r.FindAll()
	require.NoError(t, err)
	require.Len(t, rows, 16)
	for _, row := range rows {
		require.NotNil(t, row.ExpiresAt)
	}
}

func TestExternalWriterLeavesNoPartialIntent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "busy.db")
	r := executionRepo(t, path)
	require.NoError(t, r.CreateOwnership(Sandbox{NativeID: "id", RuntimeKind: "docker", AttemptToken: "id", Isolation: "default", Security: testsupport.CompatiblePolicy(), ID: "id"}))
	other, err := sql.Open("sqlite", path)
	require.NoError(t, err)
	defer other.Close()
	_, err = other.Exec("BEGIN IMMEDIATE")
	require.NoError(t, err)
	_, err = r.BeginOperation("docker", "id", "stop", nil)
	require.ErrorContains(t, err, "SQLITE_BUSY")
	_, err = other.Exec("ROLLBACK")
	require.NoError(t, err)
	require.NoError(t, r.RequireIdle("docker", "id"))
	_, err = r.BeginOperation("docker", "id", "stop", nil)
	require.NoError(t, err)
}

func TestOperationLookupFailuresAreNotIdle(t *testing.T) {
	r := executionRepo(t, ":memory:")
	_, err := r.BeginOperation("docker", "absent", "delete", nil)
	require.ErrorIs(t, err, sandbox.ErrNotFound)
	require.ErrorIs(t, r.SetDeadline("absent", "docker", nil), sandbox.ErrNotFound)
	owner := Sandbox{NativeID: "id", AttemptToken: "id", Security: testsupport.CompatiblePolicy(), ID: "id", Name: "demo", RuntimeKind: "container"}
	require.NoError(t, r.CreateOwnership(owner))
	missing, pending, err := r.FindRoutingState("missing", "container")
	require.NoError(t, err)
	require.Nil(t, missing)
	require.False(t, pending)
	_, err = r.BeginOperation("docker", "id", "stop", nil)
	require.ErrorContains(t, err, "mismatch")
	require.ErrorContains(t, r.SetDeadline("id", "docker", nil), "mismatch")
	for _, token := range []string{"", "missing"} {
		row, err := r.FindByAttempt("docker", token)
		require.NoError(t, err)
		require.Nil(t, row)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	broken := r.WithContext(ctx)
	require.ErrorIs(t, broken.RequireIdle("docker", "id"), context.Canceled)
	_, err = broken.Pending("docker", "id")
	require.ErrorIs(t, err, context.Canceled)
	_, err = broken.FindOperation("attempt")
	require.ErrorIs(t, err, context.Canceled)
	_, err = broken.FindByAttempt("docker", "token")
	require.ErrorIs(t, err, context.Canceled)
	require.NoError(t, r.db.Exec("DROP TABLE operations").Error)
	_, _, err = r.FindRoutingState(owner.Name, "container")
	require.ErrorContains(t, err, "no such table")
	require.ErrorContains(t, r.UpdateProvenance(owner, true), "no such table")
	require.ErrorContains(t, r.BeginCreate(Operation{PublicID: "new"}), "no such table")
	require.Error(t, r.RequireIdle("container", "id"))
	require.Error(t, r.SetDeadline("id", "container", nil))
	_, err = r.BeginOperation("container", "id", "delete", nil)
	require.Error(t, err)
}
