package database

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestJournalSettingsSurviveConnectionReplacement(t *testing.T) {
	r := executionRepo(t, filepath.Join(t.TempDir(), "settings.db"))
	pool, err := r.db.DB()
	require.NoError(t, err)
	require.Equal(t, 1, pool.Stats().MaxOpenConnections)
	for range 2 {
		var mode string
		require.NoError(t, pool.QueryRow("PRAGMA journal_mode").Scan(&mode))
		require.Equal(t, "wal", mode)
		for name, want := range map[string]int{"synchronous": 2, "busy_timeout": 250, "wal_autocheckpoint": 1000} {
			var n int
			require.NoError(t, pool.QueryRow("PRAGMA "+name).Scan(&n))
			require.Equal(t, want, n, name)
		}
		pool.SetMaxIdleConns(0)
		pool.SetMaxIdleConns(1)
	}
}

func TestRecoverUncheckpointedIntent(t *testing.T) {
	const key = "OPENSBX_TEST_WAL_PATH"
	if path := os.Getenv(key); path != "" {
		require.NoFileExists(t, path)
		db := New(path)
		require.NoError(t, NewRepository(db).BeginCreate(namedAttempt("saved", "web")))
		require.NoError(t, db.Exec("BEGIN IMMEDIATE").Error)
		require.NoError(t, db.Exec("DELETE FROM operations").Error)
		// Exit without closing SQLite, committing the deletion or checkpointing.
		return
	}
	path := filepath.Join(t.TempDir(), "crash.db")
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestRecoverUncheckpointedIntent$")
	cmd.Env = append(os.Environ(), key+"="+path)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", out)
	info, err := os.Stat(path + "-wal")
	require.NoError(t, err)
	require.Positive(t, info.Size())
	r := executionRepo(t, path)
	ops, err := r.Operations("docker")
	require.NoError(t, err)
	require.Len(t, ops, 1)
	require.Equal(t, "web", ops[0].PublicName)
	var busy, frames, copied int
	require.NoError(t, r.db.Raw("PRAGMA wal_checkpoint(TRUNCATE)").Row().Scan(&busy, &frames, &copied))
	require.Zero(t, busy)
	require.Zero(t, frames)
	var integrity string
	require.NoError(t, r.db.Raw("PRAGMA integrity_check").Row().Scan(&integrity))
	require.Equal(t, "ok", integrity)
}

func TestExistingRollbackDatabaseAndOfflineBackup(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "execution.db")
	db, pool, err := connect(path)
	require.NoError(t, err)
	require.NoError(t, db.Transaction(initialize))
	require.NoError(t, NewRepository(db).BeginCreate(namedAttempt("old", "first")))
	require.NoError(t, pool.Close())

	// A valid schema alone is insufficient if the journal cannot be enabled.
	_, err = Open("file:" + filepath.ToSlash(path) + "?mode=ro")
	require.ErrorContains(t, err, "enable WAL")

	r := executionRepo(t, path)
	require.NoError(t, r.BeginCreate(namedAttempt("new", "second")))
	pool, err = r.db.DB()
	require.NoError(t, err)
	require.NoError(t, pool.Close())
	require.NoFileExists(t, path+"-wal")
	require.NoFileExists(t, path+"-shm")
	backup := filepath.Join(dir, "backup.db")
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(backup, data, 0600))
	ops, err := executionRepo(t, backup).Operations("docker")
	require.NoError(t, err)
	require.Len(t, ops, 2)
}
