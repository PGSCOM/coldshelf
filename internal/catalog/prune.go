package catalog

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"
)

// pruneMarker is the failure text of a snapshot whose deletion has started.
// Its entries are deleted in batches, so an interrupted prune must not leave
// a half-emptied snapshot that still says 'complete'; the next prune of the
// drive finishes it.
const pruneMarker = "pruned: coldshelf prune is deleting this snapshot"

// snapshotProtection is the reason snapshot s.id must never be pruned, or ”.
// Runs, their read orders and items hang off verify_runs and restore_runs;
// a retirement rests on the two snapshots its migration check compared.
const snapshotProtection = `CASE
	WHEN EXISTS(SELECT 1 FROM drives WHERE latest_snapshot_id=s.id) THEN 'latest snapshot of the drive'
	WHEN EXISTS(SELECT 1 FROM verify_runs WHERE snapshot_id=s.id) THEN 'referenced by a verify run'
	WHEN EXISTS(SELECT 1 FROM restore_runs WHERE snapshot_id=s.id) THEN 'referenced by a restore run'
	WHEN EXISTS(SELECT 1 FROM scan_runs WHERE snapshot_id=s.id AND status<>'complete') THEN 'its scan run is not complete'
	WHEN EXISTS(SELECT 1 FROM fixity_skipped WHERE snapshot_id=s.id) THEN 'out of order: not in the ledger'
	WHEN EXISTS(SELECT 1 FROM drive_events WHERE kind='retired'
		AND (json_extract(detail, '$.old_snapshot')=s.id OR json_extract(detail, '$.new_snapshot')=s.id)) THEN 'referenced by a migration retirement'
	ELSE '' END`

// PruneOptions selects the complete snapshots a prune keeps. KeepLast (at
// least 1) keeps the most recent ones, KeepWithin those completed since
// Now-KeepWithin (Now defaults to the current time).
type PruneOptions struct {
	KeepLast   int
	KeepWithin time.Duration
	Now        time.Time
	// NoBackup skips the verified backup written before anything is deleted;
	// BackupPath overrides where it goes (default: next to the catalog).
	NoBackup   bool
	BackupPath string
}

// PruneSnapshot is one snapshot of a prune plan and why it is kept (Reason)
// or deleted.
type PruneSnapshot struct {
	ID          int64     `json:"id"`
	CompletedAt time.Time `json:"completed_at"`
	Entries     int64     `json:"entries"`
	Reason      string    `json:"reason"`
}

// PrunePlan is what a prune of one drive would delete and keep.
type PrunePlan struct {
	DriveID   string          `json:"drive_id"`
	DriveName string          `json:"drive_name"`
	Delete    []PruneSnapshot `json:"delete"`
	Keep      []PruneSnapshot `json:"keep"`
	Entries   int64           `json:"entries"` // entries (and FTS rows) the deletions free
}

// PruneResult is a finished prune. Skipped lists planned snapshots that
// became protected before their deletion started (a verify started meanwhile).
type PruneResult struct {
	PrunePlan
	Fold              LedgerFold      `json:"fold"`
	Backup            *BackupResult   `json:"backup,omitempty"`
	Skipped           []PruneSnapshot `json:"skipped"`
	DeletedSnapshots  int             `json:"deleted_snapshots"`
	DeletedEntries    int64           `json:"deleted_entries"`
	DeletedScanErrors int64           `json:"deleted_scan_errors"`
}

// PlanPrune decides, without writing anything, which snapshots of a drive a
// prune deletes. Only complete snapshots are candidates (scanning and failed
// ones are never touched, except one an interrupted prune already marked).
// Kept: the drive's latest, protected snapshots, the KeepLast most recent,
// those within KeepWithin, and those the ledger cannot fold yet because an
// older snapshot is still scanning.
func (c *Catalog) PlanPrune(ctx context.Context, driveID string, options PruneOptions) (PrunePlan, error) {
	if options.KeepLast < 1 {
		return PrunePlan{}, errors.New("--keep-last must be at least 1")
	}
	if options.KeepWithin < 0 {
		return PrunePlan{}, errors.New("--keep-within cannot be negative")
	}
	if options.Now.IsZero() {
		options.Now = time.Now()
	}
	drive, err := c.GetDrive(ctx, driveID)
	if err != nil {
		return PrunePlan{}, err
	}
	_, horizon, err := foldState(ctx, c.db, drive.ID)
	if err != nil {
		return PrunePlan{}, err
	}
	plan := PrunePlan{DriveID: drive.ID, DriveName: drive.Name, Delete: []PruneSnapshot{}, Keep: []PruneSnapshot{}}
	rows, err := c.db.QueryContext(ctx, `SELECT s.id, s.status, COALESCE(s.completed_at, s.started_at),
		(SELECT COUNT(*) FROM entries WHERE snapshot_id=s.id), `+snapshotProtection+`
		FROM snapshots s WHERE s.drive_id=? AND (s.status='complete' OR (s.status='failed' AND s.failure=?))
		ORDER BY s.id DESC`, drive.ID, pruneMarker)
	if err != nil {
		return PrunePlan{}, fmt.Errorf("list snapshots to prune: %w", err)
	}
	defer rows.Close()
	cutoff := options.Now.Add(-options.KeepWithin).Unix()
	rank := 0
	for rows.Next() {
		var item PruneSnapshot
		var status, protection string
		var completed int64
		if err := rows.Scan(&item.ID, &status, &completed, &item.Entries, &protection); err != nil {
			return PrunePlan{}, fmt.Errorf("read snapshot to prune: %w", err)
		}
		item.CompletedAt = time.Unix(completed, 0).UTC()
		remove := false
		switch {
		case status == "failed":
			item.Reason, remove = "finishes an interrupted prune", true
		case protection != "":
			item.Reason = protection
		case rank < options.KeepLast:
			item.Reason = "within --keep-last"
		case options.KeepWithin > 0 && completed >= cutoff:
			item.Reason = "within --keep-within"
		case horizon != 0 && item.ID > horizon:
			item.Reason = fmt.Sprintf("not folded into the ledger: snapshot %d is still scanning", horizon)
		default:
			item.Reason, remove = "older than what is kept", true
		}
		if status == "complete" {
			rank++
		}
		if remove {
			plan.Delete = append(plan.Delete, item)
			plan.Entries += item.Entries
		} else {
			plan.Keep = append(plan.Keep, item)
		}
	}
	return plan, rows.Err()
}

// DefaultPruneBackupPath is where Prune writes its backup when BackupPath is
// empty: next to the catalog, named after it and the time.
func DefaultPruneBackupPath(catalogPath string, now time.Time) string {
	base := filepath.Base(catalogPath)
	stem := strings.TrimSuffix(base, filepath.Ext(base))
	return filepath.Join(filepath.Dir(catalogPath), stem+"-pre-prune-"+now.UTC().Format("20060102T150405Z")+".db")
}

// Prune folds the drive's snapshots into the ledger, plans, writes a verified
// backup (unless NoBackup), then deletes the planned snapshots with their
// entries, FTS rows and scan errors. Each snapshot is re-checked in the
// transaction that marks it, so a snapshot that became protected, or is not
// folded, is skipped. It never runs VACUUM: the file keeps its size.
func (c *Catalog) Prune(ctx context.Context, driveID string, options PruneOptions) (PruneResult, error) {
	var result PruneResult
	if options.KeepLast < 1 {
		return result, errors.New("--keep-last must be at least 1")
	}
	if options.Now.IsZero() {
		options.Now = time.Now()
	}
	fold, err := c.BuildLedger(ctx, driveID)
	if err != nil {
		return result, err
	}
	result.Fold = fold
	if result.PrunePlan, err = c.PlanPrune(ctx, driveID, options); err != nil {
		return result, err
	}
	result.Skipped = []PruneSnapshot{}
	if len(result.Delete) == 0 {
		return result, nil
	}
	if !options.NoBackup {
		path := options.BackupPath
		if path == "" {
			path = DefaultPruneBackupPath(c.path, options.Now)
		}
		backup, err := c.Backup(ctx, path)
		if err != nil {
			return result, fmt.Errorf("backup before prune (nothing was deleted): %w", err)
		}
		result.Backup = &backup
	}
	for _, item := range result.Delete {
		reason, err := c.markPruned(ctx, result.DriveID, item.ID)
		if err != nil {
			return result, err
		}
		if reason != "" {
			item.Reason = reason
			result.Skipped = append(result.Skipped, item)
			continue
		}
		entries, scanErrors, err := c.deletePruned(ctx, item.ID)
		result.DeletedEntries += entries
		if err != nil {
			return result, err
		}
		result.DeletedScanErrors += scanErrors
		result.DeletedSnapshots++
	}
	return result, nil
}

// markPruned re-checks a snapshot and marks it failed with pruneMarker in one
// transaction. It returns why the snapshot must be kept, or ”.
func (c *Catalog) markPruned(ctx context.Context, driveID string, id int64) (string, error) {
	var reason string
	err := c.inTx(ctx, "prune mark", func(ctx context.Context, tx *sql.Tx) error {
		var status, failure, protection string
		err := tx.QueryRowContext(ctx, `SELECT s.status, s.failure, `+snapshotProtection+` FROM snapshots s
			WHERE s.id=? AND s.drive_id=?`, id, driveID).Scan(&status, &failure, &protection)
		if errors.Is(err, sql.ErrNoRows) {
			reason = "no longer exists"
			return nil
		}
		if err != nil {
			return fmt.Errorf("check snapshot %d: %w", id, err)
		}
		if status == "failed" && failure == pruneMarker {
			return nil
		}
		folded, _, err := foldState(ctx, tx, driveID)
		switch {
		case err != nil:
			return err
		case status != "complete":
			reason = "no longer complete"
		case protection != "":
			reason = protection
		case id > folded:
			reason = "not folded into the ledger"
		}
		if reason != "" {
			return nil
		}
		_, err = tx.ExecContext(ctx, `UPDATE snapshots SET status='failed', failure=? WHERE id=?`, pruneMarker, id)
		if err != nil {
			return fmt.Errorf("mark snapshot %d pruned: %w", id, err)
		}
		return nil
	})
	return reason, err
}

// deletePruned deletes a marked snapshot's entries in bounded batches (the
// entries_ad trigger removes their FTS rows), then the snapshot's archive members and the
// snapshot row, whose scan errors, scan run and import record cascade.
func (c *Catalog) deletePruned(ctx context.Context, id int64) (entries, scanErrors int64, err error) {
	if err := c.deleteMembersBatched(ctx, `m.snapshot_id=?`, id); err != nil {
		return 0, 0, err
	}
	for {
		deleted, err := c.db.ExecContext(ctx, `DELETE FROM entries WHERE id IN
			(SELECT id FROM entries WHERE snapshot_id=? LIMIT ?)`, id, ledgerBatch)
		if err != nil {
			return entries, 0, fmt.Errorf("delete entries of snapshot %d: %w", id, err)
		}
		n, err := deleted.RowsAffected()
		if err != nil {
			return entries, 0, err
		}
		entries += n
		if n == 0 {
			break
		}
	}
	err = c.inTx(ctx, "prune snapshot", func(ctx context.Context, tx *sql.Tx) error {
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM scan_errors WHERE snapshot_id=?`, id).Scan(&scanErrors); err != nil {
			return fmt.Errorf("count scan errors: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO pruned_imports(digest, drive_id, pruned_at)
			SELECT i.digest, s.drive_id, ? FROM catalog_imports i JOIN snapshots s ON s.id=i.target_snapshot_id
			WHERE s.id=? AND s.status='failed' AND s.failure=?`, time.Now().Unix(), id, pruneMarker); err != nil {
			return fmt.Errorf("remember pruned import: %w", err)
		}
		_, err := tx.ExecContext(ctx, `DELETE FROM snapshots WHERE id=? AND status='failed' AND failure=?`, id, pruneMarker)
		if err != nil {
			return fmt.Errorf("delete snapshot %d: %w", id, err)
		}
		return nil
	})
	return entries, scanErrors, err
}
