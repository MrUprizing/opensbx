package database

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"opensbx/internal/sandbox"
)

func TestLookupIndexesMigrateExistingHistory(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy.db")
	old, err := sql.Open("sqlite", path)
	require.NoError(t, err)
	_, err = old.Exec(`
		CREATE TABLE sandboxes (id text PRIMARY KEY, native_id text, name text);
		INSERT INTO sandboxes VALUES ('a', NULL, 'legacy'), ('b', '', 'legacy'), ('c', '', 'legacy');
		CREATE TABLE commands (id text PRIMARY KEY, sandbox_id text, started_at integer);
		CREATE INDEX idx_commands_sandbox_id ON commands(sandbox_id);
		CREATE INDEX idx_commands_sandbox_started ON commands(sandbox_id, started_at);
		INSERT INTO commands VALUES ('later', 'a', 20), ('other', 'b', 5), ('first', 'a', 10);
	`)
	require.NoError(t, err)
	require.NoError(t, old.Close())

	for _, phase := range []string{"migrate", "reopen"} {
		t.Run(phase, func(t *testing.T) {
			r := executionRepo(t, path)
			for index, columns := range map[string][]string{
				"idx_sandboxes_native_id":     {"native_id"},
				"idx_sandboxes_name":          {"name"},
				"idx_sandboxes_runtime_name":  {"runtime_kind", "name"},
				"idx_operations_runtime_name": {"runtime_kind", "public_name"},
				"idx_sandbox_tags_lookup":     {"key", "value", "sandbox_id"},
				"idx_commands_history":        {"sandbox_id", "started_at", "id"},
			} {
				var got []string
				require.NoError(t, r.db.Raw("SELECT name FROM pragma_index_info(?) ORDER BY seqno", index).Scan(&got).Error)
				require.Equal(t, columns, got, index)
			}
			require.False(t, r.db.Migrator().HasIndex(&Command{}, "idx_commands_sandbox_id"))
			require.False(t, r.db.Migrator().HasIndex(&Command{}, "idx_commands_sandbox_started"))
			row, err := r.FindByName("legacy")
			require.NoError(t, err)
			require.NotNil(t, row)
			require.Equal(t, "a", row.ID)
			for _, id := range []string{"a", "b", "c"} {
				row, err := r.FindByNativeID(id)
				require.NoError(t, err)
				require.NotNil(t, row)
				require.Equal(t, id, row.ID)
			}
			rows, err := r.NativeView().FindCommandsBySandbox("a")
			require.NoError(t, err)
			require.Equal(t, []Command{
				{ID: "first", SandboxID: "a", StartedAt: 10},
				{ID: "later", SandboxID: "a", StartedAt: 20},
			}, rows)
		})
	}
}

func TestLifecycleReusesOwnerWithoutSkippingUnboundIntent(t *testing.T) {
	r := executionRepo(t, ":memory:")
	row := Sandbox{ID: "public", NativeID: "native", RuntimeKind: "docker", AttemptToken: "token"}
	require.NoError(t, r.CreateOwnership(row))
	// A failed bind can leave only the attempt token linking this intent to its owner.
	require.NoError(t, r.BeginCreate(Operation{ID: "attempt", RuntimeKind: "docker", Token: row.AttemptToken, Kind: "create"}))
	reads := 0
	require.NoError(t, r.db.Callback().Query().Before("gorm:query").Register("test:owner", func(tx *gorm.DB) {
		if tx.Statement.Table == "sandboxes" {
			reads++
		}
	}))
	require.ErrorContains(t, r.RequireIdle("docker", "native"), "pending create")
	require.Equal(t, 1, reads)
	reads = 0
	require.ErrorContains(t, r.SetDeadline("native", "docker", nil), "pending create")
	require.Equal(t, 1, reads)
	reads = 0
	_, err := r.BeginOperation("docker", "native", "start", nil)
	require.ErrorContains(t, err, "pending create")
	require.Equal(t, 1, reads)
}

func TestNativeDeleteResolvesBothTablesWithOneStoredKey(t *testing.T) {
	r := executionRepo(t, ":memory:")
	for _, row := range []Sandbox{{ID: "public", NativeID: "native"}, {ID: "other", NativeID: "public"}} {
		require.NoError(t, r.CreateOwnership(row))
		require.NoError(t, r.SaveCommand(Command{ID: "cmd-" + row.ID, SandboxID: row.ID}))
	}
	require.NoError(t, r.db.Exec("UPDATE sandboxes SET ports = 'invalid' WHERE id = 'public'").Error)
	require.ErrorContains(t, r.NativeView().DeleteSandbox("native"), "invalid character")
	require.NoError(t, r.db.Exec("UPDATE sandboxes SET ports = NULL WHERE id = 'public'").Error)
	cmd, err := r.NativeView().FindCommandByID("cmd-public")
	require.NoError(t, err)
	require.NotNil(t, cmd)
	require.Equal(t, "native", cmd.SandboxID)
	require.NoError(t, r.NativeView().DeleteSandbox("native"))
	owners, err := r.FindAll()
	require.NoError(t, err)
	require.Len(t, owners, 1)
	require.Equal(t, "other", owners[0].ID)
	deleted, err := r.FindCommandByID("cmd-public")
	require.NoError(t, err)
	require.Nil(t, deleted)
	retained, err := r.FindCommandByID("cmd-other")
	require.NoError(t, err)
	require.NotNil(t, retained)
	require.Equal(t, "other", retained.SandboxID)
}

func TestCommandHistoryReadsOwnerOncePerLookupKey(t *testing.T) {
	r := executionRepo(t, ":memory:")
	require.NoError(t, r.CreateOwnership(Sandbox{ID: "public", NativeID: "native"}))
	require.NoError(t, r.CreateOwnership(Sandbox{ID: "legacy"}))
	for _, id := range []string{"public", "legacy", "orphan"} {
		for i := range 25 {
			require.NoError(t, r.SaveCommand(Command{ID: fmt.Sprintf("%s-%d", id, i), SandboxID: id, StartedAt: int64(i)}))
		}
	}
	queries := 0
	require.NoError(t, r.db.Callback().Query().Before("gorm:query").Register("test:count", func(*gorm.DB) { queries++ }))
	for _, tc := range []struct {
		repo      *Repository
		key, want string
		reads     int
	}{
		{r, "public", "public", 1},
		{r.NativeView(), "native", "native", 2},
		{r.NativeView(), "legacy", "legacy", 2},
		{r.NativeView(), "public", "native", 3},
		{r.NativeView(), "orphan", "orphan", 3},
	} {
		queries = 0
		rows, err := tc.repo.FindCommandsBySandbox(tc.key)
		require.NoError(t, err)
		require.LessOrEqual(t, queries, tc.reads, tc.key)
		require.Len(t, rows, 25)
		for i, row := range rows {
			require.Equal(t, tc.want, row.SandboxID)
			require.Equal(t, int64(i), row.StartedAt)
		}
	}
}

func TestCommandPageSeeksPastTiesWithConcurrentInserts(t *testing.T) {
	r := executionRepo(t, ":memory:")
	for _, limit := range []int{-1, 0, 201} {
		_, _, err := r.FindCommandPage("public", &sandbox.CommandPage{Limit: limit})
		require.ErrorIs(t, err, sandbox.ErrInvalidInput)
	}
	page := &sandbox.CommandPage{Limit: 1}
	rows, next, err := r.FindCommandPage("public", page)
	require.NoError(t, err)
	require.Empty(t, rows)
	require.Nil(t, next)
	for _, id := range []string{"b", "d"} {
		require.NoError(t, r.SaveCommand(Command{ID: id, SandboxID: "public"}))
	}
	rows, next, err = r.FindCommandPage("public", page)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, "b", rows[0].ID)
	require.Equal(t, &sandbox.CommandCursor{ID: "b"}, next)
	// An earlier insert must not shift the next page, and a later one is visible.
	for _, id := range []string{"a", "c"} {
		require.NoError(t, r.SaveCommand(Command{ID: id, SandboxID: "public"}))
	}
	page.After, page.Limit = next, 2
	rows, next, err = r.FindCommandPage("public", page)
	require.NoError(t, err)
	require.Equal(t, []Command{{ID: "c", SandboxID: "public"}, {ID: "d", SandboxID: "public"}}, rows)
	require.Nil(t, next)
}
