package catalog

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"
)

// ScanOptions are the options of a batched scan. HashMode, Exclude and the
// root are recorded with the scan, and a resume must repeat them exactly.
// BatchRows and BatchEvery bound each commit (zero means 2000 entries or 2
// seconds, whichever comes first).
type ScanOptions struct {
	HashMode string
	Exclude  []string
	// IndexArchives is recorded so a resume repeats --index-archives: the
	// containers already stored carry their members.
	IndexArchives bool
	BatchRows     int
	BatchEvery    time.Duration
}

// ScanResumableFor is how long an interrupted scan stays resumable after its
// last activity. Opening the catalog later marks it failed.
const ScanResumableFor = 30 * 24 * time.Hour

// ScanHeartbeatEvery is how often a running scan refreshes its heartbeat
// while it reads, even inside one long file. Another process treats a run
// without a heartbeat for VerifyStaleAfter as abandoned (interrupted).
const ScanHeartbeatEvery = 30 * time.Second

// ErrScanBusy reports that another live scan, verification or restore holds
// the drive.
var ErrScanBusy = errors.New("the drive is busy")

// SnapshotWriter stores one scan. Entries are buffered and committed in short
// bounded transactions, so other writers are never blocked for the whole
// scan; the snapshot keeps status 'scanning' (invisible to every reader) until
// Complete. Interrupt leaves it resumable; Fail ends it for good.
type SnapshotWriter struct {
	catalog        *Catalog
	ctx            context.Context
	snapshotID     int64
	driveID        string
	sourcePath     string
	hashMode       string
	owner          string
	resumed        bool
	superseded     []int64
	batchRows      int
	batchEvery     time.Duration
	pending        []Entry
	pendingErrors  []ScanError
	pendingMembers []ArchiveMember
	lastFlush      time.Time
	fileCount      int64
	directoryCount int64
	totalBytes     int64
	errorCount     int64
	storedErrors   int64
	closed         bool
	stopBeat       chan struct{}
	beatDone       chan struct{}
	mu             sync.Mutex
}

// StartSnapshot starts a scan without excludes; see StartScan.
func (c *Catalog) StartSnapshot(ctx context.Context, driveID, sourcePath, hashMode string) (*SnapshotWriter, error) {
	return c.StartScan(ctx, driveID, sourcePath, ScanOptions{HashMode: hashMode})
}

// StartScan creates a new 'scanning' snapshot of the drive and takes the
// drive's scan lock. It refuses (ErrScanBusy) while a live scan, verification
// or restore holds the drive. An interrupted scan of the drive is superseded:
// it is marked failed and its partial entries are dropped.
func (c *Catalog) StartScan(ctx context.Context, driveID, sourcePath string, options ScanOptions) (*SnapshotWriter, error) {
	if _, err := c.GetDrive(ctx, driveID); err != nil {
		return nil, err
	}
	w, err := c.newWriter(ctx, driveID, sourcePath, options)
	if err != nil {
		return nil, err
	}
	encoded := scanOptionsJSON(sourcePath, options)
	err = c.inTx(ctx, "scan start", func(ctx context.Context, tx *sql.Tx) error {
		now := time.Now().Unix()
		if err := claimDriveForScan(ctx, tx, driveID, now); err != nil {
			return err
		}
		result, err := tx.ExecContext(ctx, `INSERT INTO snapshots
			(drive_id, source_path, status, hash_mode, started_at) VALUES(?,?, 'scanning', ?, ?)`,
			driveID, sourcePath, w.hashMode, now)
		if err != nil {
			return fmt.Errorf("start snapshot: %w", err)
		}
		if w.snapshotID, err = result.LastInsertId(); err != nil {
			return fmt.Errorf("read snapshot id: %w", err)
		}
		rows, err := tx.QueryContext(ctx, `SELECT r.snapshot_id FROM scan_runs r JOIN snapshots s ON s.id=r.snapshot_id
			WHERE r.drive_id=? AND r.status='interrupted' AND s.status='scanning' ORDER BY r.snapshot_id`, driveID)
		if err != nil {
			return fmt.Errorf("find interrupted scans: %w", err)
		}
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return err
			}
			w.superseded = append(w.superseded, id)
		}
		rows.Close()
		for _, id := range w.superseded {
			if _, err := tx.ExecContext(ctx, `UPDATE snapshots SET status='failed', completed_at=?, failure=? WHERE id=?`,
				now, fmt.Sprintf("interrupted scan superseded by snapshot %d", w.snapshotID), id); err != nil {
				return fmt.Errorf("supersede snapshot %d: %w", id, err)
			}
			if _, err := tx.ExecContext(ctx, `UPDATE scan_runs SET status='failed', updated_at=? WHERE snapshot_id=?`, now, id); err != nil {
				return fmt.Errorf("supersede scan %d: %w", id, err)
			}
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO scan_runs(snapshot_id, drive_id, status, options, owner, updated_at)
			VALUES(?,?,'running',?,?,?)`, w.snapshotID, driveID, encoded, w.owner, now); err != nil {
			return fmt.Errorf("start scan run: %w", err)
		}
		return nil
	})
	if err != nil {
		return nil, busyError(err)
	}
	// Best effort: leftovers are dropped again by the next scan of the drive.
	_ = c.dropFailedPartials(context.Background(), driveID)
	w.startHeartbeat()
	return w, nil
}

// ResumeScan continues the drive's latest scan if it is interrupted (or
// running but abandoned: no heartbeat for VerifyStaleAfter). The root, hash
// mode and excludes must be the ones the scan started with. Already stored
// paths are reported by Has, so the caller re-walks the drive and skips them.
func (c *Catalog) ResumeScan(ctx context.Context, driveID, sourcePath string, options ScanOptions) (*SnapshotWriter, error) {
	drive, err := c.GetDrive(ctx, driveID)
	if err != nil {
		return nil, err
	}
	w, err := c.newWriter(ctx, driveID, sourcePath, options)
	if err != nil {
		return nil, err
	}
	w.resumed = true
	encoded := scanOptionsJSON(sourcePath, options)
	err = c.inTx(ctx, "scan resume", func(ctx context.Context, tx *sql.Tx) error {
		now := time.Now().Unix()
		if err := claimDriveForScan(ctx, tx, driveID, now); err != nil {
			return err
		}
		var status string
		var runStatus, recorded sql.NullString
		var updated sql.NullInt64
		err := tx.QueryRowContext(ctx, `SELECT s.id, s.status, s.file_count, s.directory_count, s.total_bytes, s.error_count,
			r.status, r.options, r.updated_at
			FROM snapshots s LEFT JOIN scan_runs r ON r.snapshot_id=s.id
			WHERE s.drive_id=? ORDER BY s.id DESC LIMIT 1`, driveID).Scan(&w.snapshotID, &status,
			&w.fileCount, &w.directoryCount, &w.totalBytes, &w.errorCount, &runStatus, &recorded, &updated)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("nothing to resume: drive %s has never been scanned", drive.Name)
		}
		if err != nil {
			return fmt.Errorf("find interrupted scan: %w", err)
		}
		if status != "scanning" || runStatus.String != "interrupted" {
			return fmt.Errorf("nothing to resume: the latest scan of drive %s (snapshot %d) is %s; start a new scan without --resume",
				drive.Name, w.snapshotID, status)
		}
		if updated.Int64 < now-int64(ScanResumableFor/time.Second) {
			return fmt.Errorf("nothing to resume: snapshot %d was interrupted more than %d days ago; start a new scan",
				w.snapshotID, int(ScanResumableFor.Hours()/24))
		}
		if recorded.String != encoded {
			return fmt.Errorf("snapshot %d was started with different options (%s); resume it with the same path, --hash and --exclude, or start a new scan without --resume",
				w.snapshotID, describeScanOptions(recorded.String))
		}
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM scan_errors WHERE snapshot_id=?`, w.snapshotID).Scan(&w.storedErrors); err != nil {
			return fmt.Errorf("count stored scan errors: %w", err)
		}
		_, err = tx.ExecContext(ctx, `UPDATE scan_runs SET status='running', owner=?, resumes=resumes+1, updated_at=? WHERE snapshot_id=?`,
			w.owner, now, w.snapshotID)
		return err
	})
	if err != nil {
		return nil, busyError(err)
	}
	w.startHeartbeat()
	return w, nil
}

func (c *Catalog) newWriter(ctx context.Context, driveID, sourcePath string, options ScanOptions) (*SnapshotWriter, error) {
	token := make([]byte, 8)
	if _, err := rand.Read(token); err != nil {
		return nil, fmt.Errorf("generate scan owner: %w", err)
	}
	w := &SnapshotWriter{catalog: c, ctx: ctx, driveID: driveID, sourcePath: sourcePath, hashMode: options.HashMode,
		owner: hex.EncodeToString(token), batchRows: options.BatchRows, batchEvery: options.BatchEvery, lastFlush: time.Now()}
	if w.hashMode == "" {
		w.hashMode = "none"
	}
	if w.batchRows <= 0 {
		w.batchRows = 2000
	}
	if w.batchEvery <= 0 {
		w.batchEvery = 2 * time.Second
	}
	return w, nil
}

// scanOptionsJSON is the canonical form of what a resume must repeat.
// Excludes are trimmed, sorted and deduplicated: their order does not change
// what is scanned.
func scanOptionsJSON(sourcePath string, options ScanOptions) string {
	excludes := []string{}
	for _, pattern := range options.Exclude {
		if pattern = strings.TrimSpace(pattern); pattern != "" {
			excludes = append(excludes, pattern)
		}
	}
	slices.Sort(excludes)
	hashMode := options.HashMode
	if hashMode == "" {
		hashMode = "none"
	}
	encoded, _ := json.Marshal(struct {
		Root     string   `json:"root"`
		HashMode string   `json:"hash_mode"`
		Exclude  []string `json:"exclude"`
		Archives bool     `json:"index_archives,omitempty"`
	}{sourcePath, hashMode, slices.Compact(excludes), options.IndexArchives})
	return string(encoded)
}

func describeScanOptions(encoded string) string {
	var options struct {
		Root     string   `json:"root"`
		HashMode string   `json:"hash_mode"`
		Exclude  []string `json:"exclude"`
		Archives bool     `json:"index_archives"`
	}
	if json.Unmarshal([]byte(encoded), &options) != nil {
		return "unknown"
	}
	out := fmt.Sprintf("path %s, --hash %s", options.Root, options.HashMode)
	for _, pattern := range options.Exclude {
		out += " --exclude " + pattern
	}
	if options.Archives {
		out += " --index-archives"
	}
	return out
}

// claimDriveForScan marks the drive's abandoned running scans interrupted
// (resumable), then refuses while a live scan, verification or restore holds
// the drive: two sequential readers would thrash one spindle. It writes
// first, so it holds the write lock for the check.
func claimDriveForScan(ctx context.Context, tx *sql.Tx, driveID string, now int64) error {
	oldest, newest := staleBounds(now)
	if _, err := tx.ExecContext(ctx, `UPDATE scan_runs SET status='interrupted'
		WHERE drive_id=? AND status='running' AND `+staleHeartbeat, driveID, oldest, newest); err != nil {
		return fmt.Errorf("interrupt abandoned scan: %w", err)
	}
	for _, other := range []struct{ table, what string }{
		{"scan_runs", "scan of snapshot %d"},
		{"verify_runs", "verification %d of this drive"},
		{"restore_runs", "restore run %d from this drive"},
	} {
		id, updated, err := liveRunOn(ctx, tx, other.table, driveID, now)
		if err != nil {
			return fmt.Errorf("check running %s: %w", other.table, err)
		}
		if id != 0 {
			return liveRunError(ErrScanBusy, fmt.Sprintf(other.what, id), updated, now)
		}
	}
	return nil
}

// scanHoldsDrive refuses with kind while a live scan reads the drive.
func scanHoldsDrive(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, driveID string, now int64, kind error) error {
	id, updated, err := liveRunOn(ctx, q, "scan_runs", driveID, now)
	if err != nil {
		return fmt.Errorf("check running scan: %w", err)
	}
	if id != 0 {
		return liveRunError(kind, fmt.Sprintf("scan of snapshot %d of this drive", id), updated, now)
	}
	return nil
}

func (w *SnapshotWriter) ID() int64 { return w.snapshotID }

// Resumed reports whether this writer continues an interrupted scan.
func (w *SnapshotWriter) Resumed() bool { return w.resumed }

// Superseded lists the interrupted scans of the drive that StartScan marked
// failed because this new scan replaced them.
func (w *SnapshotWriter) Superseded() []int64 { return w.superseded }

// Has reports whether a resumed scan already stored path, so the walk can
// skip it. A new scan has nothing stored yet.
func (w *SnapshotWriter) Has(path string) (bool, error) {
	if !w.resumed {
		return false, nil
	}
	var found bool
	err := w.catalog.db.QueryRowContext(w.ctx, `SELECT EXISTS(SELECT 1 FROM entries WHERE snapshot_id=? AND path=?)`,
		w.snapshotID, path).Scan(&found)
	if err != nil {
		return false, fmt.Errorf("look up %q in snapshot %d: %w", path, w.snapshotID, err)
	}
	return found, nil
}

func (w *SnapshotWriter) Add(entry Entry) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return errors.New("snapshot writer is closed")
	}
	w.pending = append(w.pending, entry)
	if entry.Kind == "file" {
		w.fileCount++
		w.totalBytes += entry.Size
	} else if entry.Kind == "directory" {
		w.directoryCount++
	}
	if len(w.pending)+len(w.pendingMembers) < w.batchRows && time.Since(w.lastFlush) < w.batchEvery {
		return nil
	}
	err := w.commitBatch(w.ctx, "running", nil)
	// ponytail: a catalog briefly locked by another writer only delays the
	// batch; past 20 batches buffered in memory the scan stops (resumable).
	if err != nil && (!isBusy(err) || len(w.pending)+len(w.pendingMembers) >= 20*w.batchRows) {
		return err
	}
	return nil
}

// commitBatch stores the buffered entries and read errors, the counters and
// the heartbeat, sets the run's status and runs then (if any), all in one
// short transaction. It fails if another process took the scan over or ended
// its snapshot since this one claimed it. The buffer is cleared only once the
// transaction commits. The caller holds w.mu.
func (w *SnapshotWriter) commitBatch(ctx context.Context, status string, then func(context.Context, *sql.Tx) error) error {
	err := w.catalog.inTx(ctx, "scan batch", func(ctx context.Context, tx *sql.Tx) error {
		if len(w.pending) > 0 {
			statement, err := tx.PrepareContext(ctx, `INSERT INTO entries
				(snapshot_id, path, parent_path, name, extension, kind, size, modified_at, hash, hidden)
				VALUES(?,?,?,?,?,?,?,?,?,?)`)
			if err != nil {
				return fmt.Errorf("prepare snapshot batch: %w", err)
			}
			defer statement.Close()
			for _, entry := range w.pending {
				modified, hidden := int64(0), 0
				if !entry.ModifiedAt.IsZero() {
					modified = entry.ModifiedAt.Unix()
				}
				if entry.Hidden {
					hidden = 1
				}
				if _, err := statement.ExecContext(ctx, w.snapshotID, entry.Path, entry.ParentPath,
					entry.Name, entry.Extension, entry.Kind, entry.Size, modified, entry.Hash, hidden); err != nil {
					return fmt.Errorf("store %q: %w", entry.Path, err)
				}
			}
		}
		if err := insertArchiveMembers(ctx, tx, w.snapshotID, w.pendingMembers); err != nil {
			return err
		}
		if err := insertScanErrors(ctx, tx, w.snapshotID, w.pendingErrors); err != nil {
			return err
		}
		result, err := tx.ExecContext(ctx, `UPDATE snapshots SET file_count=?, directory_count=?, total_bytes=?, error_count=?
			WHERE id=? AND status='scanning'`, w.fileCount, w.directoryCount, w.totalBytes, w.errorCount, w.snapshotID)
		if err != nil {
			return fmt.Errorf("update snapshot counters: %w", err)
		}
		if changed, err := result.RowsAffected(); err != nil || changed != 1 {
			return fmt.Errorf("snapshot %d is no longer scanning", w.snapshotID)
		}
		result, err = tx.ExecContext(ctx, `UPDATE scan_runs SET status=?, updated_at=? WHERE snapshot_id=? AND owner=? AND status='running'`,
			status, time.Now().Unix(), w.snapshotID, w.owner)
		if err != nil {
			return fmt.Errorf("update scan run: %w", err)
		}
		if changed, err := result.RowsAffected(); err != nil || changed != 1 {
			return fmt.Errorf("the scan of snapshot %d was taken over by another process", w.snapshotID)
		}
		if then != nil {
			return then(ctx, tx)
		}
		return nil
	})
	if err != nil {
		return err
	}
	w.storedErrors += int64(len(w.pendingErrors))
	w.pending, w.pendingErrors, w.pendingMembers, w.lastFlush = w.pending[:0], nil, nil, time.Now()
	return nil
}

// AddError counts a per-path read error and keeps it for scan_errors. path is
// catalog-relative with '/' separators, empty for the scan root itself; op is
// "walk", "stat" or "hash". A resumed scan does not count again an error the
// interrupted run already stored for the same path and operation.
func (w *SnapshotWriter) AddError(path, op string, err error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return
	}
	if w.resumed {
		var stored bool
		if w.catalog.db.QueryRowContext(context.Background(), `SELECT EXISTS(SELECT 1 FROM scan_errors
			WHERE snapshot_id=? AND path=? AND op=?)`, w.snapshotID, path, op).Scan(&stored) == nil && stored {
			return
		}
	}
	w.errorCount++
	// ponytail: only the first MaxStoredScanErrors errors are stored;
	// error_count still counts all. A dying drive can fail millions of reads,
	// and the first errors already point at the damaged area.
	if w.storedErrors+int64(len(w.pendingErrors)) >= MaxStoredScanErrors {
		return
	}
	switch op {
	case "walk", "stat", "hash", "archive":
	default:
		return // scan_errors accepts only these operations; it stays counted.
	}
	message := "unknown error"
	if err != nil {
		message = err.Error()
	}
	w.pendingErrors = append(w.pendingErrors, ScanError{Path: path, Op: op, Message: message})
}

// Complete commits the last batch and publishes the snapshot as the drive's
// latest in one transaction. If that fails, the scan is left interrupted
// (resumable) rather than thrown away.
func (w *SnapshotWriter) Complete() (Snapshot, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return Snapshot{}, errors.New("snapshot writer is closed")
	}
	w.stopHeartbeat()
	err := w.commitBatch(context.Background(), "complete", func(ctx context.Context, tx *sql.Tx) error {
		now := time.Now().Unix()
		if _, err := tx.ExecContext(ctx, `UPDATE snapshots SET status='complete', completed_at=? WHERE id=?`, now, w.snapshotID); err != nil {
			return fmt.Errorf("finalize snapshot: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE drives SET latest_snapshot_id=?, source_path=?, updated_at=? WHERE id=?`,
			w.snapshotID, w.sourcePath, now, w.driveID); err != nil {
			return fmt.Errorf("update drive snapshot: %w", err)
		}
		return insertDriveEvent(ctx, tx, w.driveID, EventScanned,
			fmt.Sprintf("Snapshot %d complete: %d files, %d read errors", w.snapshotID, w.fileCount, w.errorCount),
			map[string]any{"snapshot_id": w.snapshotID, "status": "complete", "hash_mode": w.hashMode,
				"files": w.fileCount, "bytes": w.totalBytes, "errors": w.errorCount, "resumed": w.resumed})
	})
	if err != nil {
		_ = w.interruptLocked(err)
		return Snapshot{}, fmt.Errorf("complete snapshot %d: %w", w.snapshotID, err)
	}
	w.closed = true
	return w.catalog.GetSnapshot(context.Background(), w.snapshotID)
}

// Interrupt commits what was read and leaves the scan resumable with
// ResumeScan (Ctrl-C, a cancelled job, a server shutting down). The snapshot
// stays 'scanning': it never becomes the drive's latest on its own. If the
// catalog cannot be written now, the run's heartbeat goes stale and it becomes
// resumable after VerifyStaleAfter anyway.
func (w *SnapshotWriter) Interrupt(cause error) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return nil
	}
	return w.interruptLocked(cause)
}

func (w *SnapshotWriter) interruptLocked(cause error) error {
	w.closed = true
	w.stopHeartbeat()
	reason := "scan interrupted"
	if cause != nil {
		reason = cause.Error()
	}
	return w.commitBatch(context.Background(), "interrupted", func(ctx context.Context, tx *sql.Tx) error {
		return insertDriveEvent(ctx, tx, w.driveID, EventScanned,
			fmt.Sprintf("Snapshot %d interrupted after %d files: %s; resume it with coldshelf scan --resume", w.snapshotID, w.fileCount, reason),
			map[string]any{"snapshot_id": w.snapshotID, "status": "interrupted", "failure": reason,
				"files": w.fileCount, "errors": w.errorCount})
	})
}

// Fail ends the scan for good (the root was lost, or the scan cannot go on):
// the snapshot is marked failed, its partial entries are dropped, and its read
// errors are kept, because the errors of a failed scan (an unplugged drive)
// are the ones the user most needs. Storing errors and the drive event is
// best effort and never masks the original failure.
func (w *SnapshotWriter) Fail(cause error) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return nil
	}
	w.closed = true
	w.stopHeartbeat()
	failure := "scan failed"
	if cause != nil {
		failure = cause.Error()
	}
	ctx := context.Background()
	owned := false
	err := w.catalog.inTx(ctx, "scan failure", func(ctx context.Context, tx *sql.Tx) error {
		now := time.Now().Unix()
		// Only the owner may fail the scan: after a takeover, the snapshot
		// belongs to the process that resumed it.
		result, err := tx.ExecContext(ctx, `UPDATE snapshots SET status='failed', completed_at=?, failure=? WHERE id=? AND status='scanning'
			AND EXISTS(SELECT 1 FROM scan_runs WHERE snapshot_id=? AND owner=?)`, now, failure, w.snapshotID, w.snapshotID, w.owner)
		if err != nil {
			return fmt.Errorf("mark snapshot failed: %w", err)
		}
		changed, err := result.RowsAffected()
		owned = err == nil && changed == 1
		_, err = tx.ExecContext(ctx, `UPDATE scan_runs SET status='failed', updated_at=? WHERE snapshot_id=? AND owner=?`, now, w.snapshotID, w.owner)
		return err
	})
	if err == nil && !owned {
		// Another process resumed (or ended) this scan: leave its snapshot,
		// events and errors alone.
		w.pending, w.pendingErrors, w.pendingMembers = nil, nil, nil
		return nil
	}
	_ = w.catalog.RecordDriveEvent(ctx, w.driveID, EventScanned,
		fmt.Sprintf("Snapshot %d failed: %s", w.snapshotID, failure),
		map[string]any{"snapshot_id": w.snapshotID, "status": "failed", "failure": failure, "errors": w.errorCount})
	if w.errorCount > 0 {
		_ = w.catalog.inTx(ctx, "scan error record", func(ctx context.Context, tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, `UPDATE snapshots SET error_count=? WHERE id=? AND status='failed'`, w.errorCount, w.snapshotID); err != nil {
				return err
			}
			return insertScanErrors(ctx, tx, w.snapshotID, w.pendingErrors)
		})
	}
	w.pending, w.pendingErrors, w.pendingMembers = nil, nil, nil
	_ = w.catalog.dropFailedPartials(ctx, w.driveID)
	return err
}

// dropFailedPartials deletes, in bounded batches, the entries of the drive's
// failed batched scans (failed, superseded, or expired by recovery): a failed
// snapshot never keeps entries, as before scans were batched. FTS rows go
// with them through the entries_ad trigger.
func (c *Catalog) dropFailedPartials(ctx context.Context, driveID string) error {
	if err := c.deleteMembersBatched(ctx, `m.snapshot_id IN (SELECT r.snapshot_id FROM scan_runs r
		JOIN snapshots s ON s.id=r.snapshot_id AND s.status='failed' WHERE r.drive_id=?)`, driveID); err != nil {
		return err
	}
	for {
		result, err := c.db.ExecContext(ctx, `DELETE FROM entries WHERE id IN (SELECT e.id FROM scan_runs r
			JOIN snapshots s ON s.id=r.snapshot_id AND s.status='failed'
			JOIN entries e ON e.snapshot_id=r.snapshot_id WHERE r.drive_id=? LIMIT 5000)`, driveID)
		if err != nil {
			return fmt.Errorf("drop entries of failed scans: %w", err)
		}
		if changed, err := result.RowsAffected(); err != nil || changed == 0 {
			return err
		}
	}
}

// startHeartbeat refreshes the run's heartbeat every ScanHeartbeatEvery, so
// a scan reading one huge file is not taken for abandoned.
func (w *SnapshotWriter) startHeartbeat() {
	w.stopBeat, w.beatDone = make(chan struct{}), make(chan struct{})
	go func() {
		defer close(w.beatDone)
		ticker := time.NewTicker(ScanHeartbeatEvery)
		defer ticker.Stop()
		for {
			select {
			case <-w.stopBeat:
				return
			case <-ticker.C:
				// Best effort: a locked catalog retries on the next tick.
				_, _ = w.catalog.db.ExecContext(context.Background(), `UPDATE scan_runs SET updated_at=?
					WHERE snapshot_id=? AND owner=? AND status='running'`, time.Now().Unix(), w.snapshotID, w.owner)
			}
		}
	}()
}

func (w *SnapshotWriter) stopHeartbeat() {
	if w.stopBeat != nil {
		close(w.stopBeat)
		<-w.beatDone
		w.stopBeat = nil
	}
}
