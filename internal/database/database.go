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
	if err := db.Transaction(initialize); err != nil {
		_ = pool.Close()
		return nil, fmt.Errorf("database: initialize %s: %w", path, err)
	}
	return db, nil
}

// Only an empty database may acquire the current schema. Publish the marker
// atomically with all tables, indexes and triggers.
const schemaVersion = 1
const applicationID = 0x4f534258 // OSBX

func initialize(tx *gorm.DB) error {
	var app, version, objects int
	if err := tx.Raw(`SELECT application_id, user_version, (SELECT count(*) FROM sqlite_schema)
		FROM pragma_application_id, pragma_user_version`).Row().Scan(&app, &version, &objects); err != nil {
		return err
	}
	if app == applicationID && version == schemaVersion {
		return nil
	}
	if app != 0 || version != 0 || objects != 0 {
		return fmt.Errorf("incompatible execution database (schema %d); back up the existing state and select a fresh --data-dir", version)
	}
	if err := tx.Migrator().CreateTable(&Sandbox{}, &sandboxTag{}, &Command{}, &Operation{}, &Snapshot{}, &WarmHistory{}); err != nil {
		return err
	}
	return tx.Exec(fmt.Sprintf(`CREATE UNIQUE INDEX idx_sandboxes_runtime_name
				ON sandboxes(runtime_kind, name) WHERE name <> '';
			CREATE UNIQUE INDEX idx_operations_runtime_name
				ON operations(runtime_kind, public_name) WHERE public_name <> '';
			CREATE TRIGGER delete_sandbox_tags AFTER DELETE ON sandboxes
				BEGIN DELETE FROM sandbox_tags WHERE sandbox_id = OLD.id; END;
			PRAGMA application_id = %d;
			PRAGMA user_version = %d;`, applicationID, schemaVersion)).Error
}
