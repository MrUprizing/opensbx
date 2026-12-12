package database

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"opensbx/internal/sandbox"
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
	_, err := Open(t.TempDir())
	require.ErrorContains(t, err, "open")
	path := filepath.Join(t.TempDir(), "invalid.db")
	db, err := sql.Open("sqlite", path)
	require.NoError(t, err)
	_, err = db.Exec("CREATE VIEW sandboxes AS SELECT 1 AS id")
	require.NoError(t, err)
	require.NoError(t, db.Close())
	_, err = Open(path)
	require.ErrorContains(t, err, "migrate")
}

func TestInventorySnapshotIsScopedToListAndRepository(t *testing.T) {
	r := executionRepo(t, ":memory:")
	other := executionRepo(t, ":memory:")
	require.NoError(t, r.CreateOwnership(Sandbox{ID: "public", NativeID: "native"}))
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
	row := Sandbox{ID: "public", NativeID: "native", RuntimeKind: "docker", AttemptToken: "token"}
	changed, replacement := op, row
	changed.NativeID, replacement.NativeID = "another", "another"
	require.Error(t, r.CommitCreation(changed, replacement, false))
	require.NoError(t, r.CommitCreation(op, row, true))
	row.AttemptToken = "stale"
	require.Error(t, r.UpdateProvenance(row, true))
	require.Error(t, r.RequireIdle("docker", "native"))
}

func TestCreationRecoveryPreservesPolicyAndRoutingAdmission(t *testing.T) {
	path := filepath.Join(t.TempDir(), "execution.db")
	r := executionRepo(t, path)
	op := Operation{ID: "attempt", Kind: "create", Token: "token", PublicID: "public", RuntimeKind: "docker"}
	require.NoError(t, r.BeginCreate(op))
	other := op
	other.ID = "other"
	require.Error(t, r.BeginCreate(other))
	require.NoError(t, r.BindCreation(&op, "native"))
	require.Error(t, r.BindCreation(&op, "different"))
	require.Error(t, r.BindCreation(&other, "native"))
	deadline := time.Now().UTC().Add(time.Hour)
	row := Sandbox{ID: op.PublicID, NativeID: op.NativeID, Name: "demo", RuntimeKind: op.RuntimeKind, AttemptToken: op.Token, ExpiresAt: &deadline,
		Security: &sandbox.SecurityPolicy{Version: 1, Profile: "compatible", Network: "none", PIDs: 64}}
	require.Error(t, r.CommitCreation(other, row, false))
	require.NoError(t, r.CommitCreation(op, row, true))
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
	row := Sandbox{ID: "public", NativeID: "native", RuntimeKind: "docker", AttemptToken: "token"}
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
	op := Operation{ID: "attempt", Kind: "create", RuntimeKind: "docker", Token: "token"}
	require.NoError(t, r.BeginCreate(op))
	require.NoError(t, r.ValidateOperation(op))
	require.NoError(t, r.BindCreation(&op, "native"))
	row := Sandbox{ID: "native", RuntimeKind: "docker", AttemptToken: op.Token}
	require.NoError(t, r.CommitCreation(op, row, true))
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
		require.NoError(t, r.CreateOwnership(Sandbox{ID: id, Name: id}))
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
	require.NoError(t, r.CreateOwnership(Sandbox{ID: "id"}))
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
	require.NoError(t, r.CreateOwnership(Sandbox{ID: "id", RuntimeKind: "container"}))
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
	require.Error(t, r.RequireIdle("container", "id"))
	require.Error(t, r.SetDeadline("id", "container", nil))
	_, err = r.BeginOperation("container", "id", "delete", nil)
	require.Error(t, err)
}
