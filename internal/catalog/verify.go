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
	bytes_read, started_at, updated_at, COALESCE(completed_at, 0), failure FROM verify_runs`

func scanVerifyRun(row rowScanner) (VerifyRun, error) {
	var run VerifyRun
	var started, updated, completed int64
	if err := row.Scan(&run.ID, &run.DriveID, &run.SnapshotID, &run.MountPath, &run.Status, &run.LastPath,
		&run.FilesOK, &run.FilesCorrupt, &run.FilesModified, &run.FilesMissing, &run.FilesUnreadable,
		&run.FilesUnhashed, &run.BytesRead, &started, &updated, &completed, &run.Failure); err != nil {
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

// StartVerifyRun creates a running verification. Older runs of the drive
// still marked running are marked interrupted first: only one run per drive
// is ever "the" running one.
func (c *Catalog) StartVerifyRun(ctx context.Context, driveID string, snapshotID int64, mountPath string) (VerifyRun, error) {
	var id int64
	err := c.inTx(ctx, "verification start", func(ctx context.Context, tx *sql.Tx) error {
		now := time.Now().Unix()
		if _, err := tx.ExecContext(ctx, `UPDATE verify_runs SET status='interrupted', updated_at=?
			WHERE drive_id=? AND status='running'`, now, driveID); err != nil {
			return fmt.Errorf("interrupt older verification: %w", err)
		}
		inserted, err := tx.ExecContext(ctx, `INSERT INTO verify_runs
			(drive_id, snapshot_id, mount_path, status, started_at, updated_at) VALUES(?,?,?,'running',?,?)`,
			driveID, snapshotID, mountPath, now, now)
		if err != nil {
			return fmt.Errorf("create verification: %w", err)
		}
		id, err = inserted.LastInsertId()
		return err
	})
	if err != nil {
		return VerifyRun{}, err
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

// ResumeVerifyRun marks the drive's latest run running again if it is running
// or interrupted, clears its stop reason and records the mount it now reads.
func (c *Catalog) ResumeVerifyRun(ctx context.Context, id int64, mountPath string) error {
	result, err := c.db.ExecContext(ctx, `UPDATE verify_runs SET status='running', failure='', mount_path=?, updated_at=?
		WHERE id=? AND status IN ('running','interrupted')
		AND id=(SELECT MAX(id) FROM verify_runs AS newer WHERE newer.drive_id=verify_runs.drive_id)`,
		mountPath, time.Now().Unix(), id)
	if err != nil {
		return fmt.Errorf("resume verification: %w", err)
	}
	if changed, err := result.RowsAffected(); err != nil || changed != 1 {
		return fmt.Errorf("verification run %d can no longer be resumed", id)
	}
	return nil
}

// SaveVerifyProgress commits one batch in a single short transaction: the
// run's counters, resume point, status and timestamps, plus its non-OK
// results. Results are keyed by (run, path) and replaced, so a batch replayed
// after a resume is idempotent. Only a run that is still running can be saved.
func (c *Catalog) SaveVerifyProgress(ctx context.Context, run VerifyRun, results []VerifyResult) error {
	return c.inTx(ctx, "verification progress", func(ctx context.Context, tx *sql.Tx) error {
		var completed any
		if !run.CompletedAt.IsZero() {
			completed = run.CompletedAt.Unix()
		}
		updated, err := tx.ExecContext(ctx, `UPDATE verify_runs SET status=?, last_path=?,
			files_ok=?, files_corrupt=?, files_modified=?, files_missing=?, files_unreadable=?, files_unhashed=?,
			bytes_read=?, updated_at=?, completed_at=?, failure=? WHERE id=? AND status='running'`,
			run.Status, run.LastPath, run.FilesOK, run.FilesCorrupt, run.FilesModified, run.FilesMissing,
			run.FilesUnreadable, run.FilesUnhashed, run.BytesRead, run.UpdatedAt.Unix(), completed, run.Failure, run.ID)
		if err != nil {
			return fmt.Errorf("save verification progress: %w", err)
		}
		if changed, err := updated.RowsAffected(); err != nil || changed != 1 {
			return fmt.Errorf("%w (run %d)", ErrVerifyRunNotRunning, run.ID)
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
