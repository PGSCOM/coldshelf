package catalog

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/CAOShurong/coldshelf/internal/device"
)

// Migration check outcomes of one file of the old drive.
const (
	MigrationVerified    = "verified"       // same sha256 on the new drive
	MigrationMissing     = "missing"        // not on the new drive
	MigrationDifferent   = "different"      // on the new drive with another sha256
	MigrationUnhashedOld = "unhashed_old"   // no sha256 on the old drive: cannot verify
	MigrationUnhashedNew = "unhashed_new"   // on the new drive without a sha256: scan it with --hash full
	MigrationUnreadable  = "unreadable_old" // the old drive's scan could not read this path
)

// MigrationItem is one old file that is not verified on the new drive.
type MigrationItem struct {
	Path    string `json:"path"`
	Size    int64  `json:"size"`
	Outcome string `json:"outcome"`
}

// MigrationReport compares the old drive's latest complete snapshot with the
// new drive's. Only equal sha256 values count as verified.
type MigrationReport struct {
	Old          DriveRef  `json:"old"`
	New          DriveRef  `json:"new"`
	OldSnapshot  int64     `json:"old_snapshot"`
	OldScannedAt time.Time `json:"old_scanned_at"`
	NewSnapshot  int64     `json:"new_snapshot"`
	AnyPath      bool      `json:"any_path"`
	Files        int64     `json:"files"`
	Bytes        int64     `json:"bytes"`
	Verified     int64     `json:"verified"`
	Missing      int64     `json:"missing"`
	Different    int64     `json:"different"`
	UnhashedOld  int64     `json:"unhashed_old"`
	UnhashedNew  int64     `json:"unhashed_new"`
	// ReadErrorsOld counts the read errors of the old drive's scan: paths
	// (often whole directories) that are in no snapshot, so not checked.
	ReadErrorsOld int64           `json:"read_errors_old"`
	Problems      []MigrationItem `json:"problems"` // in path order, up to the limit
	MoreProblems  int64           `json:"more_problems"`
}

// Passed reports whether every old file is verified on the new drive. A drive
// with no files, or whose scan had read errors, never passes.
func (r MigrationReport) Passed() bool {
	return r.Files > 0 && r.Verified == r.Files && r.ReadErrorsOld == 0
}

// ErrSameDisk refuses a migration whose two drives are one physical disk.
var ErrSameDisk = errors.New("the old and the new drive are the same physical disk")

// MigrationCheck reports whether every file of oldID's latest complete
// snapshot is on newID's latest complete snapshot with the same sha256: at the
// same relative path, or anywhere on the new drive when anyPath is set. It
// lists up to limit problem files.
func (c *Catalog) MigrationCheck(ctx context.Context, oldID, newID string, anyPath bool, limit int) (MigrationReport, error) {
	oldDrive, err := c.GetDrive(ctx, oldID)
	if err != nil {
		return MigrationReport{}, err
	}
	newDrive, err := c.GetDrive(ctx, newID)
	if err != nil {
		return MigrationReport{}, err
	}
	report := MigrationReport{Old: DriveRef{oldDrive.ID, oldDrive.Name}, New: DriveRef{newDrive.ID, newDrive.Name}, AnyPath: anyPath, Problems: []MigrationItem{}}
	if oldDrive.ID == newDrive.ID {
		return report, fmt.Errorf("%w: both are %s", ErrSameDisk, oldDrive.Name)
	}
	if err := c.differentDisks(ctx, oldDrive.ID, newDrive.ID); err != nil {
		return report, err
	}
	for _, drive := range []Drive{oldDrive, newDrive} {
		if drive.LatestSnapshotID == nil {
			return report, fmt.Errorf("drive %s has no complete scan", drive.Name)
		}
	}
	report.OldSnapshot, report.NewSnapshot = *oldDrive.LatestSnapshotID, *newDrive.LatestSnapshotID
	if err := c.migrationReadErrors(ctx, &report, limit); err != nil {
		return report, err
	}

	// The same-path lookup goes through the (snapshot, parent_path, name)
	// index; a row whose parent_path disagrees with its path is reported
	// missing, never verified.
	rows, err := c.db.QueryContext(ctx, `SELECT o.path, o.size, o.hash, n.hash,
			CASE WHEN ?1 AND o.hash LIKE 'sha256:%' THEN EXISTS(SELECT 1 FROM entries x
				WHERE x.hash=o.hash AND x.size=o.size AND x.snapshot_id=?3 AND x.kind='file') ELSE 0 END
		FROM entries o
		LEFT JOIN entries n ON n.snapshot_id=?3 AND n.parent_path=o.parent_path AND n.kind='file' AND n.name=o.name AND n.path=o.path
		WHERE o.snapshot_id=?2 AND o.kind='file'
		ORDER BY o.path`, anyPath, report.OldSnapshot, report.NewSnapshot)
	if err != nil {
		return report, fmt.Errorf("compare snapshots: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var item MigrationItem
		var oldHash string
		var newHash sql.NullString
		var elsewhere bool
		if err := rows.Scan(&item.Path, &item.Size, &oldHash, &newHash, &elsewhere); err != nil {
			return report, fmt.Errorf("read comparison: %w", err)
		}
		report.Files++
		report.Bytes += item.Size
		switch {
		case !strings.HasPrefix(oldHash, "sha256:"):
			item.Outcome = MigrationUnhashedOld
			report.UnhashedOld++
		case newHash.String == oldHash || elsewhere:
			report.Verified++
			continue
		case !newHash.Valid:
			item.Outcome = MigrationMissing
			report.Missing++
		case !strings.HasPrefix(newHash.String, "sha256:"):
			item.Outcome = MigrationUnhashedNew
			report.UnhashedNew++
		default:
			item.Outcome = MigrationDifferent
			report.Different++
		}
		if len(report.Problems) < limit {
			report.Problems = append(report.Problems, item)
		} else {
			report.MoreProblems++
		}
	}
	return report, rows.Err()
}

// differentDisks refuses two drives that recorded the same disk identity
// (WWN or serial): copying a disk onto itself is not a migration. Drives
// without recorded disk identities cannot be told apart and pass.
func (c *Catalog) differentDisks(ctx context.Context, oldID, newID string) error {
	var kind, value string
	err := c.db.QueryRowContext(ctx, `SELECT a.kind, a.value FROM device_identities a
		JOIN device_identities b ON b.kind=a.kind AND b.value=a.value
		WHERE a.drive_id=? AND b.drive_id=? AND a.kind IN (?, ?) LIMIT 1`, oldID, newID, device.WWN, device.DiskSerial).Scan(&kind, &value)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return nil
	case err != nil:
		return fmt.Errorf("read disk identities: %w", err)
	}
	return fmt.Errorf("%w (both recorded %s %s)", ErrSameDisk, kind, value)
}

// migrationReadErrors lists the old snapshot's read errors as unreadable_old
// problems. The snapshot's error_count also covers catalogs imported without
// the per-path rows; the larger of the two counts.
func (c *Catalog) migrationReadErrors(ctx context.Context, report *MigrationReport, limit int) error {
	var errorCount, completed int64
	if err := c.db.QueryRowContext(ctx, `SELECT error_count, COALESCE(completed_at, 0) FROM snapshots WHERE id=?`, report.OldSnapshot).
		Scan(&errorCount, &completed); err != nil {
		return fmt.Errorf("read old snapshot: %w", err)
	}
	report.OldScannedAt = time.Unix(completed, 0).UTC()
	rows, err := c.db.QueryContext(ctx, `SELECT path FROM scan_errors WHERE snapshot_id=? AND op<>'archive' GROUP BY path ORDER BY path`, report.OldSnapshot)
	if err != nil {
		return fmt.Errorf("list scan errors: %w", err)
	}
	defer rows.Close()
	var paths int64
	for rows.Next() {
		item := MigrationItem{Outcome: MigrationUnreadable}
		if err := rows.Scan(&item.Path); err != nil {
			return fmt.Errorf("read scan error: %w", err)
		}
		paths++
		if len(report.Problems) < limit {
			report.Problems = append(report.Problems, item)
		} else {
			report.MoreProblems++
		}
	}
	report.ReadErrorsOld = max(errorCount, paths)
	return rows.Err()
}
