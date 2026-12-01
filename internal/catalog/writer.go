package catalog

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sync"
	"time"
)

type SnapshotWriter struct {
	catalog        *Catalog
	ctx            context.Context
	tx             *sql.Tx
	insert         *sql.Stmt
	snapshotID     int64
	driveID        string
	sourcePath     string
	hashMode       string
	fileCount      int64
	directoryCount int64
	totalBytes     int64
	errorCount     int64
	scanErrors     []ScanError
	closed         bool
	mu             sync.Mutex
}

func (c *Catalog) StartSnapshot(ctx context.Context, driveID, sourcePath, hashMode string) (*SnapshotWriter, error) {
	if _, err := c.GetDrive(ctx, driveID); err != nil {
		return nil, err
	}
	result, err := c.db.ExecContext(ctx, `INSERT INTO snapshots
		(drive_id, source_path, status, hash_mode, started_at) VALUES(?,?, 'scanning', ?, ?)`,
		driveID, sourcePath, hashMode, time.Now().Unix())
	if err != nil {
		return nil, fmt.Errorf("start snapshot: %w", err)
	}
	id, err := result.LastInsertId()
	if err != nil {
		return nil, fmt.Errorf("read snapshot id: %w", err)
	}
	tx, err := c.db.BeginTx(ctx, nil)
	if err != nil {
		c.markSnapshotFailed(context.Background(), id, err)
		return nil, fmt.Errorf("begin snapshot write: %w", err)
	}
	statement, err := tx.PrepareContext(ctx, `INSERT INTO entries
		(snapshot_id, path, parent_path, name, extension, kind, size, modified_at, hash, hidden)
		VALUES(?,?,?,?,?,?,?,?,?,?)`)
	if err != nil {
		tx.Rollback()
		c.markSnapshotFailed(context.Background(), id, err)
		return nil, fmt.Errorf("prepare snapshot writer: %w", err)
	}
	return &SnapshotWriter{
		catalog: c, ctx: ctx, tx: tx, insert: statement, snapshotID: id,
		driveID: driveID, sourcePath: sourcePath, hashMode: hashMode,
	}, nil
}

func (w *SnapshotWriter) ID() int64 { return w.snapshotID }

func (w *SnapshotWriter) Add(entry Entry) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return errors.New("snapshot writer is closed")
	}
	modified := int64(0)
	if !entry.ModifiedAt.IsZero() {
		modified = entry.ModifiedAt.Unix()
	}
	hidden := 0
	if entry.Hidden {
		hidden = 1
	}
	if _, err := w.insert.ExecContext(w.ctx, w.snapshotID, entry.Path, entry.ParentPath,
		entry.Name, entry.Extension, entry.Kind, entry.Size, modified, entry.Hash, hidden); err != nil {
		return fmt.Errorf("store %q: %w", entry.Path, err)
	}
	if entry.Kind == "file" {
		w.fileCount++
		w.totalBytes += entry.Size
	} else if entry.Kind == "directory" {
		w.directoryCount++
	}
	return nil
}

// AddError counts a per-path read error and keeps it for scan_errors. path is
// catalog-relative with '/' separators, empty for the scan root itself; op is
// "walk", "stat" or "hash".
func (w *SnapshotWriter) AddError(path, op string, err error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.errorCount++
	// ponytail: only the first MaxStoredScanErrors errors are kept in memory and
	// stored; error_count still counts all. A dying drive can fail millions of
	// reads, and the first errors already point at the damaged area. Spill to
	// batched inserts if every path is ever needed.
	if w.closed || len(w.scanErrors) >= MaxStoredScanErrors {
		return
	}
	switch op {
	case "walk", "stat", "hash":
	default:
		return // scan_errors accepts only these operations; it stays counted.
	}
	message := "unknown error"
	if err != nil {
		message = err.Error()
	}
	w.scanErrors = append(w.scanErrors, ScanError{Path: path, Op: op, Message: message})
}

func (w *SnapshotWriter) Complete() (Snapshot, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return Snapshot{}, errors.New("snapshot writer is closed")
	}
	w.closed = true
	if err := w.insert.Close(); err != nil {
		w.abortLocked(err)
		return Snapshot{}, fmt.Errorf("close snapshot writer: %w", err)
	}
	if err := insertScanErrors(w.ctx, w.tx, w.snapshotID, w.scanErrors); err != nil {
		w.abortLocked(err)
		return Snapshot{}, err
	}
	now := time.Now().Unix()
	if _, err := w.tx.ExecContext(w.ctx, `UPDATE snapshots SET status='complete', file_count=?,
		directory_count=?, total_bytes=?, error_count=?, completed_at=? WHERE id=?`,
		w.fileCount, w.directoryCount, w.totalBytes, w.errorCount, now, w.snapshotID); err != nil {
		w.abortLocked(err)
		return Snapshot{}, fmt.Errorf("finalize snapshot: %w", err)
	}
	if _, err := w.tx.ExecContext(w.ctx, `UPDATE drives SET latest_snapshot_id=?, source_path=?, updated_at=? WHERE id=?`,
		w.snapshotID, w.sourcePath, now, w.driveID); err != nil {
		w.abortLocked(err)
		return Snapshot{}, fmt.Errorf("update drive snapshot: %w", err)
	}
	if err := insertDriveEvent(w.ctx, w.tx, w.driveID, EventScanned,
		fmt.Sprintf("Snapshot %d complete: %d files, %d read errors", w.snapshotID, w.fileCount, w.errorCount),
		map[string]any{"snapshot_id": w.snapshotID, "status": "complete", "hash_mode": w.hashMode,
			"files": w.fileCount, "bytes": w.totalBytes, "errors": w.errorCount}); err != nil {
		w.abortLocked(err)
		return Snapshot{}, err
	}
	if err := w.tx.Commit(); err != nil {
		w.abortLocked(err)
		return Snapshot{}, fmt.Errorf("commit snapshot: %w", err)
	}
	return w.catalog.GetSnapshot(context.Background(), w.snapshotID)
}

func (w *SnapshotWriter) Fail(cause error) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return nil
	}
	w.closed = true
	_ = w.insert.Close()
	return w.abortLocked(cause)
}

// abortLocked rolls the snapshot back, marks it failed, and only then stores
// its read errors in a short separate transaction: inside the snapshot
// transaction they would vanish with the rollback, and the errors of a failed
// scan (an unplugged drive) are the ones the user most needs. Storing them is
// best effort and never masks the original failure, like the "scanned" event
// that records the failure in the drive's history. The caller holds w.mu.
func (w *SnapshotWriter) abortLocked(cause error) error {
	_ = w.tx.Rollback()
	err := w.catalog.markSnapshotFailed(context.Background(), w.snapshotID, cause)
	failure := "scan failed"
	if cause != nil {
		failure = cause.Error()
	}
	_ = w.catalog.RecordDriveEvent(context.Background(), w.driveID, EventScanned,
		fmt.Sprintf("Snapshot %d failed: %s", w.snapshotID, failure),
		map[string]any{"snapshot_id": w.snapshotID, "status": "failed", "failure": failure, "errors": w.errorCount})
	if w.errorCount > 0 {
		_ = w.catalog.inTx(context.Background(), "scan error record", func(ctx context.Context, tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, `UPDATE snapshots SET error_count=? WHERE id=?`, w.errorCount, w.snapshotID); err != nil {
				return err
			}
			return insertScanErrors(ctx, tx, w.snapshotID, w.scanErrors)
		})
	}
	return err
}

func (c *Catalog) markSnapshotFailed(ctx context.Context, id int64, cause error) error {
	message := "scan failed"
	if cause != nil {
		message = cause.Error()
	}
	_, err := c.db.ExecContext(ctx, `UPDATE snapshots SET status='failed', completed_at=?, failure=? WHERE id=?`,
		time.Now().Unix(), message, id)
	return err
}
