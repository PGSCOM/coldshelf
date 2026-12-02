package catalog

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// RestoreCounts are the per-outcome file counters of a restore run.
type RestoreCounts struct {
	FilesRestored   int64 `json:"files_restored"`
	FilesPresent    int64 `json:"files_present"`
	FilesUnverified int64 `json:"files_unverified"`
	FilesConflict   int64 `json:"files_conflict"`
	FilesCorrupt    int64 `json:"files_corrupt_source"`
	FilesMissing    int64 `json:"files_missing"`
	FilesUnreadable int64 `json:"files_unreadable"`
	FilesSkipped    int64 `json:"files_skipped"`
	FilesUnhashed   int64 `json:"files_unhashed"`
	FilesUnwritable int64 `json:"files_unwritable"`
	BytesWritten    int64 `json:"bytes_written"`
}

// Add accumulates other into c.
func (c *RestoreCounts) Add(other RestoreCounts) {
	c.FilesRestored += other.FilesRestored
	c.FilesPresent += other.FilesPresent
	c.FilesUnverified += other.FilesUnverified
	c.FilesConflict += other.FilesConflict
	c.FilesCorrupt += other.FilesCorrupt
	c.FilesMissing += other.FilesMissing
	c.FilesUnreadable += other.FilesUnreadable
	c.FilesSkipped += other.FilesSkipped
	c.FilesUnhashed += other.FilesUnhashed
	c.FilesUnwritable += other.FilesUnwritable
	c.BytesWritten += other.BytesWritten
}

// Problems counts cataloged files that were not restored: conflicts,
// corrupt, missing or unreadable sources, refused unhashed files and names the
// destination cannot hold (unwritable). Skipped
// entries (symbolic links, pipes, sockets, devices) are reported but are not
// problems: restore copies regular files by design.
func (c RestoreCounts) Problems() int64 {
	return c.FilesConflict + c.FilesCorrupt + c.FilesMissing + c.FilesUnreadable + c.FilesUnhashed + c.FilesUnwritable
}

// Files counts every entry the run has dealt with.
func (c RestoreCounts) Files() int64 {
	return c.FilesRestored + c.FilesPresent + c.FilesUnverified + c.FilesSkipped + c.Problems()
}

// RestoreRun is one restore of a drive's snapshot into a destination
// directory. Selection lists the restored path prefixes; empty is everything.
type RestoreRun struct {
	ID            int64    `json:"id"`
	DriveID       string   `json:"drive_id"`
	SnapshotID    int64    `json:"snapshot_id"`
	MountPath     string   `json:"mount_path"`
	DestPath      string   `json:"dest_path"`
	Selection     []string `json:"selection"`
	AllowUnhashed bool     `json:"allow_unhashed"`
	Status        string   `json:"status"`
	LastPath      string   `json:"last_path"`
	// ReadOrder is "path" (BINARY path order) or "tape" (LTFS position);
	// empty means path when starting a run.
	ReadOrder string `json:"read_order"`
	RestoreCounts
	StartedAt   time.Time `json:"started_at"`
	UpdatedAt   time.Time `json:"updated_at"`
	CompletedAt time.Time `json:"completed_at,omitzero"`
	Failure     string    `json:"failure,omitempty"`
}

// RestoreItem is one file that was not restored verified. Copies lists, for
// corrupt, missing and unreadable sources, other places in the catalog that
// hold the same SHA-256 (filled by RestoreItems, never stored).
type RestoreItem struct {
	Path         string `json:"path"`
	Outcome      string `json:"outcome"`
	ExpectedHash string `json:"expected_hash"`
	ActualHash   string `json:"actual_hash,omitempty"`
	Size         int64  `json:"size"`
	Message      string `json:"message,omitempty"`
	Copies       []Copy `json:"copies,omitempty"`
}

// Copy is a file with the same SHA-256 in some drive's latest snapshot.
// Verified means the drive's latest complete verification checked that
// snapshot and found no problem with this path.
type Copy struct {
	DriveID    string    `json:"drive_id"`
	DriveName  string    `json:"drive_name"`
	Path       string    `json:"path"`
	Verified   bool      `json:"verified"`
	VerifiedAt time.Time `json:"verified_at,omitzero"`
}

var errRestoreRunNotFound = errors.New("restore run not found")

// ErrRestoreRunNotRunning reports a save to a run that another process has
// finished or replaced.
var ErrRestoreRunNotRunning = errors.New("restore run is no longer running")

// ErrRestoreBusy reports that another process is restoring from the drive or
// into the destination.
var ErrRestoreBusy = errors.New("another restore is running")

const restoreRunSelect = `SELECT id, drive_id, snapshot_id, mount_path, dest_path, selection, allow_unhashed, status, last_path,
	files_restored, files_present, files_unverified, files_conflict, files_corrupt, files_missing, files_unreadable,
	files_skipped, files_unhashed, files_unwritable, bytes_written, started_at, updated_at, COALESCE(completed_at, 0), failure,
	COALESCE((SELECT read_order FROM restore_run_orders o WHERE o.run_id=restore_runs.id), 'path') FROM restore_runs`

func scanRestoreRun(row rowScanner) (RestoreRun, error) {
	var run RestoreRun
	var selection string
	var started, updated, completed int64
	if err := row.Scan(&run.ID, &run.DriveID, &run.SnapshotID, &run.MountPath, &run.DestPath, &selection, &run.AllowUnhashed,
		&run.Status, &run.LastPath, &run.FilesRestored, &run.FilesPresent, &run.FilesUnverified, &run.FilesConflict,
		&run.FilesCorrupt, &run.FilesMissing, &run.FilesUnreadable, &run.FilesSkipped, &run.FilesUnhashed, &run.FilesUnwritable, &run.BytesWritten,
		&started, &updated, &completed, &run.Failure, &run.ReadOrder); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return RestoreRun{}, errRestoreRunNotFound
		}
		return RestoreRun{}, fmt.Errorf("read restore run: %w", err)
	}
	if err := json.Unmarshal([]byte(selection), &run.Selection); err != nil {
		return RestoreRun{}, fmt.Errorf("read restore run %d selection: %w", run.ID, err)
	}
	if run.Selection == nil {
		run.Selection = []string{}
	}
	run.StartedAt = time.Unix(started, 0).UTC()
	run.UpdatedAt = time.Unix(updated, 0).UTC()
	if completed > 0 {
		run.CompletedAt = time.Unix(completed, 0).UTC()
	}
	return run, nil
}

// StartRestoreRun creates a running restore of run.DriveID's snapshot
// run.SnapshotID into run.DestPath. Like StartVerifyRun it holds a lock in the
// catalog: it refuses with ErrRestoreBusy while another run from the same
// drive, or into the same destination, is running with a recent heartbeat
// (VerifyStaleAfter); running runs without one are marked interrupted first.
func (c *Catalog) StartRestoreRun(ctx context.Context, run RestoreRun) (RestoreRun, error) {
	selection, err := json.Marshal(nonNil(run.Selection))
	if err != nil {
		return RestoreRun{}, err
	}
	var id int64
	err = c.inTx(ctx, "restore start", func(ctx context.Context, tx *sql.Tx) error {
		now := time.Now().Unix()
		if err := checkRestoreFree(ctx, tx, 0, run.DriveID, run.DestPath, now); err != nil {
			return err
		}
		inserted, err := tx.ExecContext(ctx, `INSERT INTO restore_runs
			(drive_id, snapshot_id, mount_path, dest_path, selection, allow_unhashed, status, started_at, updated_at)
			VALUES(?,?,?,?,?,?,'running',?,?)`,
			run.DriveID, run.SnapshotID, run.MountPath, run.DestPath, string(selection), run.AllowUnhashed, now, now)
		if err != nil {
			return fmt.Errorf("create restore: %w", err)
		}
		if id, err = inserted.LastInsertId(); err != nil {
			return err
		}
		return saveReadOrder(ctx, tx, "restore_run_orders", id, run.ReadOrder)
	})
	if err != nil {
		return RestoreRun{}, busyError(err)
	}
	return c.GetRestoreRun(ctx, id)
}

// checkRestoreFree marks abandoned running restores interrupted and refuses
// while another live run (not self) reads the drive or writes the
// destination. It writes first, so it holds the write lock for the check.
func checkRestoreFree(ctx context.Context, tx *sql.Tx, self int64, driveID, dest string, now int64) error {
	oldest, newest := staleBounds(now)
	if _, err := tx.ExecContext(ctx, `UPDATE restore_runs SET status='interrupted', updated_at=?,
		failure=CASE WHEN failure='' THEN ? ELSE failure END
		WHERE status='running' AND id<>? AND (drive_id=? OR dest_path=?) AND `+staleHeartbeat,
		now, abandonedFailure, self, driveID, dest, oldest, newest); err != nil {
		return fmt.Errorf("interrupt abandoned restore: %w", err)
	}
	if err := scanHoldsDrive(ctx, tx, driveID, now, ErrRestoreBusy); err != nil {
		return err
	}
	if id, updated, err := liveRunOn(ctx, tx, "verify_runs", driveID, now); err != nil {
		return fmt.Errorf("check running verification: %w", err)
	} else if id != 0 {
		return liveRunError(ErrRestoreBusy, fmt.Sprintf("verification %d of this drive", id), updated, now)
	}
	var busyID, busyUpdated int64
	var busyDest string
	err := tx.QueryRowContext(ctx, `SELECT id, updated_at, dest_path FROM restore_runs
		WHERE status='running' AND id<>? AND (drive_id=? OR dest_path=?) ORDER BY id DESC LIMIT 1`,
		self, driveID, dest).Scan(&busyID, &busyUpdated, &busyDest)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("check running restore: %w", err)
	}
	return liveRunError(ErrRestoreBusy, fmt.Sprintf("restore run %d (into %s)", busyID, busyDest), busyUpdated, now)
}

// liveRunError explains that a live run (with a heartbeat younger than
// VerifyStaleAfter) holds the drive or destination.
func liveRunError(kind error, what string, busyUpdated, now int64) error {
	age := fmt.Sprintf("last heartbeat %ds ago", now-busyUpdated)
	if busyUpdated > now {
		age = fmt.Sprintf("last heartbeat stamped %ds ahead of this clock", busyUpdated-now)
	}
	wait := VerifyStaleAfter - time.Duration(now-busyUpdated)*time.Second + time.Second
	return fmt.Errorf("%w: %s is running in another process (%s); stop it there, or, if that process is gone, retry in %s",
		kind, what, age, max(wait, time.Second))
}

// liveRunOn returns the newest run of table (verify_runs, restore_runs or scan_runs)
// that is running on the drive with a fresh heartbeat, or 0. Restore and
// verify share the drive: two sequential readers would thrash one spindle.
func liveRunOn(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, table, driveID string, now int64) (id, updated int64, err error) {
	oldest, newest := staleBounds(now)
	idColumn := "id"
	if table == "scan_runs" {
		idColumn = "snapshot_id"
	}
	err = q.QueryRowContext(ctx, `SELECT `+idColumn+`, updated_at FROM `+table+` WHERE drive_id=? AND status='running'
		AND NOT `+staleHeartbeat+` ORDER BY `+idColumn+` DESC LIMIT 1`, driveID, oldest, newest).Scan(&id, &updated)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, 0, nil
	}
	return id, updated, err
}

// ResumableRestoreRun returns the drive's latest restore if it is running or
// interrupted. Only the latest run counts.
func (c *Catalog) ResumableRestoreRun(ctx context.Context, driveID string) (RestoreRun, error) {
	run, err := scanRestoreRun(c.db.QueryRowContext(ctx, restoreRunSelect+` WHERE drive_id=? ORDER BY id DESC LIMIT 1`, driveID))
	if errors.Is(err, errRestoreRunNotFound) {
		return RestoreRun{}, errors.New("nothing to resume: the drive has never been restored from; start a new run")
	}
	if err != nil {
		return RestoreRun{}, err
	}
	if run.Status != "running" && run.Status != "interrupted" {
		return RestoreRun{}, fmt.Errorf("nothing to resume: the latest restore from this drive (run %d) is %s; start a new run without --resume", run.ID, run.Status)
	}
	return run, nil
}

// ResumeRestoreRun marks run id running again if it is the drive's latest run
// and interrupted, or running but abandoned, and records the mount it now
// reads. A live run of the drive or destination: ErrRestoreBusy.
func (c *Catalog) ResumeRestoreRun(ctx context.Context, id int64, mountPath string) error {
	err := c.inTx(ctx, "restore resume", func(ctx context.Context, tx *sql.Tx) error {
		run, err := scanRestoreRun(tx.QueryRowContext(ctx, restoreRunSelect+` WHERE id=?`, id))
		if err != nil {
			return err
		}
		now := time.Now().Unix()
		if err := checkRestoreFree(ctx, tx, id, run.DriveID, run.DestPath, now); err != nil {
			return err
		}
		oldest, newest := staleBounds(now)
		result, err := tx.ExecContext(ctx, `UPDATE restore_runs SET status='running', failure='', mount_path=?, updated_at=?
			WHERE id=? AND (status='interrupted' OR (status='running' AND `+staleHeartbeat+`))
			AND id=(SELECT MAX(id) FROM restore_runs AS newer WHERE newer.drive_id=restore_runs.drive_id)`,
			mountPath, now, id, oldest, newest)
		if err != nil {
			return fmt.Errorf("resume restore: %w", err)
		}
		if changed, err := result.RowsAffected(); err != nil || changed != 1 {
			if run.Status == "running" {
				return fmt.Errorf("%w: restore run %d is running in another process; stop it there, or retry after %s without a heartbeat",
					ErrRestoreBusy, id, VerifyStaleAfter)
			}
			return fmt.Errorf("restore run %d can no longer be resumed", id)
		}
		return nil
	})
	return busyError(err)
}

// HeartbeatRestoreRun records that the owner of a running run is alive while
// it copies one long file; see HeartbeatVerifyRun.
func (c *Catalog) HeartbeatRestoreRun(ctx context.Context, id int64, since time.Time) (time.Time, error) {
	now := time.Now().UTC().Truncate(time.Second)
	result, err := c.db.ExecContext(ctx, `UPDATE restore_runs SET updated_at=? WHERE id=? AND status='running' AND updated_at=?`,
		now.Unix(), id, since.Unix())
	if err != nil {
		return since, fmt.Errorf("restore heartbeat: %w", err)
	}
	if changed, err := result.RowsAffected(); err != nil || changed != 1 {
		return since, fmt.Errorf("%w (run %d)", ErrRestoreRunNotRunning, id)
	}
	return now, nil
}

// SaveRestoreProgress commits one batch in a single short transaction, like
// SaveVerifyProgress: counters, resume point, status, timestamps and items.
// Items are keyed by (run, path) and replaced, so a replayed batch is
// idempotent. Only a running run whose updated_at is still since can be saved.
func (c *Catalog) SaveRestoreProgress(ctx context.Context, since time.Time, run RestoreRun, items []RestoreItem) error {
	return c.inTx(ctx, "restore progress", func(ctx context.Context, tx *sql.Tx) error {
		var completed any
		if !run.CompletedAt.IsZero() {
			completed = run.CompletedAt.Unix()
		}
		updated, err := tx.ExecContext(ctx, `UPDATE restore_runs SET status=?, last_path=?,
			files_restored=?, files_present=?, files_unverified=?, files_conflict=?, files_corrupt=?, files_missing=?,
			files_unreadable=?, files_skipped=?, files_unhashed=?, files_unwritable=?, bytes_written=?, updated_at=?, completed_at=?, failure=?
			WHERE id=? AND status='running' AND updated_at=?`,
			run.Status, run.LastPath, run.FilesRestored, run.FilesPresent, run.FilesUnverified, run.FilesConflict, run.FilesCorrupt,
			run.FilesMissing, run.FilesUnreadable, run.FilesSkipped, run.FilesUnhashed, run.FilesUnwritable, run.BytesWritten, run.UpdatedAt.Unix(),
			completed, run.Failure, run.ID, since.Unix())
		if err != nil {
			return fmt.Errorf("save restore progress: %w", err)
		}
		if changed, err := updated.RowsAffected(); err != nil || changed != 1 {
			return fmt.Errorf("%w (run %d)", ErrRestoreRunNotRunning, run.ID)
		}
		if run.Status != "running" {
			summary := fmt.Sprintf("Restore %d into %s %s: %s", run.ID, run.DestPath, run.Status, run.Failure)
			if run.Status == "complete" {
				summary = fmt.Sprintf("Restore %d into %s complete: %d restored, %d present, %d problems", run.ID, run.DestPath,
					run.FilesRestored+run.FilesUnverified, run.FilesPresent, run.Problems())
			}
			if err := insertDriveEvent(ctx, tx, run.DriveID, EventRestored, summary, map[string]any{
				"run_id": run.ID, "snapshot_id": run.SnapshotID, "dest": run.DestPath, "status": run.Status,
				"restored": run.FilesRestored, "unverified": run.FilesUnverified, "present": run.FilesPresent,
				"problems": run.Problems(), "failure": run.Failure,
			}); err != nil {
				return err
			}
		}
		if len(items) == 0 {
			return nil
		}
		insert, err := tx.PrepareContext(ctx, `INSERT OR REPLACE INTO restore_items
			(run_id, path, outcome, expected_hash, actual_hash, size, message) VALUES(?,?,?,?,?,?,?)`)
		if err != nil {
			return fmt.Errorf("prepare restore items: %w", err)
		}
		defer insert.Close()
		for _, item := range items {
			if _, err := insert.ExecContext(ctx, run.ID, item.Path, item.Outcome, item.ExpectedHash, item.ActualHash, item.Size, item.Message); err != nil {
				return fmt.Errorf("store restore item %q: %w", item.Path, err)
			}
		}
		return nil
	})
}

// IsRestoreDest reports whether path is the destination of an earlier
// restore of the drive.
func (c *Catalog) IsRestoreDest(ctx context.Context, driveID, path string) (bool, error) {
	var found bool
	err := c.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM restore_runs WHERE drive_id=? AND dest_path=?)`, driveID, path).Scan(&found)
	return found, err
}

func (c *Catalog) GetRestoreRun(ctx context.Context, id int64) (RestoreRun, error) {
	return scanRestoreRun(c.db.QueryRowContext(ctx, restoreRunSelect+` WHERE id=?`, id))
}

// ListRestoreRuns returns a drive's restore runs, newest first.
func (c *Catalog) ListRestoreRuns(ctx context.Context, driveID string, limit int) ([]RestoreRun, error) {
	if limit <= 0 || limit > 500 {
		limit = 50
	}
	rows, err := c.db.QueryContext(ctx, restoreRunSelect+` WHERE drive_id=? ORDER BY id DESC LIMIT ?`, driveID, limit)
	if err != nil {
		return nil, fmt.Errorf("list restores: %w", err)
	}
	defer rows.Close()
	out := make([]RestoreRun, 0)
	for rows.Next() {
		run, err := scanRestoreRun(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, run)
	}
	return out, rows.Err()
}

// RestoreItems lists up to limit items of a run in path order, with the total
// stored. Corrupt, missing and unreadable items carry up to five other copies
// of their content, verified copies first.
func (c *Catalog) RestoreItems(ctx context.Context, runID int64, limit int) ([]RestoreItem, int64, error) {
	if limit <= 0 || limit > 10000 {
		limit = 10000
	}
	run, err := c.GetRestoreRun(ctx, runID)
	if err != nil {
		return nil, 0, err
	}
	rows, err := c.db.QueryContext(ctx, `SELECT path, outcome, expected_hash, actual_hash, size, message, COUNT(*) OVER ()
		FROM restore_items WHERE run_id=? ORDER BY path LIMIT ?`, runID, limit)
	if err != nil {
		return nil, 0, fmt.Errorf("list restore items: %w", err)
	}
	out := make([]RestoreItem, 0)
	var total int64
	for rows.Next() {
		var item RestoreItem
		if err := rows.Scan(&item.Path, &item.Outcome, &item.ExpectedHash, &item.ActualHash, &item.Size, &item.Message, &total); err != nil {
			rows.Close()
			return nil, 0, fmt.Errorf("read restore item: %w", err)
		}
		out = append(out, item)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, 0, err
	}
	for index, item := range out {
		switch item.Outcome {
		case "corrupt_source", "missing", "unreadable":
			if out[index].Copies, err = c.Copies(ctx, item.ExpectedHash, run.DriveID, item.Path, 5); err != nil {
				return nil, 0, err
			}
		}
	}
	return out, total, nil
}

// Copies lists up to limit files with this SHA-256 in any drive's latest
// snapshot, except the given drive and path, verified copies first. Only
// sha256: values are ever compared (quick fingerprints are not proof).
func (c *Catalog) Copies(ctx context.Context, hash, exceptDrive, exceptPath string, limit int) ([]Copy, error) {
	if !strings.HasPrefix(hash, "sha256:") {
		return nil, nil
	}
	rows, err := c.db.QueryContext(ctx, `WITH lastv AS (
			SELECT v.drive_id, v.id, v.snapshot_id, v.completed_at FROM verify_runs v
			WHERE v.status='complete' AND v.id=(SELECT MAX(id) FROM verify_runs v2 WHERE v2.drive_id=v.drive_id AND v2.status='complete'))
		SELECT d.id, d.name, e.path,
			lastv.id IS NOT NULL AND lastv.snapshot_id=e.snapshot_id
				AND NOT EXISTS(SELECT 1 FROM verify_results r WHERE r.run_id=lastv.id AND r.path=e.path) AS verified,
			COALESCE(lastv.completed_at, 0)
		FROM entries e JOIN drives d ON d.latest_snapshot_id=e.snapshot_id
		LEFT JOIN lastv ON lastv.drive_id=d.id
		WHERE e.hash=? AND e.kind='file' AND NOT (d.id=? AND e.path=?)
		ORDER BY verified DESC, d.name, e.path LIMIT ?`, hash, exceptDrive, exceptPath, limit)
	if err != nil {
		return nil, fmt.Errorf("find copies: %w", err)
	}
	defer rows.Close()
	var out []Copy
	for rows.Next() {
		var item Copy
		var verifiedAt int64
		if err := rows.Scan(&item.DriveID, &item.DriveName, &item.Path, &item.Verified, &verifiedAt); err != nil {
			return nil, fmt.Errorf("read copy: %w", err)
		}
		if item.Verified {
			item.VerifiedAt = time.Unix(verifiedAt, 0).UTC()
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

// RestoreEntries pages a snapshot's files and symbolic links in BINARY path
// order after the given path, the order restore resumes on.
func (c *Catalog) RestoreEntries(ctx context.Context, snapshotID int64, afterPath string, limit int) ([]Entry, error) {
	rows, err := c.db.QueryContext(ctx, `SELECT id, snapshot_id, path, parent_path, name, extension,
		kind, size, modified_at, hash, hidden FROM entries
		WHERE snapshot_id=? AND kind IN ('file','symlink') AND path > ? ORDER BY path LIMIT ?`, snapshotID, afterPath, limit)
	if err != nil {
		return nil, fmt.Errorf("read snapshot files: %w", err)
	}
	defer rows.Close()
	out := make([]Entry, 0, limit)
	for rows.Next() {
		entry, err := scanEntry(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, entry)
	}
	return out, rows.Err()
}

// MissingPaths returns the paths that have no entry (of any kind) in the
// snapshot.
func (c *Catalog) MissingPaths(ctx context.Context, snapshotID int64, paths []string) ([]string, error) {
	var missing []string
	for _, path := range paths {
		var found bool
		if err := c.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM entries WHERE snapshot_id=? AND path=?)`,
			snapshotID, path).Scan(&found); err != nil {
			return nil, fmt.Errorf("look up %q: %w", path, err)
		}
		if !found {
			missing = append(missing, path)
		}
	}
	return missing, nil
}

// RestoreTotals counts the files and symbolic links a restore of the given
// prefixes (none = everything) would deal with, and their catalog bytes.
// Prefixes must not overlap (see restore.normalize).
func (c *Catalog) RestoreTotals(ctx context.Context, snapshotID int64, prefixes []string) (files, bytes int64, err error) {
	const count = `SELECT COUNT(*), COALESCE(SUM(size), 0) FROM entries WHERE snapshot_id=? AND kind IN ('file','symlink')`
	if len(prefixes) == 0 {
		err = c.db.QueryRowContext(ctx, count, snapshotID).Scan(&files, &bytes)
		return files, bytes, err
	}
	for _, prefix := range prefixes {
		var n, size int64
		// "p/" up to "p0" ('0' follows '/') is exactly the subtree of p in BINARY order.
		if err := c.db.QueryRowContext(ctx, count+` AND (path=? OR (path>? AND path<?))`,
			snapshotID, prefix, prefix+"/", prefix+"0").Scan(&n, &size); err != nil {
			return 0, 0, fmt.Errorf("count restore files: %w", err)
		}
		files, bytes = files+n, bytes+size
	}
	return files, bytes, nil
}

func nonNil(values []string) []string {
	if values == nil {
		return []string{}
	}
	return values
}

// saveReadOrder records a run's read order; path order (or "") needs no row.
func saveReadOrder(ctx context.Context, tx *sql.Tx, table string, runID int64, order string) error {
	if order == "" || order == "path" {
		return nil
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO `+table+`(run_id, read_order) VALUES(?, ?)`, runID, order); err != nil {
		return fmt.Errorf("record read order: %w", err)
	}
	return nil
}
