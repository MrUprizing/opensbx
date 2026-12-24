package database

import (
	"fmt"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// New is for fixtures that cannot proceed without a database.
func New(path string) *gorm.DB {
	db, err := Open(path)
	if err != nil {
		panic(err)
	}
	return db
}

// Open initializes the daemon's private execution database.
func Open(path string) (*gorm.DB, error) {
	db, err := gorm.Open(sqlite.Open(path), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		return nil, fmt.Errorf("database: open %s: %w", path, err)
	}
	pool, err := db.DB()
	if err != nil {
		return nil, err
	}
	// SQLite allows only one writer. Queue short transactions in database/sql
	// instead of racing deferred read-to-write upgrades across connections.
	// This also keeps :memory: fixtures on one database. No native IO runs in tx.
	pool.SetMaxOpenConns(1)
	if err := db.Exec("PRAGMA busy_timeout = 250").Error; err != nil {
		_ = pool.Close()
		return nil, fmt.Errorf("database: set busy timeout: %w", err)
	}
	err = db.AutoMigrate(&Sandbox{}, &sandboxTag{}, &Command{}, &Operation{}, &Snapshot{}, &WarmHistory{})
	if err == nil {
		// Preserve legacy NULL runtimes. A duplicate in a known runtime must
		// fail migration without silently choosing or renaming an owner.
		err = db.Exec(`CREATE UNIQUE INDEX IF NOT EXISTS idx_sandboxes_runtime_name
				ON sandboxes(runtime_kind, name) WHERE name <> '';
			CREATE UNIQUE INDEX IF NOT EXISTS idx_operations_runtime_name
				ON operations(runtime_kind, public_name) WHERE public_name <> '';
			CREATE TRIGGER IF NOT EXISTS delete_sandbox_tags AFTER DELETE ON sandboxes
				BEGIN DELETE FROM sandbox_tags WHERE sandbox_id = OLD.id; END`).Error
	}
	if err == nil {
		// The new history index also covers sandbox-only reads and deletes.
		// Retire prefix indexes only after their replacement is in place.
		err = db.Exec(`DROP INDEX IF EXISTS idx_commands_sandbox_id;
			DROP INDEX IF EXISTS idx_commands_sandbox_started`).Error
	}
	if err != nil {
		_ = pool.Close()
		return nil, fmt.Errorf("database: migrate %s: %w", path, err)
	}
	return db, nil
}
