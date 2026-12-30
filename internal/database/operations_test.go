package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"opensbx/internal/testsupport"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"opensbx/internal/sandbox"

	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestRejectIncompatibleSchemasWithoutModifyingState(t *testing.T) {
	for _, setup := range []string{
		"CREATE TABLE sandboxes (id text PRIMARY KEY); INSERT INTO sandboxes VALUES ('old')",
		"PRAGMA user_version = 99",
		"PRAGMA application_id = 42; PRAGMA user_version = 1",
		fmt.Sprintf("PRAGMA application_id = %d; PRAGMA user_version = 99", applicationID),
		fmt.Sprintf("PRAGMA application_id = %d; PRAGMA user_version = %d", applicationID, schemaVersion),
	} {
		path := filepath.Join(t.TempDir(), "sandbox.db")
		db, err := sql.Open("sqlite", path)
		require.NoError(t, err)
		_, err = db.Exec(setup)
		require.NoError(t, err)
		require.NoError(t, db.Close())
		before, err := os.ReadFile(path)
		require.NoError(t, err)
		_, err = Open(path)
		require.ErrorContains(t, err, "fresh --data-dir")
		after, err := os.ReadFile(path)
		require.NoError(t, err)
		require.Equal(t, before, after)
	}
}

func TestRejectChangedSchemaWithValidMarkers(t *testing.T) {
	for _, change := range []string{
		"DROP TABLE commands",
		"ALTER TABLE sandboxes DROP COLUMN generation",
		"ALTER TABLE operations DROP COLUMN native_name",
		"DROP TRIGGER delete_sandbox_tags",
		"DROP TRIGGER replace_last_snapshot",
		"DROP TRIGGER trim_sessions",
		"DROP TRIGGER retain_history",
		"DROP INDEX idx_warning",
		`DROP TRIGGER delete_sandbox_tags; CREATE TRIGGER delete_sandbox_tags AFTER DELETE ON sandboxes
			BEGIN DELETE FROM sandbox_tags WHERE sandbox_id <> OLD.id; END`,
		"DROP INDEX idx_sandboxes_runtime_name; CREATE INDEX idx_sandboxes_runtime_name ON sandboxes(runtime_kind, name)",
		`DROP INDEX idx_operations_runtime_name; CREATE UNIQUE INDEX idx_operations_runtime_name
			ON operations(runtime_kind, public_name) WHERE public_name = ''`,
	} {
		t.Run(change, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "sandbox.db")
			r := executionRepo(t, path)
			require.NoError(t, r.BeginCreate(namedAttempt("one", "web")))
			require.NoError(t, r.db.Exec(change).Error)
			pool, err := r.db.DB()
			require.NoError(t, err)
			require.NoError(t, pool.Close())
			before, err := os.ReadFile(path)
			require.NoError(t, err)
			_, err = Open(path)
			require.ErrorContains(t, err, "incompatible execution database")
			after, err := os.ReadFile(path)
			require.NoError(t, err)
			require.Equal(t, before, after)
		})
	}
}

func TestDatabaseOpenPropagatesSchemaReadAndCreationFailures(t *testing.T) {
	path := filepath.Join(t.TempDir(), "empty.db")
	require.NoError(t, os.WriteFile(path, nil, 0600))
	_, err := Open("file:" + filepath.ToSlash(path) + "?mode=ro")
	require.ErrorContains(t, err, "readonly")
	require.NoError(t, os.WriteFile(path, []byte("not an SQLite database"), 0600))
	_, err = Open(path)
	require.Error(t, err)

	r := executionRepo(t, ":memory:")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, initialize(r.db.WithContext(ctx)), context.Canceled)
	// Losing access between reading the markers and checking definitions
	// must propagate the read failure, never initialize or repair the store.
	ctx, cancel = context.WithCancel(t.Context())
	defer cancel()
	require.NoError(t, r.db.Callback().Row().Before("gorm:row").Register("test:interrupt-schema-read", func(tx *gorm.DB) {
		if strings.HasPrefix(tx.Statement.SQL.String(), "SELECT sql FROM sqlite_schema") {
			cancel()
		}
	}))
	require.ErrorIs(t, r.db.WithContext(ctx).Transaction(initialize), context.Canceled)
}

func TestHistoryDDLFailureLeavesNoPartiallyInitializedSchema(t *testing.T) {
	db, pool, err := connect(":memory:")
	require.NoError(t, err)
	defer pool.Close()
	require.NoError(t, db.Exec("CREATE TABLE sandbox_sessions (legacy TEXT)").Error)
	require.ErrorContains(t, db.Transaction(createSchema), "already exists")
	require.False(t, db.Migrator().HasTable("sandboxes"))
	require.False(t, db.Migrator().HasTable("sandbox_metadata"))
	require.ErrorContains(t, db.Transaction(initialize), "incompatible execution database")
}

func TestIntentReservationCannotBeNull(t *testing.T) {
	r := executionRepo(t, ":memory:")
	op := namedAttempt("one", "")
	require.NoError(t, r.BeginCreate(op))
	require.Error(t, r.db.Exec("UPDATE operations SET id = NULL").Error)
	require.Error(t, r.db.Exec("UPDATE operations SET kind = NULL").Error)
	require.Error(t, r.db.Exec("UPDATE operations SET public_name = NULL").Error)
	require.Error(t, r.db.Exec("UPDATE operations SET native_id = NULL").Error)
	require.Error(t, r.db.Exec("UPDATE operations SET native_name = NULL").Error)
	changed := op
	changed.NativeName = "other-attempt"
	require.Error(t, r.ValidateOperation(changed))
	require.Error(t, r.BindCreation(&changed, "foreign"))
	require.Error(t, r.DeleteOperation(changed))
	op.NativeID = "discovered-after-lost-response"
	require.NoError(t, r.DeleteOperation(op))
	ops, err := r.Operations(op.RuntimeKind)
	require.NoError(t, err)
	require.Empty(t, ops)
}

func TestCreationRollbackKeepsOwnerPrivateUntilDeletion(t *testing.T) {
	r := executionRepo(t, ":memory:")
	op := namedAttempt("one", "web")
	op.NativeID = "native"
	row := Sandbox{ID: op.PublicID, Name: op.PublicName, NativeID: op.NativeID, RuntimeKind: op.RuntimeKind,
		AttemptToken: op.Token, Isolation: "default", Security: testsupport.CompatiblePolicy(), Tags: map[string]string{"team": "web"}}
	require.NoError(t, r.BeginCreate(op))
	require.NoError(t, r.CommitCreation(op, row))
	checkHidden := func() {
		t.Helper()
		_, err := r.PublishedOwner(row.ID)
		require.ErrorIs(t, err, sandbox.ErrNotFound)
		_, inventory, err := r.ListInventory(t.Context())
		require.NoError(t, err)
		require.Empty(t, inventory)
		_, filtered, err := r.ListTagged(t.Context(), row.RuntimeKind, row.Tags)
		require.NoError(t, err)
		require.Empty(t, filtered)
	}
	checkHidden()
	for _, table := range []string{"sandboxes", "operations"} {
		for _, action := range []string{"IGNORE", "ABORT, 'rollback failed'"} {
			require.NoError(t, r.db.Exec("CREATE TRIGGER prevent_rollback BEFORE UPDATE ON "+table+" BEGIN SELECT RAISE("+action+"); END").Error)
			_, err := r.BeginOperation(row.RuntimeKind, row.NativeID, "delete", nil)
			require.Error(t, err)
			require.NoError(t, r.ValidateOperation(op))
			stored, err := r.FindByID(row.ID)
			require.NoError(t, err)
			require.Empty(t, stored.RecoveryError)
			checkHidden()
			require.NoError(t, r.db.Exec("DROP TRIGGER prevent_rollback").Error)
		}
	}
	remove, err := r.BeginOperation(row.RuntimeKind, row.NativeID, "delete", nil)
	require.NoError(t, err)
	require.Equal(t, "delete", remove.Kind)
	checkHidden()
	require.NoError(t, r.DeleteOperation(*remove))
	require.NoError(t, r.BeginCreate(namedAttempt("other", row.Name)))
}

func TestAdoptionRequiresSuccessfulIntentRetirement(t *testing.T) {
	r := executionRepo(t, ":memory:")
	op := namedAttempt("one", "web")
	op.NativeID = "native"
	row := Sandbox{ID: op.PublicID, Name: op.PublicName, NativeID: op.NativeID, RuntimeKind: op.RuntimeKind, AttemptToken: op.Token,
		Isolation: "default", Security: testsupport.CompatiblePolicy()}
	require.NoError(t, r.BeginCreate(op))
	require.NoError(t, r.CommitCreation(op, row))
	stale := op
	stale.Token = "other-token"
	require.ErrorContains(t, r.DeleteOperation(stale), "ownership changed")
	row.ImageManifest = "verified"
	row.ImageRoot = "root"
	row.Publication = &sandbox.Publication{Started: time.Now()}
	for _, table := range []string{"sandbox_metadata", "sandbox_sessions", "image_metrics", "event_feed"} {
		require.NoError(t, r.db.Exec("CREATE TRIGGER reject_publication BEFORE INSERT ON "+table+" BEGIN SELECT RAISE(ABORT,'disk full'); END").Error)
		require.ErrorContains(t, r.UpdateProvenance(row, true), "disk full")
		require.NoError(t, r.ValidateOperation(op))
		_, err := r.PublishedOwner(row.ID)
		require.ErrorIs(t, err, sandbox.ErrNotFound)
		h, err := r.RuntimeEvents(row.RuntimeKind, nil)
		require.NoError(t, err)
		require.Empty(t, h.Events)
		require.NoError(t, r.db.Exec("DROP TRIGGER reject_publication").Error)
	}
	for _, action := range []string{"IGNORE", "ABORT, 'retirement failed'"} {
		require.NoError(t, r.db.Exec("CREATE TRIGGER prevent_retirement BEFORE DELETE ON operations BEGIN SELECT RAISE("+action+"); END").Error)
		require.Error(t, r.UpdateProvenance(row, true))
		stored, err := r.FindByID(row.ID)
		require.NoError(t, err)
		require.Empty(t, stored.ImageManifest)
		require.NoError(t, r.ValidateOperation(op))
		require.NoError(t, r.db.Exec("DROP TRIGGER prevent_retirement").Error)
	}
	require.NoError(t, r.UpdateProvenance(row, true))
	stop, err := r.BeginOperation(row.RuntimeKind, row.NativeID, "stop", nil)
	require.NoError(t, err)
	require.Error(t, r.DeleteOperation(*stop))
	require.NoError(t, r.ValidateOperation(*stop))
	require.NoError(t, r.ClearOperation(*stop))
}

func TestAdoptionRollsBackWithReplacedOrDuplicateIntent(t *testing.T) {
	for _, scenario := range []string{"replaced", "duplicate"} {
		t.Run(scenario, func(t *testing.T) {
			r := executionRepo(t, ":memory:")
			// Unnamed attempts are outside the partial unique index.
			op := namedAttempt("one", "")
			op.NativeID = "native"
			row := Sandbox{ID: op.PublicID, NativeID: op.NativeID, RuntimeKind: op.RuntimeKind,
				AttemptToken: op.Token, Isolation: "default", Security: testsupport.CompatiblePolicy()}
			require.NoError(t, r.BeginCreate(op))
			require.NoError(t, r.CommitCreation(op, row))

			other := op
			other.ID = "two"
			if scenario == "replaced" {
				require.NoError(t, r.ClearOperation(op))
				other.Token = "replacement"
			}
			require.NoError(t, r.db.Create(&other).Error)
			before, err := r.Operations(op.RuntimeKind)
			require.NoError(t, err)

			candidate := row
			candidate.ImageManifest = "verified"
			require.Error(t, r.UpdateProvenance(candidate, true))
			stored, err := r.FindByID(row.ID)
			require.NoError(t, err)
			require.Equal(t, &row, stored)
			after, err := r.Operations(op.RuntimeKind)
			require.NoError(t, err)
			require.Equal(t, before, after)
		})
	}
}

func TestRetiredCreationCannotAdoptAgainOrEraseOwner(t *testing.T) {
	r := executionRepo(t, ":memory:")
	op := namedAttempt("one", "web")
	op.NativeID = "native"
	row := Sandbox{ID: op.PublicID, Name: op.PublicName, NativeID: op.NativeID, RuntimeKind: op.RuntimeKind, AttemptToken: op.Token,
		Isolation: "default", Security: testsupport.CompatiblePolicy(), ImageRoot: "first", Tags: map[string]string{"env": "prod"}}
	require.NoError(t, r.BeginCreate(op))
	require.NoError(t, r.CommitCreation(op, row))
	require.NoError(t, r.UpdateProvenance(row, true))
	require.NoError(t, r.SaveCommand(Command{ID: "cmd", SandboxID: row.ID}))
	stale := row
	stale.ImageRoot = "second"
	require.Error(t, r.UpdateProvenance(stale, true))
	require.Error(t, r.DeleteOperation(op))
	got, err := r.NamedOwner(op.RuntimeKind, row.Name)
	require.NoError(t, err)
	require.Equal(t, &row, got)
	cmd, err := r.FindCommandByID("cmd")
	require.NoError(t, err)
	require.NotNil(t, cmd)
}

func TestSandboxDeadlineAndOperationSurviveSQLiteReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "durable.db")
	deadline := time.Date(2032, 4, 5, 6, 7, 8, 9, time.UTC)
	db := New(path)
	firstSQL, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	var version int
	require.NoError(t, firstSQL.QueryRow("PRAGMA user_version").Scan(&version))
	require.Equal(t, schemaVersion, version)
	repo := NewRepository(db)
	if err := repo.CreateOwnership(Sandbox{Isolation: "default", Security: testsupport.CompatiblePolicy(),
		ID: "public-id", NativeID: "native-id", RuntimeKind: "docker", AttemptToken: "owner-token",
		ExpiresAt: &deadline, Name: "durable", ImageRoot: "node:25",
	}); err != nil {
		t.Fatal(err)
	}
	op := Operation{ID: "docker:attempt", RuntimeKind: "docker", PublicID: "public-id", NativeID: "native-id", Token: "owner-token", Kind: "restart", Deadline: &deadline}
	if err := db.Create(&op).Error; err != nil {
		t.Fatal(err)
	}
	if err := firstSQL.Close(); err != nil {
		t.Fatal(err)
	}

	reopened := New(path)
	reopenedSQL, err := reopened.DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reopenedSQL.Close() })
	reopenedRepo := NewRepository(reopened)
	row, err := reopenedRepo.FindByID("public-id")
	if err != nil || row == nil || row.ExpiresAt == nil || !row.ExpiresAt.Equal(deadline) {
		t.Fatalf("reopened sandbox deadline=%+v row=%+v err=%v", rowDeadline(row), row, err)
	}
	ops, err := reopenedRepo.Operations("docker")
	if err != nil || len(ops) != 1 {
		t.Fatalf("reopened operations=%+v err=%v", ops, err)
	}
	if ops[0].ID != op.ID || ops[0].Kind != op.Kind || ops[0].RuntimeKind != "docker" || ops[0].NativeID != "native-id" || ops[0].Deadline == nil || !ops[0].Deadline.Equal(deadline) {
		t.Fatalf("reopened operation changed: %+v", ops[0])
	}
}

func TestDeleteOperationRollsBackHistoryOwnershipAndIntentTogether(t *testing.T) {
	db := New(filepath.Join(t.TempDir(), "delete.db"))
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	repo := NewRepository(db)
	if err := repo.CreateOwnership(Sandbox{Isolation: "default", Security: testsupport.CompatiblePolicy(), ID: "public-id", NativeID: "native-id", RuntimeKind: "docker", AttemptToken: "token"}); err != nil {
		t.Fatal(err)
	}
	if err := repo.SaveCommand(Command{ID: "command-id", SandboxID: "public-id", Name: "echo"}); err != nil {
		t.Fatal(err)
	}
	op := Operation{ID: "docker:delete", RuntimeKind: "docker", PublicID: "public-id", NativeID: "native-id", Token: "token", Kind: "delete"}
	if err := db.Create(&op).Error; err != nil {
		t.Fatal(err)
	}
	failure := errors.New("sandbox row delete failed")
	if err := db.Callback().Delete().Before("gorm:delete").Register("test:delete-owner-failure", func(tx *gorm.DB) {
		if tx.Statement.Table == "sandboxes" {
			tx.AddError(failure)
		}
	}); err != nil {
		t.Fatal(err)
	}
	if err := repo.DeleteOperation(op); !errors.Is(err, failure) {
		t.Fatalf("DeleteOperation() error=%v; want injected failure", err)
	}
	assertDeleteState := func(wantPresent bool) {
		t.Helper()
		row, err := repo.FindByID("public-id")
		if err != nil || (row != nil) != wantPresent {
			t.Errorf("owner present=%t want=%t row=%+v err=%v", row != nil, wantPresent, row, err)
		}
		commands, _, err := repo.FindCommandPage("public-id", sandbox.CommandPage{Limit: sandbox.DefaultCommandPageSize})
		if err != nil || (len(commands) == 1) != wantPresent {
			t.Errorf("history count=%d wantPresent=%t err=%v", len(commands), wantPresent, err)
		}
		ops, err := repo.Operations("docker")
		if err != nil || (len(ops) == 1) != wantPresent {
			t.Errorf("intent count=%d wantPresent=%t err=%v", len(ops), wantPresent, err)
		}
	}
	assertDeleteState(true)
	if err := db.Callback().Delete().Remove("test:delete-owner-failure"); err != nil {
		t.Fatal(err)
	}
	if err := repo.DeleteOperation(op); err != nil {
		t.Fatalf("retry DeleteOperation() = %v", err)
	}
	assertDeleteState(false)
}

func rowDeadline(row *Sandbox) *time.Time {
	if row == nil {
		return nil
	}
	return row.ExpiresAt
}
