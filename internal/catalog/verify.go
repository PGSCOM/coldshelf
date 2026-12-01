package catalog

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// VerifyCounts are the per-outcome file counters of a verification run.
type VerifyCounts struct {
	FilesOK         int64 `json:"files_ok"`
	FilesCorrupt    int64 `json:"files_corrupt"`
	FilesModified   int64 `json:"files_modified"`
	FilesMissing    int64 `json:"files_missing"`
	FilesUnreadable int64 `json:"files_unreadable"`
	FilesUnhashed   int64 `json:"files_unhashed"`
	BytesRead       int64 `json:"bytes_read"`
}

// Add accumulates other into c.
func (c *VerifyCounts) Add(other VerifyCounts) {
	c.FilesOK += other.FilesOK
	c.FilesCorrupt += other.FilesCorrupt
	c.FilesModified += other.FilesModified
	c.FilesMissing += other.FilesMissing
	c.FilesUnreadable += other.FilesUnreadable
	c.FilesUnhashed += other.FilesUnhashed
	c.BytesRead += other.BytesRead
}

// Problems counts files that are corrupt, modified, missing or unreadable.
func (c VerifyCounts) Problems() int64 {
	return c.FilesCorrupt + c.FilesModified + c.FilesMissing + c.FilesUnreadable
}

// VerifyRun is one verification of a drive against a reference snapshot.
type VerifyRun struct {
	ID         int64  `json:"id"`
	DriveID    string `json:"drive_id"`
	SnapshotID int64  `json:"snapshot_id"`
	MountPath  string `json:"mount_path"`
	Status     string `json:"status"`
	LastPath   string `json:"last_path"`
	// ReadOrder is "path" (BINARY path order) or "tape" (LTFS position).
	ReadOrder string `json:"read_order"`
	VerifyCounts
	StartedAt   time.Time `json:"started_at"`
	UpdatedAt   time.Time `json:"updated_at"`
	CompletedAt time.Time `json:"completed_at,omitzero"`
	Failure     string    `json:"failure,omitempty"`
}

// VerifyResult is one file that did not verify OK. Actual values are nil
// when the file could not be inspected.
type VerifyResult struct {
	Path          string `json:"path"`
	Outcome       string `json:"outcome"`
	ExpectedHash  string `json:"expected_hash"`
	ActualHash    string `json:"actual_hash,omitempty"`
	ExpectedSize  int64  `json:"expected_size"`
	ActualSize    *int64 `json:"actual_size,omitempty"`
	ExpectedMtime int64  `json:"expected_mtime"`
	ActualMtime   *int64 `json:"actual_mtime,omitempty"`
	Message       string `json:"message,omitempty"`
}

var errVerifyRunNotFound = errors.New("verification run not found")

// ErrVerifyRunNotRunning reports a save to a run that another process has
// finished or replaced.
var ErrVerifyRunNotRunning = errors.New("verification run is no longer running")

const verifyRunSelect = `SELECT id, drive_id, snapshot_id, mount_path, status, last_path,
	files_ok, files_corrupt, files_modified, files_missing, files_unreadable, files_unhashed,
	bytes_read, started_at, updated_at, COALESCE(completed_at, 0), failure,
	COALESCE((SELECT read_order FROM verify_run_orders o WHERE o.run_id=verify_runs.id), 'path') FROM verify_runs`

func scanVerifyRun(row rowScanner) (VerifyRun, error) {
	var run VerifyRun
	var started, updated, completed int64
	if err := row.Scan(&run.ID, &run.DriveID, &run.SnapshotID, &run.MountPath, &run.Status, &run.LastPath,
		&run.FilesOK, &run.FilesCorrupt, &run.FilesModified, &run.FilesMissing, &run.FilesUnreadable,
		&run.FilesUnhashed, &run.BytesRead, &started, &updated, &completed, &run.Failure, &run.ReadOrder); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return VerifyRun{}, errVerifyRunNotFound
		}
		return VerifyRun{}, fmt.Errorf("read verification run: %w", err)
	}
	run.StartedAt = time.Unix(started, 0).UTC()
	run.UpdatedAt = time.Unix(updated, 0).UTC()
	if completed > 0 {
		run.CompletedAt = time.Unix(completed, 0).UTC()
	}
	return run, nil
}

// VerifyStaleAfter is how long a running verification may go without a
// heartbeat (a progress save or HeartbeatVerifyRun) before another process
// may treat it as abandoned. A live verify writes at least every 30 seconds.
const VerifyStaleAfter = 5 * time.Minute

const abandonedFailure = "abandoned: no heartbeat for 5 minutes (the verify process stopped or hung)"

// ErrVerifyBusy reports that another process is verifying the drive.
var ErrVerifyBusy = errors.New("the drive is already being verified")

// ErrCatalogBusy reports that another writer (usually a scan, which holds
// the write lock until it finishes) kept the catalog locked.
var ErrCatalogBusy = errors.New("the catalog is locked by another writer, such as a running scan; retry when it finishes")

// staleHeartbeat is the SQL condition for an abandoned running run: its
// heartbeat is older than VerifyStaleAfter, or further in the future than
// that (written while the clock was ahead, then corrected; every process
// shares this machine's clock, so a live owner cannot be that far ahead).
const staleHeartbeat = `(updated_at<? OR updated_at>?)`

func staleBounds(now int64) (int64, int64) {
	window := int64(VerifyStaleAfter / time.Second)
	return now - window, now + window
}

// busyError marks a locked catalog so callers can tell it from a refusal.
func busyError(err error) error {
	if isBusy(err) {
		return fmt.Errorf("%w: %w", ErrCatalogBusy, err)
	}
	return err
}

// StartVerifyRun creates a running verification. It refuses with
// ErrVerifyBusy while another run of the drive is running with a recent
// heartbeat; running runs without one are abandoned and marked interrupted
// first, so only one run per drive is ever "the" running one.
func (c *Catalog) StartVerifyRun(ctx context.Context, driveID string, snapshotID int64, mountPath string) (VerifyRun, error) {
	return c.StartVerifyRunInOrder(ctx, driveID, snapshotID, mountPath, "path")
}

// StartVerifyRunInOrder is StartVerifyRun with a read order: "path" or
// "tape". The order is stored with the run, so a resume reads in it too.
func (c *Catalog) StartVerifyRunInOrder(ctx context.Context, driveID string, snapshotID int64, mountPath, readOrder string) (VerifyRun, error) {
	var id int64
	err := c.inTx(ctx, "verification start", func(ctx context.Context, tx *sql.Tx) error {
		now := time.Now().Unix()
		oldest, newest := staleBounds(now)
		// Writing first takes the write lock, so the check below cannot race
		// with another process starting a run. Each abandoned run gets its
		// "interrupted" event, like a run that stopped by itself.
		if _, err := tx.ExecContext(ctx, `INSERT INTO drive_events(drive_id, kind, at, detail)
			SELECT drive_id, 'verified', ?, json_object('summary', 'Verification '||id||' interrupted: '||
				CASE WHEN failure='' THEN ? ELSE failure END, 'run_id', id, 'snapshot_id', snapshot_id, 'status', 'interrupted',
				'files_ok', files_ok, 'problems', files_corrupt+files_modified+files_missing+files_unreadable,
				'unhashed', files_unhashed, 'failure', CASE WHEN failure='' THEN ? ELSE failure END)
			FROM verify_runs WHERE drive_id=? AND status='running' AND `+staleHeartbeat+` ORDER BY id`,
			now, abandonedFailure, abandonedFailure, driveID, oldest, newest); err != nil {
			return fmt.Errorf("record abandoned verification: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE verify_runs SET status='interrupted', updated_at=?,
			failure=CASE WHEN failure='' THEN ? ELSE failure END
			WHERE drive_id=? AND status='running' AND `+staleHeartbeat, now, abandonedFailure, driveID, oldest, newest); err != nil {
			return fmt.Errorf("interrupt abandoned verification: %w", err)
		}
		var busyID, busyUpdated int64
		err := tx.QueryRowContext(ctx, `SELECT id, updated_at FROM verify_runs WHERE drive_id=? AND status='running'
			ORDER BY id DESC LIMIT 1`, driveID).Scan(&busyID, &busyUpdated)
		if err == nil {
			return verifyBusyError(busyID, busyUpdated, now)
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("check running verification: %w", err)
		}
		if err := restoreHoldsDrive(ctx, tx, driveID, now); err != nil {
			return err
		}
		if err := scanHoldsDrive(ctx, tx, driveID, now, ErrVerifyBusy); err != nil {
			return err
		}
		inserted, err := tx.ExecContext(ctx, `INSERT INTO verify_runs
			(drive_id, snapshot_id, mount_path, status, started_at, updated_at) VALUES(?,?,?,'running',?,?)`,
			driveID, snapshotID, mountPath, now, now)
		if err != nil {
			return fmt.Errorf("create verification: %w", err)
		}
		if id, err = inserted.LastInsertId(); err != nil {
			return err
		}
		return saveReadOrder(ctx, tx, "verify_run_orders", id, readOrder)
	})
	if err != nil {
		return VerifyRun{}, busyError(err)
	}
	return c.GetVerifyRun(ctx, id)
}

// ResumableVerifyRun returns the drive's latest run if it is running or
// interrupted. Only the latest run counts: once a newer run has read the
// drive, resuming an older one would report against a stale state.
func (c *Catalog) ResumableVerifyRun(ctx context.Context, driveID string) (VerifyRun, error) {
	run, err := scanVerifyRun(c.db.QueryRowContext(ctx, verifyRunSelect+` WHERE drive_id=? ORDER BY id DESC LIMIT 1`, driveID))
	if errors.Is(err, errVerifyRunNotFound) {
		return VerifyRun{}, errors.New("nothing to resume: the drive has never been verified; start a new run")
	}
	if err != nil {
		return VerifyRun{}, err
	}
	if run.Status != "running" && run.Status != "interrupted" {
		return VerifyRun{}, fmt.Errorf("nothing to resume: the latest verification (run %d) is %s; start a new run without --resume", run.ID, run.Status)
	}
	return run, nil
}

// HasFullHashes reports whether a snapshot has at least one file with a full
// SHA-256, the only kind of hash verification can check.
func (c *Catalog) HasFullHashes(ctx context.Context, snapshotID int64) (bool, error) {
	var found bool
	err := c.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM entries
		WHERE snapshot_id=? AND kind='file' AND hash LIKE 'sha256:%')`, snapshotID).Scan(&found)
	if err != nil {
		return false, fmt.Errorf("inspect reference hashes: %w", err)
	}
	return found, nil
}

// ResumeVerifyRun marks the drive's latest run running again if it is
// interrupted, or running but abandoned (no heartbeat for VerifyStaleAfter),
// clears its stop reason and records the mount it now reads. A running run
// with a recent heartbeat belongs to a live process: ErrVerifyBusy.
func (c *Catalog) ResumeVerifyRun(ctx context.Context, id int64, mountPath string) error {
	run, err := c.GetVerifyRun(ctx, id)
	if err != nil {
		return err
	}
	return c.inTx(ctx, "verification resume", func(ctx context.Context, tx *sql.Tx) error {
		now := time.Now().Unix()
		oldest, newest := staleBounds(now)
		// Writing first takes the write lock, so the drive checks below
		// cannot race with a scan or restore claiming the drive; the
		// heartbeat touch is overwritten by the real update.
		if _, err := tx.ExecContext(ctx, `UPDATE verify_runs SET updated_at=updated_at WHERE id=?`, id); err != nil {
			return busyError(fmt.Errorf("resume verification: %w", err))
		}
		if err := restoreHoldsDrive(ctx, tx, run.DriveID, now); err != nil {
			return err
		}
		if err := scanHoldsDrive(ctx, tx, run.DriveID, now, ErrVerifyBusy); err != nil {
			return err
		}
		result, err := tx.ExecContext(ctx, `UPDATE verify_runs SET status='running', failure='', mount_path=?, updated_at=?
			WHERE id=? AND (status='interrupted' OR (status='running' AND `+staleHeartbeat+`))
			AND id=(SELECT MAX(id) FROM verify_runs AS newer WHERE newer.drive_id=verify_runs.drive_id)`,
			mountPath, now, id, oldest, newest)
		if err != nil {
			return busyError(fmt.Errorf("resume verification: %w", err))
		}
		if changed, err := result.RowsAffected(); err != nil || changed != 1 {
			if run, err := c.GetVerifyRun(ctx, id); err == nil && run.Status == "running" {
				return verifyBusyError(id, run.UpdatedAt.Unix(), now)
			}
			return fmt.Errorf("verification run %d can no longer be resumed", id)
		}
		return nil
	})
}

// restoreHoldsDrive refuses (ErrVerifyBusy) while a live restore reads the
// drive.
func restoreHoldsDrive(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, driveID string, now int64) error {
	id, updated, err := liveRunOn(ctx, q, "restore_runs", driveID, now)
	if err != nil {
		return fmt.Errorf("check running restore: %w", err)
	}
	if id != 0 {
		return liveRunError(ErrVerifyBusy, fmt.Sprintf("restore run %d from this drive", id), updated, now)
	}
	return nil
}

func verifyBusyError(id, updated, now int64) error {
	age := fmt.Sprintf("last heartbeat %ds ago", now-updated)
	if updated > now {
		age = fmt.Sprintf("last heartbeat stamped %ds ahead of this clock", updated-now)
	}
	// Only heartbeats within VerifyStaleAfter of now count, so the run is free
	// once the clock passes updated + VerifyStaleAfter.
	wait := VerifyStaleAfter - time.Duration(now-updated)*time.Second + time.Second
	return fmt.Errorf("%w: run %d is running in another process (%s); stop it there, or, if that process is gone, retry in %s",
		ErrVerifyBusy, id, age, max(wait, time.Second))
}

// HeartbeatVerifyRun records that the process owning a running run is alive
// while it reads one long file. since is the run's updated_at as this process
// last wrote it; if anything else wrote the run since (another process took
// over an abandoned run, or finished it), it returns ErrVerifyRunNotRunning.
func (c *Catalog) HeartbeatVerifyRun(ctx context.Context, id int64, since time.Time) (time.Time, error) {
	now := time.Now().UTC().Truncate(time.Second)
	result, err := c.db.ExecContext(ctx, `UPDATE verify_runs SET updated_at=? WHERE id=? AND status='running' AND updated_at=?`,
		now.Unix(), id, since.Unix())
	if err != nil {
		return since, fmt.Errorf("verification heartbeat: %w", err)
	}
	if changed, err := result.RowsAffected(); err != nil || changed != 1 {
		return since, fmt.Errorf("%w (run %d)", ErrVerifyRunNotRunning, id)
	}
	return now, nil
}

// VerifyTotals counts a reference snapshot's files and the bytes of those
// with a full SHA-256, which is what a complete verification reads.
func (c *Catalog) VerifyTotals(ctx context.Context, snapshotID int64) (files, hashedBytes int64, err error) {
	err = c.db.QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(SUM(CASE WHEN hash LIKE 'sha256:%' THEN size END), 0)
		FROM entries WHERE snapshot_id=? AND kind='file'`, snapshotID).Scan(&files, &hashedBytes)
	if err != nil {
		return 0, 0, fmt.Errorf("count reference files: %w", err)
	}
	return files, hashedBytes, nil
}

// SaveVerifyProgress commits one batch in a single short transaction: the
// run's counters, resume point, status and timestamps, plus its non-OK
// results. Results are keyed by (run, path) and replaced, so a batch replayed
// after a resume is idempotent. Only a run that is still running, and whose
// updated_at is still since (the value this process last wrote), can be
// saved; otherwise another process owns it now (ErrVerifyRunNotRunning).
func (c *Catalog) SaveVerifyProgress(ctx context.Context, since time.Time, run VerifyRun, results []VerifyResult) error {
	return c.inTx(ctx, "verification progress", func(ctx context.Context, tx *sql.Tx) error {
		var completed any
		if !run.CompletedAt.IsZero() {
			completed = run.CompletedAt.Unix()
		}
		updated, err := tx.ExecContext(ctx, `UPDATE verify_runs SET status=?, last_path=?,
			files_ok=?, files_corrupt=?, files_modified=?, files_missing=?, files_unreadable=?, files_unhashed=?,
			bytes_read=?, updated_at=?, completed_at=?, failure=? WHERE id=? AND status='running' AND updated_at=?`,
			run.Status, run.LastPath, run.FilesOK, run.FilesCorrupt, run.FilesModified, run.FilesMissing,
			run.FilesUnreadable, run.FilesUnhashed, run.BytesRead, run.UpdatedAt.Unix(), completed, run.Failure, run.ID, since.Unix())
		if err != nil {
			return fmt.Errorf("save verification progress: %w", err)
		}
		if changed, err := updated.RowsAffected(); err != nil || changed != 1 {
			return fmt.Errorf("%w (run %d)", ErrVerifyRunNotRunning, run.ID)
		}
		if run.Status != "running" {
			if err := insertDriveEvent(ctx, tx, run.DriveID, EventVerified, verifyEventSummary(run), map[string]any{
				"run_id": run.ID, "snapshot_id": run.SnapshotID, "status": run.Status, "files_ok": run.FilesOK,
				"problems": run.Problems(), "unhashed": run.FilesUnhashed, "failure": run.Failure,
			}); err != nil {
				return err
			}
		}
		if len(results) == 0 {
			return nil
		}
		insert, err := tx.PrepareContext(ctx, `INSERT OR REPLACE INTO verify_results
			(run_id, path, outcome, expected_hash, actual_hash, expected_size, actual_size, expected_mtime, actual_mtime, message)
			VALUES(?,?,?,?,?,?,?,?,?,?)`)
		if err != nil {
			return fmt.Errorf("prepare verification results: %w", err)
		}
		defer insert.Close()
		for _, item := range results {
			if _, err := insert.ExecContext(ctx, run.ID, item.Path, item.Outcome, item.ExpectedHash, item.ActualHash,
				item.ExpectedSize, item.ActualSize, item.ExpectedMtime, item.ActualMtime, item.Message); err != nil {
				return fmt.Errorf("store verification result for %q: %w", item.Path, err)
			}
		}
		return nil
	})
}

func verifyEventSummary(run VerifyRun) string {
	if run.Status == "complete" {
		return fmt.Sprintf("Verification %d complete: %d OK, %d problems, %d unhashed", run.ID, run.FilesOK, run.Problems(), run.FilesUnhashed)
	}
	return fmt.Sprintf("Verification %d %s: %s", run.ID, run.Status, run.Failure)
}

// VerifyFiles pages the reference snapshot's files in BINARY path order after
// the given path. Verification never relies on filesystem walk order, so a
// resume continues exactly after the last committed path.
func (c *Catalog) VerifyFiles(ctx context.Context, snapshotID int64, afterPath string, limit int) ([]Entry, error) {
	rows, err := c.db.QueryContext(ctx, `SELECT id, snapshot_id, path, parent_path, name, extension,
		kind, size, modified_at, hash, hidden FROM entries
		WHERE snapshot_id=? AND kind='file' AND path > ? ORDER BY path LIMIT ?`, snapshotID, afterPath, limit)
	if err != nil {
		return nil, fmt.Errorf("read reference files: %w", err)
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

func (c *Catalog) GetVerifyRun(ctx context.Context, id int64) (VerifyRun, error) {
	return scanVerifyRun(c.db.QueryRowContext(ctx, verifyRunSelect+` WHERE id=?`, id))
}

// ListVerifyRuns returns a drive's verification runs, newest first.
func (c *Catalog) ListVerifyRuns(ctx context.Context, driveID string, limit int) ([]VerifyRun, error) {
	if limit <= 0 || limit > 500 {
		limit = 50
	}
	rows, err := c.db.QueryContext(ctx, verifyRunSelect+` WHERE drive_id=? ORDER BY id DESC LIMIT ?`, driveID, limit)
	if err != nil {
		return nil, fmt.Errorf("list verifications: %w", err)
	}
	defer rows.Close()
	out := make([]VerifyRun, 0)
	for rows.Next() {
		run, err := scanVerifyRun(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, run)
	}
	return out, rows.Err()
}

// VerifyResults lists up to limit non-OK results of a run in path order, with
// the total number stored.
func (c *Catalog) VerifyResults(ctx context.Context, runID int64, limit int) ([]VerifyResult, int64, error) {
	if limit <= 0 || limit > 10000 {
		limit = 10000
	}
	rows, err := c.db.QueryContext(ctx, `SELECT path, outcome, expected_hash, actual_hash, expected_size,
		actual_size, expected_mtime, actual_mtime, message, COUNT(*) OVER ()
		FROM verify_results WHERE run_id=? ORDER BY path LIMIT ?`, runID, limit)
	if err != nil {
		return nil, 0, fmt.Errorf("list verification results: %w", err)
	}
	defer rows.Close()
	out := make([]VerifyResult, 0)
	var total int64
	for rows.Next() {
		var item VerifyResult
		var actualSize, actualMtime sql.NullInt64
		if err := rows.Scan(&item.Path, &item.Outcome, &item.ExpectedHash, &item.ActualHash, &item.ExpectedSize,
			&actualSize, &item.ExpectedMtime, &actualMtime, &item.Message, &total); err != nil {
			return nil, 0, fmt.Errorf("read verification result: %w", err)
		}
		item.ActualSize = nullIntPointer(actualSize)
		item.ActualMtime = nullIntPointer(actualMtime)
		out = append(out, item)
	}
	return out, total, rows.Err()
}
