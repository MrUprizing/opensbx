package database

// The replay window and per-owner history have independent lifetimes. Both
// sequences are contiguous, so eviction is one indexed delete, even under load.
const historyDDL = `
CREATE TABLE sandbox_metadata (
	sandbox_id TEXT PRIMARY KEY, runtime_kind TEXT NOT NULL, name TEXT NOT NULL,
	created_at DATETIME NOT NULL, last_started_at DATETIME NOT NULL, last_stopped_at DATETIME,
	active_since_ms INTEGER, active_time_ms INTEGER NOT NULL DEFAULT 0 CHECK(active_time_ms >= 0),
	session_id INTEGER NOT NULL DEFAULT 1, deadline_ms INTEGER, warning_ms INTEGER,
	commands INTEGER NOT NULL DEFAULT 0, failed_commands INTEGER NOT NULL DEFAULT 0,
	peak_memory_bytes INTEGER CHECK(peak_memory_bytes >= 0),
	stop_reason TEXT NOT NULL DEFAULT '',
	cpu_limit REAL NOT NULL, memory_mib INTEGER NOT NULL, initial_ttl_seconds INTEGER NOT NULL,
	provisioning_duration_ms INTEGER NOT NULL CHECK(provisioning_duration_ms >= 0),
	prewarmed INTEGER NOT NULL CHECK(prewarmed IN (0,1)),
	source_type TEXT NOT NULL CHECK(source_type IN ('image','workspace','snapshot','clone')),
	workspace_commit TEXT, workspace_destination TEXT, workspace_size_bytes INTEGER, workspace_digest TEXT
) WITHOUT ROWID;
CREATE INDEX idx_warning ON sandbox_metadata(runtime_kind,warning_ms) WHERE warning_ms IS NOT NULL;

CREATE TABLE sandbox_sessions (
	sandbox_id TEXT NOT NULL, id INTEGER NOT NULL, started_ms INTEGER NOT NULL,
	ended_ms INTEGER, reason TEXT NOT NULL DEFAULT '',
	commands INTEGER NOT NULL DEFAULT 0, failed_commands INTEGER NOT NULL DEFAULT 0,
	peak_memory_bytes INTEGER, cpu_ns INTEGER, rx_bytes INTEGER, tx_bytes INTEGER,
	base_cpu_ns INTEGER, base_rx_bytes INTEGER, base_tx_bytes INTEGER, sampled_ms INTEGER,
	PRIMARY KEY (sandbox_id,id)
) WITHOUT ROWID;
CREATE TRIGGER trim_sessions AFTER INSERT ON sandbox_sessions WHEN NEW.id > 128
	BEGIN DELETE FROM sandbox_sessions WHERE sandbox_id=NEW.sandbox_id AND id=NEW.id-128; END;

CREATE TABLE event_feed (
	runtime_kind TEXT NOT NULL, id INTEGER NOT NULL, sandbox_id TEXT NOT NULL, name TEXT NOT NULL,
	session_id INTEGER NOT NULL, event_type TEXT NOT NULL, occurred_at INTEGER NOT NULL, reason TEXT NOT NULL,
	duration_ms INTEGER CHECK(duration_ms >= 0), snapshot_id TEXT, command_id TEXT, exit_code INTEGER, deadline_ms INTEGER,
	PRIMARY KEY (runtime_kind,id)
) WITHOUT ROWID;
CREATE TABLE sandbox_events (
	sandbox_id TEXT NOT NULL, seq INTEGER NOT NULL, id INTEGER NOT NULL,
	session_id INTEGER NOT NULL, event_type TEXT NOT NULL, occurred_at INTEGER NOT NULL, reason TEXT NOT NULL,
	duration_ms INTEGER, snapshot_id TEXT, command_id TEXT, exit_code INTEGER, deadline_ms INTEGER,
	PRIMARY KEY (sandbox_id,seq)
) WITHOUT ROWID;
CREATE TRIGGER trim_feed AFTER INSERT ON event_feed WHEN NEW.id > 4096
	BEGIN DELETE FROM event_feed WHERE runtime_kind=NEW.runtime_kind AND id=NEW.id-4096; END;
CREATE TRIGGER retain_history AFTER INSERT ON event_feed WHEN NEW.event_type <> 'deleted'
	BEGIN
		INSERT INTO sandbox_events VALUES (NEW.sandbox_id,
			coalesce((SELECT seq FROM sandbox_events WHERE sandbox_id=NEW.sandbox_id ORDER BY seq DESC LIMIT 1),0)+1,
			NEW.id, NEW.session_id, NEW.event_type, NEW.occurred_at, NEW.reason, NEW.duration_ms,
			NEW.snapshot_id, NEW.command_id, NEW.exit_code, NEW.deadline_ms);
	END;
CREATE TRIGGER trim_sandbox_events AFTER INSERT ON sandbox_events WHEN NEW.seq > 128
	BEGIN DELETE FROM sandbox_events WHERE sandbox_id=NEW.sandbox_id AND seq=NEW.seq-128; END;
CREATE TRIGGER delete_sandbox_metadata AFTER DELETE ON sandboxes
	BEGIN
		DELETE FROM sandbox_metadata WHERE sandbox_id=OLD.id;
		DELETE FROM sandbox_sessions WHERE sandbox_id=OLD.id;
		DELETE FROM sandbox_events WHERE sandbox_id=OLD.id;
	END;

CREATE TRIGGER register_command AFTER INSERT ON commands
	WHEN EXISTS (SELECT 1 FROM sandbox_metadata WHERE sandbox_id=NEW.sandbox_id AND active_since_ms IS NOT NULL)
	BEGIN
		UPDATE commands SET session_id=(SELECT session_id FROM sandbox_metadata WHERE sandbox_id=NEW.sandbox_id)
			WHERE id=NEW.id;
		UPDATE sandbox_metadata SET commands=commands+1 WHERE sandbox_id=NEW.sandbox_id;
		UPDATE sandbox_sessions SET commands=commands+1 WHERE sandbox_id=NEW.sandbox_id
			AND id=(SELECT session_id FROM sandbox_metadata WHERE sandbox_id=NEW.sandbox_id);
	END;
CREATE TRIGGER record_failure AFTER UPDATE OF exit_code ON commands
	WHEN OLD.exit_code IS NULL AND NEW.exit_code <> 0 AND NEW.session_id IS NOT NULL
	BEGIN
		UPDATE sandbox_metadata SET failed_commands=failed_commands+1 WHERE sandbox_id=NEW.sandbox_id;
		UPDATE sandbox_sessions SET failed_commands=failed_commands+1 WHERE sandbox_id=NEW.sandbox_id AND id=NEW.session_id;
	END;
`
