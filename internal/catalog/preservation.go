package catalog

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// Fork-owned schema. Upstream tables and metadata.schema_version are never
// altered here; fork objects are additive and versioned under their own
// metadata key, so an upstream binary still opens the catalog.
//
// import-catalog copies only upstream tables: fork tables of the SOURCE
// catalog (scan errors, verification history, drive identities) are not copied,
// because imported snapshots are renumbered and their evidence belongs to the
// catalog that observed it. The same holds for SMART reports and drive events.
const (
	preservationVersionKey    = "preservation_schema_version"
	preservationSchemaVersion = 11
)

// scanErrorsDDL is the current scan_errors table. Version 10 added op
// 'archive' (an archive that could not be listed); older catalogs get the
// table rebuilt by migratePreservationTx because SQLite cannot alter a CHECK.
const scanErrorsDDL = `CREATE TABLE IF NOT EXISTS scan_errors (
			snapshot_id INTEGER NOT NULL REFERENCES snapshots(id) ON DELETE CASCADE,
			path TEXT NOT NULL,
			op TEXT NOT NULL CHECK (op IN ('walk','stat','hash','archive')),
			message TEXT NOT NULL,
			PRIMARY KEY (snapshot_id, path, op)
		)`

var preservationSchemaStatements = []string{
	// Version 1: per-path read errors of a scan. path is catalog-relative with
	// '/' separators; '' is the scan root itself.
	scanErrorsDDL,
	// Version 2: verification runs against a reference snapshot. last_path is
	// the resume point in BINARY path order; only non-OK results get a row.
	`CREATE TABLE IF NOT EXISTS verify_runs (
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
		)`,
	`CREATE INDEX IF NOT EXISTS idx_verify_runs_drive ON verify_runs(drive_id, id DESC)`,
	`CREATE TABLE IF NOT EXISTS verify_results (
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
		)`,
	// Version 3: physical identities seen on each drive's mount, and per-drive
	// policies (used by due/redundancy). (kind, value) is deliberately not
	// unique: cloned disks share UUIDs, and that is shown as a conflict.
	`CREATE TABLE IF NOT EXISTS device_identities (
			drive_id TEXT NOT NULL REFERENCES drives(id) ON DELETE CASCADE,
			kind TEXT NOT NULL CHECK (kind IN ('fs_uuid','part_uuid','disk_serial','wwn','volume_serial','fs_label')),
			value TEXT NOT NULL,
			first_seen INTEGER NOT NULL,
			last_seen INTEGER NOT NULL,
			PRIMARY KEY (drive_id, kind, value)
		)`,
	`CREATE INDEX IF NOT EXISTS idx_device_identities_value ON device_identities(kind, value)`,
	`CREATE TABLE IF NOT EXISTS drive_policies (
			drive_id TEXT PRIMARY KEY REFERENCES drives(id) ON DELETE CASCADE,
			site TEXT NOT NULL DEFAULT 'onsite' CHECK (site IN ('onsite','offsite','remote')),
			media_type TEXT NOT NULL DEFAULT 'hdd' CHECK (media_type IN ('hdd','ssd','lto','optical','nas','cloud','other')),
			verify_every_days INTEGER,
			purchased_on TEXT,
			retired_at INTEGER
		)`,
	// Version 4: a drive's history of events (scans, verifications, SMART
	// reads, ...) and its SMART reports. detail is a JSON object whose
	// "summary" is a one-line human description. raw_json keeps smartctl's
	// whole output; NULL columns mean "not reported".
	`CREATE TABLE IF NOT EXISTS drive_events (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			drive_id TEXT NOT NULL REFERENCES drives(id) ON DELETE CASCADE,
			kind TEXT NOT NULL CHECK (kind IN ('connected','scanned','verified','smart','restored','retired','note')),
			at INTEGER NOT NULL,
			detail TEXT NOT NULL DEFAULT '{}'
		)`,
	`CREATE INDEX IF NOT EXISTS idx_drive_events_drive ON drive_events(drive_id, id DESC)`,
	`CREATE TABLE IF NOT EXISTS smart_reports (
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
		)`,
	`CREATE INDEX IF NOT EXISTS idx_smart_reports_drive ON smart_reports(drive_id, id DESC)`,
	// Version 5: restores of a drive's snapshot into a destination directory.
	// selection is the JSON list of restored path prefixes ([] = everything);
	// last_path is the resume point in BINARY path order. Only items that were
	// not restored verified get a row (problems and unverified copies).
	`CREATE TABLE IF NOT EXISTS restore_runs (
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
		)`,
	`CREATE INDEX IF NOT EXISTS idx_restore_runs_drive ON restore_runs(drive_id, id DESC)`,
	`CREATE TABLE IF NOT EXISTS restore_items (
			run_id INTEGER NOT NULL REFERENCES restore_runs(id) ON DELETE CASCADE,
			path TEXT NOT NULL,
			outcome TEXT NOT NULL CHECK (outcome IN ('unverified','conflict','corrupt_source','missing','unreadable','skipped','unhashed','unwritable')),
			expected_hash TEXT NOT NULL,
			actual_hash TEXT NOT NULL DEFAULT '',
			size INTEGER NOT NULL,
			message TEXT NOT NULL DEFAULT '',
			PRIMARY KEY (run_id, path)
		)`,
	// Version 6: projects, independent of drives, and the folders on drives
	// that hold them. A root path is catalog-relative with '/' separators;
	// '' is the whole drive. Deleting a project or a drive drops its roots.
	`CREATE TABLE IF NOT EXISTS projects (
			id TEXT PRIMARY KEY,
			name TEXT NOT NULL COLLATE NOCASE UNIQUE,
			description TEXT NOT NULL DEFAULT '',
			tags TEXT NOT NULL DEFAULT '[]',
			started_on TEXT,
			ended_on TEXT,
			min_copies INTEGER NOT NULL DEFAULT 2 CHECK (min_copies >= 1),
			created_at INTEGER NOT NULL,
			updated_at INTEGER NOT NULL
		)`,
	`CREATE TABLE IF NOT EXISTS project_roots (
			project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
			drive_id TEXT NOT NULL REFERENCES drives(id) ON DELETE CASCADE,
			path TEXT NOT NULL,
			role TEXT NOT NULL DEFAULT 'master' CHECK (role IN ('master','copy','export','reference')),
			PRIMARY KEY (project_id, drive_id, path)
		)`,
	// Version 7: the run state of a batched, resumable scan (one row per
	// snapshot written by this fork). options is the canonical JSON of what a
	// resume must repeat (root, hash mode, excludes); owner is a random token
	// of the process writing it and updated_at its heartbeat. The snapshot row
	// keeps status 'scanning' until the scan completes or fails, so upstream
	// readers never see a partial snapshot as complete. See docs/SCANNING.md.
	`CREATE TABLE IF NOT EXISTS scan_runs (
			snapshot_id INTEGER PRIMARY KEY REFERENCES snapshots(id) ON DELETE CASCADE,
			drive_id TEXT NOT NULL REFERENCES drives(id) ON DELETE CASCADE,
			status TEXT NOT NULL CHECK (status IN ('running','interrupted','failed','complete')),
			options TEXT NOT NULL,
			owner TEXT NOT NULL DEFAULT '',
			resumes INTEGER NOT NULL DEFAULT 0,
			updated_at INTEGER NOT NULL
		)`,
	`CREATE INDEX IF NOT EXISTS idx_scan_runs_drive ON scan_runs(drive_id, status)`,
	// Version 8: the read order of verify and restore runs that do not read
	// in BINARY path order. Only such runs get a row; 'tape' reads files by
	// their LTFS (partition, start block, path) and resumes after last_path's
	// position in that order. See docs/TAPE.md.
	`CREATE TABLE IF NOT EXISTS verify_run_orders (
			run_id INTEGER PRIMARY KEY REFERENCES verify_runs(id) ON DELETE CASCADE,
			read_order TEXT NOT NULL CHECK (read_order IN ('tape'))
		)`,
	`CREATE TABLE IF NOT EXISTS restore_run_orders (
			run_id INTEGER PRIMARY KEY REFERENCES restore_runs(id) ON DELETE CASCADE,
			read_order TEXT NOT NULL CHECK (read_order IN ('tape'))
		)`,
	// Version 9: the fixity ledger. One row per run of identical content
	// (hash, size, mtime) at a path across consecutive folded snapshots of a
	// drive, so history survives pruning. Snapshot ids here are deliberately
	// not foreign keys: they outlive the snapshots prune deletes, and
	// *_seen_at keep those snapshots' completion times. fixity_folds holds the
	// last snapshot folded per drive. See docs/LEDGER.md.
	`CREATE TABLE IF NOT EXISTS fixity_ledger (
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
		)`,
	`CREATE TABLE IF NOT EXISTS fixity_folds (
			drive_id TEXT PRIMARY KEY REFERENCES drives(id) ON DELETE CASCADE,
			snapshot_id INTEGER NOT NULL,
			updated_at INTEGER NOT NULL,
			completed_at INTEGER NOT NULL DEFAULT 0
		)`,
	// Snapshots the fold left out because they completed before the newest
	// folded one (an older catalog imported late); prune keeps them.
	`CREATE TABLE IF NOT EXISTS fixity_skipped (
			drive_id TEXT NOT NULL REFERENCES drives(id) ON DELETE CASCADE,
			snapshot_id INTEGER NOT NULL,
			PRIMARY KEY (drive_id, snapshot_id)
		)`,
	// Import digests of imported snapshots prune deleted: import-catalog
	// skips them so a re-sync does not bring a pruned snapshot back.
	`CREATE TABLE IF NOT EXISTS pruned_imports (
			digest TEXT PRIMARY KEY,
			drive_id TEXT NOT NULL REFERENCES drives(id) ON DELETE CASCADE,
			pruned_at INTEGER NOT NULL
		)`,
	// Version 10: members of archives (.zip, .tar, .tar.gz) indexed by
	// scan --index-archives. member_path is verbatim data, never a filesystem
	// path. Rows belong to their snapshot (ON DELETE CASCADE; prune also
	// deletes them in batches first). archive_members_fts is an external-
	// content FTS5 index over member_path, kept by triggers like entries_fts.
	// See docs/ARCHIVES.md.
	`CREATE TABLE IF NOT EXISTS archive_members (
			snapshot_id INTEGER NOT NULL REFERENCES snapshots(id) ON DELETE CASCADE,
			container_path TEXT NOT NULL,
			member_path TEXT NOT NULL,
			size INTEGER NOT NULL,
			modified_at INTEGER NOT NULL DEFAULT 0,
			crc32 INTEGER NOT NULL DEFAULT 0,
			PRIMARY KEY (snapshot_id, container_path, member_path)
		)`,
	`CREATE VIRTUAL TABLE IF NOT EXISTS archive_members_fts USING fts5(
			member_path,
			content='archive_members',
			content_rowid='rowid',
			tokenize='unicode61 remove_diacritics 2'
		)`,
	`CREATE TRIGGER IF NOT EXISTS archive_members_ai AFTER INSERT ON archive_members BEGIN
			INSERT INTO archive_members_fts(rowid, member_path) VALUES (new.rowid, new.member_path);
		END`,
	`CREATE TRIGGER IF NOT EXISTS archive_members_ad AFTER DELETE ON archive_members BEGIN
			INSERT INTO archive_members_fts(archive_members_fts, rowid, member_path) VALUES ('delete', old.rowid, old.member_path);
		END`,
	// Version 11: the size of each drive's volume, read from the filesystem
	// at the end of its latest successful scan or verification (statfs; never
	// from the drive's files). Absent means unknown, never "empty".
	`CREATE TABLE IF NOT EXISTS drive_capacity (
			drive_id TEXT PRIMARY KEY REFERENCES drives(id) ON DELETE CASCADE,
			total_bytes INTEGER NOT NULL CHECK (total_bytes > 0),
			free_bytes INTEGER NOT NULL CHECK (free_bytes >= 0 AND free_bytes <= total_bytes),
			observed_at INTEGER NOT NULL
		)`,
}

// migratePreservationTx creates the fork tables after the upstream migration.
// Like migrateSchemaTx it writes only when needed: CREATE ... IF NOT EXISTS on
// existing objects takes no write lock, and the version is upserted only when
// it differs, so opening a current catalog never waits on a running scan.
func migratePreservationTx(ctx context.Context, tx *sql.Tx) error {
	recorded, err := readPreservationVersion(func(query string, args ...any) *sql.Row {
		return tx.QueryRowContext(ctx, query, args...)
	})
	if err != nil {
		return err
	}
	var tableSQL string
	err = tx.QueryRowContext(ctx, `SELECT sql FROM sqlite_master WHERE type='table' AND name='scan_errors'`).Scan(&tableSQL)
	rebuild := err == nil && !strings.Contains(tableSQL, "'archive'")
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("read scan_errors definition: %w", err)
	}
	if rebuild {
		if _, err := tx.ExecContext(ctx, `ALTER TABLE scan_errors RENAME TO scan_errors_old`); err != nil {
			return fmt.Errorf("migrate scan_errors: %w", err)
		}
	}
	for _, statement := range preservationSchemaStatements {
		if _, err := tx.ExecContext(ctx, statement); err != nil {
			return fmt.Errorf("migrate preservation schema: %w", err)
		}
	}
	if rebuild {
		for _, statement := range []string{
			`INSERT INTO scan_errors SELECT snapshot_id, path, op, message FROM scan_errors_old`,
			`DROP TABLE scan_errors_old`,
		} {
			if _, err := tx.ExecContext(ctx, statement); err != nil {
				return fmt.Errorf("migrate scan_errors: %w", err)
			}
		}
	}
	if recorded == preservationSchemaVersion {
		return nil
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO metadata(key, value) VALUES(?, ?)
		 ON CONFLICT(key) DO UPDATE SET value=excluded.value`,
		preservationVersionKey, strconv.Itoa(preservationSchemaVersion)); err != nil {
		return fmt.Errorf("record preservation schema version: %w", err)
	}
	return nil
}

// migrateSchemasTx runs the upstream migration and then the fork's. It is the
// single entry point used by Open and by import's write transaction.
func migrateSchemasTx(ctx context.Context, tx *sql.Tx) error {
	if err := migrateSchemaTx(ctx, tx); err != nil {
		return err
	}
	return migratePreservationTx(ctx, tx)
}

// readPreservationVersion returns 0 when the key is absent and rejects a
// version newer than this binary understands.
func readPreservationVersion(queryRow func(string, ...any) *sql.Row) (int, error) {
	var recorded string
	err := queryRow(`SELECT value FROM metadata WHERE key=?`, preservationVersionKey).Scan(&recorded)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("read preservation schema version: %w", err)
	}
	version, err := strconv.Atoi(recorded)
	if err != nil || version < 1 {
		return 0, fmt.Errorf("invalid preservation schema version %q", recorded)
	}
	if version > preservationSchemaVersion {
		return 0, fmt.Errorf("catalog preservation schema version %d is newer than supported version %d", version, preservationSchemaVersion)
	}
	return version, nil
}

// MaxStoredScanErrors caps the read errors stored per snapshot. The snapshot's
// error_count still counts every error.
const MaxStoredScanErrors = 10000

// ScanError is one failed read during a scan.
type ScanError struct {
	Path    string `json:"path"`
	Op      string `json:"op"`
	Message string `json:"message"`
}

// SnapshotErrors is the stored error report of one snapshot. Stored can be
// lower than ErrorCount when the cap was reached or the snapshot predates
// per-path error tracking.
type SnapshotErrors struct {
	SnapshotID int64       `json:"snapshot_id"`
	DriveID    string      `json:"drive_id"`
	Status     string      `json:"status"`
	Failure    string      `json:"failure,omitempty"`
	ErrorCount int64       `json:"error_count"`
	Stored     int64       `json:"stored"`
	Errors     []ScanError `json:"errors"`
}

func insertScanErrors(ctx context.Context, tx *sql.Tx, snapshotID int64, items []ScanError) error {
	if len(items) == 0 {
		return nil
	}
	statement, err := tx.PrepareContext(ctx, `INSERT OR IGNORE INTO scan_errors(snapshot_id, path, op, message) VALUES(?,?,?,?)`)
	if err != nil {
		return fmt.Errorf("prepare scan errors: %w", err)
	}
	defer statement.Close()
	for _, item := range items {
		if _, err := statement.ExecContext(ctx, snapshotID, item.Path, item.Op, item.Message); err != nil {
			return fmt.Errorf("store scan error for %q: %w", item.Path, err)
		}
	}
	return nil
}

// SnapshotErrors lists up to limit stored read errors of a snapshot in path
// order, with the total stored and the snapshot's error_count.
func (c *Catalog) SnapshotErrors(ctx context.Context, snapshotID int64, limit int) (SnapshotErrors, error) {
	snapshot, err := c.GetSnapshot(ctx, snapshotID)
	if err != nil {
		return SnapshotErrors{}, err
	}
	if limit <= 0 || limit > MaxStoredScanErrors {
		limit = MaxStoredScanErrors
	}
	out := SnapshotErrors{
		SnapshotID: snapshot.ID, DriveID: snapshot.DriveID, Status: snapshot.Status,
		Failure: snapshot.Failure, ErrorCount: snapshot.ErrorCount, Errors: []ScanError{},
	}
	rows, err := c.db.QueryContext(ctx, `SELECT path, op, message, COUNT(*) OVER ()
		FROM scan_errors WHERE snapshot_id=? ORDER BY path, op LIMIT ?`, snapshotID, limit)
	if err != nil {
		return SnapshotErrors{}, fmt.Errorf("list scan errors: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var item ScanError
		if err := rows.Scan(&item.Path, &item.Op, &item.Message, &out.Stored); err != nil {
			return SnapshotErrors{}, fmt.Errorf("read scan error: %w", err)
		}
		out.Errors = append(out.Errors, item)
	}
	return out, rows.Err()
}
