-- Exact preservation schema version 10 (main's real DDL up to archive
-- members) on upstream schema version 2: the v9 fixture with scan_errors
-- accepting op 'archive', plus archive_members, its FTS5 index and triggers,
-- with one indexed archive member and one archive error.
PRAGMA foreign_keys=OFF;
BEGIN;
CREATE TABLE metadata (
			key TEXT PRIMARY KEY,
			value TEXT NOT NULL
		);
CREATE TABLE drives (
			id TEXT PRIMARY KEY,
			name TEXT NOT NULL COLLATE NOCASE,
			source_path TEXT NOT NULL DEFAULT '',
			location TEXT NOT NULL DEFAULT '',
			notes TEXT NOT NULL DEFAULT '',
			tags TEXT NOT NULL DEFAULT '[]',
			fingerprint TEXT NOT NULL DEFAULT '',
			latest_snapshot_id INTEGER,
			created_at INTEGER NOT NULL,
			updated_at INTEGER NOT NULL,
			UNIQUE(name),
			FOREIGN KEY(latest_snapshot_id) REFERENCES snapshots(id)
		);
CREATE TABLE snapshots (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			drive_id TEXT NOT NULL,
			source_path TEXT NOT NULL,
			status TEXT NOT NULL CHECK(status IN ('scanning','complete','failed')),
			hash_mode TEXT NOT NULL DEFAULT 'none',
			file_count INTEGER NOT NULL DEFAULT 0,
			directory_count INTEGER NOT NULL DEFAULT 0,
			total_bytes INTEGER NOT NULL DEFAULT 0,
			error_count INTEGER NOT NULL DEFAULT 0,
			started_at INTEGER NOT NULL,
			completed_at INTEGER,
			failure TEXT NOT NULL DEFAULT '',
			FOREIGN KEY(drive_id) REFERENCES drives(id) ON DELETE CASCADE
		);
CREATE TABLE entries (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			snapshot_id INTEGER NOT NULL,
			path TEXT NOT NULL,
			parent_path TEXT NOT NULL DEFAULT '',
			name TEXT NOT NULL,
			extension TEXT NOT NULL DEFAULT '',
			kind TEXT NOT NULL CHECK(kind IN ('file','directory','symlink')),
			size INTEGER NOT NULL DEFAULT 0,
			modified_at INTEGER NOT NULL DEFAULT 0,
			hash TEXT NOT NULL DEFAULT '',
			hidden INTEGER NOT NULL DEFAULT 0,
			FOREIGN KEY(snapshot_id) REFERENCES snapshots(id) ON DELETE CASCADE,
			UNIQUE(snapshot_id, path)
		);
CREATE INDEX idx_entries_snapshot_parent ON entries(snapshot_id, parent_path, kind, name);
CREATE INDEX idx_entries_snapshot_extension ON entries(snapshot_id, extension);
CREATE INDEX idx_entries_hash ON entries(hash, size) WHERE hash <> '';
CREATE INDEX idx_snapshots_drive ON snapshots(drive_id, id DESC);
CREATE TABLE catalog_imports (
			digest TEXT PRIMARY KEY,
			target_snapshot_id INTEGER NOT NULL UNIQUE,
			trusted_full_hashes INTEGER NOT NULL DEFAULT 0 CHECK(trusted_full_hashes IN (0,1)),
			imported_at INTEGER NOT NULL,
			FOREIGN KEY(target_snapshot_id) REFERENCES snapshots(id) ON DELETE CASCADE
		);
CREATE VIRTUAL TABLE entries_fts USING fts5(
			name,
			path,
			content='entries',
			content_rowid='id',
			tokenize='unicode61 remove_diacritics 2'
		);
CREATE TRIGGER entries_ai AFTER INSERT ON entries BEGIN
			INSERT INTO entries_fts(rowid, name, path) VALUES (new.id, new.name, new.path);
		END;
CREATE TRIGGER entries_ad AFTER DELETE ON entries BEGIN
			INSERT INTO entries_fts(entries_fts, rowid, name, path) VALUES ('delete', old.id, old.name, old.path);
		END;
CREATE TRIGGER entries_au AFTER UPDATE ON entries BEGIN
			INSERT INTO entries_fts(entries_fts, rowid, name, path) VALUES ('delete', old.id, old.name, old.path);
			INSERT INTO entries_fts(rowid, name, path) VALUES (new.id, new.name, new.path);
		END;
CREATE TABLE scan_errors (
			snapshot_id INTEGER NOT NULL REFERENCES snapshots(id) ON DELETE CASCADE,
			path TEXT NOT NULL,
			op TEXT NOT NULL CHECK (op IN ('walk','stat','hash','archive')),
			message TEXT NOT NULL,
			PRIMARY KEY (snapshot_id, path, op)
		);
CREATE TABLE verify_runs (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			drive_id TEXT NOT NULL REFERENCES drives(id) ON DELETE CASCADE,
			snapshot_id INTEGER NOT NULL REFERENCES snapshots(id) ON DELETE CASCADE,
			mount_path TEXT NOT NULL,
			status TEXT NOT NULL CHECK (status IN ('running','interrupted','failed','complete')),
			last_path TEXT NOT NULL DEFAULT '',
			files_ok INTEGER NOT NULL DEFAULT 0,
			files_corrupt INTEGER NOT NULL DEFAULT 0,
			files_modified INTEGER NOT NULL DEFAULT 0,
			files_missing INTEGER NOT NULL DEFAULT 0,
			files_unreadable INTEGER NOT NULL DEFAULT 0,
			files_unhashed INTEGER NOT NULL DEFAULT 0,
			bytes_read INTEGER NOT NULL DEFAULT 0,
			started_at INTEGER NOT NULL,
			updated_at INTEGER NOT NULL,
			completed_at INTEGER,
			failure TEXT NOT NULL DEFAULT ''
		);
CREATE INDEX idx_verify_runs_drive ON verify_runs(drive_id, id DESC);
CREATE TABLE verify_results (
			run_id INTEGER NOT NULL REFERENCES verify_runs(id) ON DELETE CASCADE,
			path TEXT NOT NULL,
			outcome TEXT NOT NULL CHECK (outcome IN ('corrupt','modified','missing','unreadable')),
			expected_hash TEXT NOT NULL,
			actual_hash TEXT NOT NULL DEFAULT '',
			expected_size INTEGER NOT NULL,
			actual_size INTEGER,
			expected_mtime INTEGER NOT NULL,
			actual_mtime INTEGER,
			message TEXT NOT NULL DEFAULT '',
			PRIMARY KEY (run_id, path)
		);
CREATE TABLE device_identities (
			drive_id TEXT NOT NULL REFERENCES drives(id) ON DELETE CASCADE,
			kind TEXT NOT NULL CHECK (kind IN ('fs_uuid','part_uuid','disk_serial','wwn','volume_serial','fs_label')),
			value TEXT NOT NULL,
			first_seen INTEGER NOT NULL,
			last_seen INTEGER NOT NULL,
			PRIMARY KEY (drive_id, kind, value)
		);
CREATE INDEX idx_device_identities_value ON device_identities(kind, value);
CREATE TABLE drive_policies (
			drive_id TEXT PRIMARY KEY REFERENCES drives(id) ON DELETE CASCADE,
			site TEXT NOT NULL DEFAULT 'onsite' CHECK (site IN ('onsite','offsite','remote')),
			media_type TEXT NOT NULL DEFAULT 'hdd' CHECK (media_type IN ('hdd','ssd','lto','optical','nas','cloud','other')),
			verify_every_days INTEGER,
			purchased_on TEXT,
			retired_at INTEGER
		);
CREATE TABLE drive_events (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			drive_id TEXT NOT NULL REFERENCES drives(id) ON DELETE CASCADE,
			kind TEXT NOT NULL CHECK (kind IN ('connected','scanned','verified','smart','restored','retired','note')),
			at INTEGER NOT NULL,
			detail TEXT NOT NULL DEFAULT '{}'
		);
CREATE INDEX idx_drive_events_drive ON drive_events(drive_id, id DESC);
CREATE TABLE smart_reports (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			drive_id TEXT NOT NULL REFERENCES drives(id) ON DELETE CASCADE,
			captured_at INTEGER NOT NULL,
			passed INTEGER,
			power_on_hours INTEGER,
			reallocated INTEGER,
			pending INTEGER,
			offline_uncorrectable INTEGER,
			udma_crc_errors INTEGER,
			temperature_c INTEGER,
			raw_json TEXT NOT NULL
		);
CREATE INDEX idx_smart_reports_drive ON smart_reports(drive_id, id DESC);
CREATE TABLE restore_runs (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			drive_id TEXT NOT NULL REFERENCES drives(id) ON DELETE CASCADE,
			snapshot_id INTEGER NOT NULL REFERENCES snapshots(id) ON DELETE CASCADE,
			mount_path TEXT NOT NULL,
			dest_path TEXT NOT NULL,
			selection TEXT NOT NULL DEFAULT '[]',
			allow_unhashed INTEGER NOT NULL DEFAULT 0,
			status TEXT NOT NULL CHECK (status IN ('running','interrupted','failed','complete')),
			last_path TEXT NOT NULL DEFAULT '',
			files_restored INTEGER NOT NULL DEFAULT 0,
			files_present INTEGER NOT NULL DEFAULT 0,
			files_unverified INTEGER NOT NULL DEFAULT 0,
			files_conflict INTEGER NOT NULL DEFAULT 0,
			files_corrupt INTEGER NOT NULL DEFAULT 0,
			files_missing INTEGER NOT NULL DEFAULT 0,
			files_unreadable INTEGER NOT NULL DEFAULT 0,
			files_skipped INTEGER NOT NULL DEFAULT 0,
			files_unhashed INTEGER NOT NULL DEFAULT 0,
			files_unwritable INTEGER NOT NULL DEFAULT 0,
			bytes_written INTEGER NOT NULL DEFAULT 0,
			started_at INTEGER NOT NULL,
			updated_at INTEGER NOT NULL,
			completed_at INTEGER,
			failure TEXT NOT NULL DEFAULT ''
		);
CREATE INDEX idx_restore_runs_drive ON restore_runs(drive_id, id DESC);
CREATE TABLE restore_items (
			run_id INTEGER NOT NULL REFERENCES restore_runs(id) ON DELETE CASCADE,
			path TEXT NOT NULL,
			outcome TEXT NOT NULL CHECK (outcome IN ('unverified','conflict','corrupt_source','missing','unreadable','skipped','unhashed','unwritable')),
			expected_hash TEXT NOT NULL,
			actual_hash TEXT NOT NULL DEFAULT '',
			size INTEGER NOT NULL,
			message TEXT NOT NULL DEFAULT '',
			PRIMARY KEY (run_id, path)
		);
CREATE TABLE projects (
			id TEXT PRIMARY KEY,
			name TEXT NOT NULL COLLATE NOCASE UNIQUE,
			description TEXT NOT NULL DEFAULT '',
			tags TEXT NOT NULL DEFAULT '[]',
			started_on TEXT,
			ended_on TEXT,
			min_copies INTEGER NOT NULL DEFAULT 2 CHECK (min_copies >= 1),
			created_at INTEGER NOT NULL,
			updated_at INTEGER NOT NULL
		);
CREATE TABLE project_roots (
			project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
			drive_id TEXT NOT NULL REFERENCES drives(id) ON DELETE CASCADE,
			path TEXT NOT NULL,
			role TEXT NOT NULL DEFAULT 'master' CHECK (role IN ('master','copy','export','reference')),
			PRIMARY KEY (project_id, drive_id, path)
		);
INSERT INTO metadata(key, value) VALUES('schema_version', '2');
INSERT INTO drives(id, name, source_path, location, notes, tags, fingerprint, latest_snapshot_id, created_at, updated_at)
VALUES('drv_0a0b0c0d0e0f', 'Upstream', 'E:/UPSTREAM', 'Shelf V2', 'Created from the upstream v2 schema fixture.', '["upstream"]', '', NULL, 100, 110);
INSERT INTO snapshots(id, drive_id, source_path, status, hash_mode, file_count, directory_count, total_bytes, error_count, started_at, completed_at, failure)
VALUES(1, 'drv_0a0b0c0d0e0f', 'E:/UPSTREAM', 'complete', 'full', 1, 0, 3, 2, 100, 110, '');
INSERT INTO entries(snapshot_id, path, parent_path, name, extension, kind, size, modified_at, hash, hidden)
VALUES(1, 'upstream.txt', '', 'upstream.txt', 'txt', 'file', 3, 105, 'sha256:ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad', 0);
UPDATE drives SET latest_snapshot_id=1 WHERE id='drv_0a0b0c0d0e0f';
INSERT INTO metadata(key, value) VALUES('preservation_schema_version', '10');
INSERT INTO scan_errors(snapshot_id, path, op, message) VALUES(1, 'locked.txt', 'hash', 'permission denied');
INSERT INTO verify_runs(id, drive_id, snapshot_id, mount_path, status, last_path, files_ok, bytes_read, started_at, updated_at, completed_at)
VALUES(1, 'drv_0a0b0c0d0e0f', 1, '/mnt/upstream', 'complete', 'upstream.txt', 1, 3, 200, 210, 210);
INSERT INTO device_identities(drive_id, kind, value, first_seen, last_seen) VALUES('drv_0a0b0c0d0e0f', 'fs_uuid', 'f1e2d3c4', 200, 210);
INSERT INTO drive_policies(drive_id, site, media_type, verify_every_days) VALUES('drv_0a0b0c0d0e0f', 'offsite', 'hdd', 180);
INSERT INTO drive_events(drive_id, kind, at, detail) VALUES('drv_0a0b0c0d0e0f', 'verified', 210, '{"summary":"verified"}');
INSERT INTO smart_reports(drive_id, captured_at, passed, raw_json) VALUES('drv_0a0b0c0d0e0f', 220, 1, '{}');
INSERT INTO restore_runs(id, drive_id, snapshot_id, mount_path, dest_path, status, last_path, files_restored, bytes_written, started_at, updated_at, completed_at)
VALUES(1, 'drv_0a0b0c0d0e0f', 1, '/mnt/upstream', '/srv/restored', 'complete', 'upstream.txt', 1, 3, 300, 310, 310);
INSERT INTO projects(id, name, created_at, updated_at) VALUES('prj_0a0b0c0d0e0f', 'Archive', 400, 400);
INSERT INTO project_roots(project_id, drive_id, path, role) VALUES('prj_0a0b0c0d0e0f', 'drv_0a0b0c0d0e0f', '', 'master');
INSERT INTO snapshots(id, drive_id, source_path, status, hash_mode, started_at) VALUES(2, 'drv_0a0b0c0d0e0f', 'E:/UPSTREAM', 'scanning', 'none', 1764800000);
CREATE TABLE scan_runs (
	snapshot_id INTEGER PRIMARY KEY REFERENCES snapshots(id) ON DELETE CASCADE,
	drive_id TEXT NOT NULL REFERENCES drives(id) ON DELETE CASCADE,
	status TEXT NOT NULL CHECK (status IN ('running','interrupted','failed','complete')),
	options TEXT NOT NULL,
	owner TEXT NOT NULL DEFAULT '',
	resumes INTEGER NOT NULL DEFAULT 0,
	updated_at INTEGER NOT NULL
);
CREATE INDEX idx_scan_runs_drive ON scan_runs(drive_id, status);
INSERT INTO scan_runs(snapshot_id, drive_id, status, options, owner, resumes, updated_at) VALUES(2, 'drv_0a0b0c0d0e0f', 'interrupted', '{}', '', 0, 1764800001);
CREATE TABLE verify_run_orders (
			run_id INTEGER PRIMARY KEY REFERENCES verify_runs(id) ON DELETE CASCADE,
			read_order TEXT NOT NULL CHECK (read_order IN ('tape'))
		);
CREATE TABLE restore_run_orders (
			run_id INTEGER PRIMARY KEY REFERENCES restore_runs(id) ON DELETE CASCADE,
			read_order TEXT NOT NULL CHECK (read_order IN ('tape'))
		);
INSERT INTO verify_runs(id, drive_id, snapshot_id, mount_path, status, last_path, files_ok, bytes_read, started_at, updated_at, completed_at)
VALUES(2, 'drv_0a0b0c0d0e0f', 1, '/mnt/tape', 'complete', 'upstream.txt', 1, 3, 500, 510, 510);
INSERT INTO verify_run_orders(run_id, read_order) VALUES(2, 'tape');
CREATE TABLE fixity_ledger (
			drive_id TEXT NOT NULL REFERENCES drives(id) ON DELETE CASCADE,
			path TEXT NOT NULL,
			hash TEXT NOT NULL,
			size INTEGER NOT NULL,
			modified_at INTEGER NOT NULL,
			first_snapshot_id INTEGER NOT NULL,
			last_snapshot_id INTEGER NOT NULL,
			first_seen_at INTEGER NOT NULL,
			last_seen_at INTEGER NOT NULL,
			PRIMARY KEY (drive_id, path, first_snapshot_id)
		);
CREATE TABLE fixity_folds (
			drive_id TEXT PRIMARY KEY REFERENCES drives(id) ON DELETE CASCADE,
			snapshot_id INTEGER NOT NULL,
			updated_at INTEGER NOT NULL,
			completed_at INTEGER NOT NULL DEFAULT 0
		);
CREATE TABLE fixity_skipped (
			drive_id TEXT NOT NULL REFERENCES drives(id) ON DELETE CASCADE,
			snapshot_id INTEGER NOT NULL,
			PRIMARY KEY (drive_id, snapshot_id)
		);
CREATE TABLE pruned_imports (
			digest TEXT PRIMARY KEY,
			drive_id TEXT NOT NULL REFERENCES drives(id) ON DELETE CASCADE,
			pruned_at INTEGER NOT NULL
		);
INSERT INTO pruned_imports(digest, drive_id, pruned_at) VALUES('sha256:feed', 'drv_0a0b0c0d0e0f', 600);
CREATE TABLE archive_members (
			snapshot_id INTEGER NOT NULL REFERENCES snapshots(id) ON DELETE CASCADE,
			container_path TEXT NOT NULL,
			member_path TEXT NOT NULL,
			size INTEGER NOT NULL,
			modified_at INTEGER NOT NULL DEFAULT 0,
			crc32 INTEGER NOT NULL DEFAULT 0,
			PRIMARY KEY (snapshot_id, container_path, member_path)
		);
CREATE VIRTUAL TABLE archive_members_fts USING fts5(
			member_path,
			content='archive_members',
			content_rowid='rowid',
			tokenize='unicode61 remove_diacritics 2'
		);
CREATE TRIGGER archive_members_ai AFTER INSERT ON archive_members BEGIN
			INSERT INTO archive_members_fts(rowid, member_path) VALUES (new.rowid, new.member_path);
		END;
CREATE TRIGGER archive_members_ad AFTER DELETE ON archive_members BEGIN
			INSERT INTO archive_members_fts(archive_members_fts, rowid, member_path) VALUES ('delete', old.rowid, old.member_path);
		END;
INSERT INTO archive_members(snapshot_id, container_path, member_path, size, modified_at, crc32) VALUES(1, 'upstream.zip', 'inner/notes.txt', 5, 105, 3735928559);
INSERT INTO scan_errors(snapshot_id, path, op, message) VALUES(1, 'broken.zip', 'archive', 'corrupt');
COMMIT;
