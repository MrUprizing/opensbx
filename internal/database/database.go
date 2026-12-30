package database

import (
	"database/sql"
	"fmt"
	"slices"
	"strings"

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
	db, pool, err := connect(path)
	if err != nil {
		return nil, err
	}
	if err := db.Transaction(initialize); err != nil {
		_ = pool.Close()
		return nil, fmt.Errorf("database: initialize %s: %w", path, err)
	}
	// The journal mode persists in the file. Never change it before checking
	// the application ID, version and DDL of an existing execution store.
	var mode string
	if err := pool.QueryRow("PRAGMA journal_mode=WAL").Scan(&mode); err != nil {
		_ = pool.Close()
		return nil, fmt.Errorf("database: enable WAL: %w", err)
	}
	if mode != "wal" && mode != "memory" {
		_ = pool.Close()
		return nil, fmt.Errorf("database: requested WAL, got journal mode %q", mode)
	}
	return db, nil
}

func connect(path string) (*gorm.DB, *sql.DB, error) {
	// These settings are connection-local. Apply them again if database/sql
	// replaces the connection after cancellation or a driver error.
	sep := "?"
	if strings.Contains(path, "?") {
		sep = "&"
	}
	dsn := path + sep + "_pragma=busy_timeout(250)&_pragma=synchronous(FULL)&_pragma=wal_autocheckpoint(1000)"
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		return nil, nil, fmt.Errorf("database: open %s: %w", path, err)
	}
	pool, err := db.DB()
	if err != nil {
		return nil, nil, err
	}
	// SQLite allows only one writer. Queue short transactions in database/sql
	// instead of racing deferred read-to-write upgrades across connections.
	// This also keeps :memory: fixtures on one database. No native IO runs in tx.
	pool.SetMaxOpenConns(1)
	return db, pool, nil
}

// Only an empty database may acquire the current schema. Publish the marker
// atomically with all tables, indexes and triggers.
const schemaVersion = 5
const applicationID = 0x4f534258 // OSBX

func initialize(tx *gorm.DB) error {
	var app, version, objects int
	if err := tx.Raw(`SELECT application_id, user_version, (SELECT count(*) FROM sqlite_schema)
		FROM pragma_application_id, pragma_user_version`).Row().Scan(&app, &version, &objects); err != nil {
		return err
	}
	if app == applicationID && version == schemaVersion {
		// Compare against a fresh schema, never run migrations on user state.
		expected, err := referenceDDL()
		if err != nil {
			return err
		}
		actual, err := schemaDDL(tx)
		if err != nil {
			return err
		}
		if slices.Equal(actual, expected) {
			return nil
		}
	}
	if app != 0 || version != 0 || objects != 0 {
		return fmt.Errorf("incompatible execution database (schema %d); back up the existing state and select a fresh --data-dir", version)
	}
	return createSchema(tx)
}

func referenceDDL() ([]string, error) {
	db, pool, err := connect(":memory:")
	if err != nil {
		return nil, err
	}
	defer pool.Close()
	if err := createSchema(db); err != nil {
		return nil, err
	}
	return schemaDDL(db)
}

func createSchema(tx *gorm.DB) error {
	if err := tx.Migrator().CreateTable(&Sandbox{}, &sandboxTag{}, &Command{}, &Operation{}, &Snapshot{}, &WarmHistory{}, &Volume{}, &volumeAttachment{}); err != nil {
		return err
	}
	if err := tx.Exec(historyDDL).Error; err != nil {
		return err
	}
	return tx.Exec(fmt.Sprintf(`CREATE TABLE image_metrics (
				runtime_kind TEXT NOT NULL, image_root TEXT NOT NULL,
				creations INTEGER NOT NULL CHECK(creations > 0), provisioning_ms INTEGER NOT NULL CHECK(provisioning_ms >= 0),
				warm_hits INTEGER NOT NULL, warm_misses INTEGER NOT NULL, last_used INTEGER NOT NULL,
				CHECK(warm_hits >= 0 AND warm_misses >= 0 AND warm_hits + warm_misses <= creations),
				PRIMARY KEY(runtime_kind, image_root)
			) WITHOUT ROWID;
			CREATE INDEX idx_image_metrics_recent ON image_metrics(runtime_kind, last_used DESC, image_root);
			CREATE TRIGGER trim_image_metrics AFTER INSERT ON image_metrics
				BEGIN DELETE FROM image_metrics WHERE runtime_kind = NEW.runtime_kind AND image_root = (
					SELECT image_root FROM image_metrics WHERE runtime_kind = NEW.runtime_kind
					ORDER BY last_used DESC, image_root LIMIT 1 OFFSET 64
				); END;
			CREATE UNIQUE INDEX idx_sandboxes_runtime_name
				ON sandboxes(runtime_kind, name) WHERE name <> '';
			CREATE UNIQUE INDEX idx_operations_runtime_name
				ON operations(runtime_kind, public_name) WHERE public_name <> '';
			CREATE INDEX idx_pending_capture ON sandboxes(runtime_kind, snapshot_retry_at, id) WHERE snapshot_status = 'pending';
			CREATE INDEX idx_automatic_versions ON snapshots(sandbox_id, created_at DESC, id)
				WHERE ready = 1 AND [trigger] IN ('stop','ttl');
			CREATE TRIGGER replace_last_snapshot AFTER UPDATE OF ready ON snapshots
				WHEN OLD.ready = 1 AND NEW.ready = 0 AND EXISTS
					(SELECT 1 FROM sandboxes WHERE id = OLD.sandbox_id AND last_snapshot_id = OLD.id)
				BEGIN
					UPDATE sandboxes SET last_snapshot_id = COALESCE((
						SELECT id FROM snapshots WHERE sandbox_id = OLD.sandbox_id
							AND ready = 1 AND [trigger] IN ('stop','ttl')
						ORDER BY created_at DESC, id LIMIT 1), '')
					WHERE id = OLD.sandbox_id;
					UPDATE sandboxes SET
						snapshot_status = CASE WHEN last_snapshot_id = '' THEN '' ELSE 'ready' END,
						snapshot_trigger = COALESCE((SELECT [trigger] FROM snapshots WHERE id = last_snapshot_id), '')
					WHERE id = OLD.sandbox_id AND snapshot_status = 'ready';
				END;
			CREATE TRIGGER delete_sandbox_tags AFTER DELETE ON sandboxes
				BEGIN DELETE FROM sandbox_tags WHERE sandbox_id = OLD.id; END;
			CREATE UNIQUE INDEX idx_volume_writer ON volume_attachments(volume_id) WHERE read_only = 0;
			CREATE TRIGGER detach_sandbox_volumes AFTER DELETE ON sandboxes
				BEGIN DELETE FROM volume_attachments WHERE sandbox_id = OLD.id; END;
			CREATE TRIGGER detach_unbound_volumes AFTER DELETE ON operations
				WHEN OLD.kind = 'create' AND NOT EXISTS (SELECT 1 FROM sandboxes WHERE id = OLD.public_id)
				BEGIN DELETE FROM volume_attachments WHERE sandbox_id = OLD.public_id; END;
			PRAGMA application_id = %d;
			PRAGMA user_version = %d;`, applicationID, schemaVersion)).Error
}

// Compare complete definitions, including partial predicates and triggers.
// GORM emits trailing named CHECK constraints in Go map iteration order.
func schemaDDL(db *gorm.DB) ([]string, error) {
	var ddl []string
	if err := db.Raw(`SELECT sql FROM sqlite_schema WHERE name NOT GLOB 'sqlite_*' ORDER BY type, name`).Scan(&ddl).Error; err != nil {
		return nil, err
	}
	for i, sql := range ddl {
		if strings.HasPrefix(sql, "CREATE TABLE ") && strings.HasSuffix(sql, ")") {
			parts := strings.Split(strings.TrimSuffix(sql, ")"), ",CONSTRAINT ")
			slices.Sort(parts[1:])
			ddl[i] = strings.Join(parts, ",CONSTRAINT ") + ")"
		}
	}
	return ddl, nil
}
