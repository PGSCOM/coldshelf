package catalog

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// ledgerBatch bounds the entries folded or deleted per transaction.
const ledgerBatch = 5000

// LedgerFold is what one ledger build did for a drive.
type LedgerFold struct {
	DriveID         string `json:"drive_id"`
	DriveName       string `json:"drive_name"`
	SnapshotsFolded int    `json:"snapshots_folded"`
	FoldedThrough   int64  `json:"folded_through"`
	// BlockedBy is a snapshot still scanning: it and every later snapshot wait
	// until that scan completes or fails.
	BlockedBy int64 `json:"blocked_by,omitempty"`
	// OutOfOrder lists snapshots left out of the ledger because they
	// completed before the newest folded snapshot of the drive.
	OutOfOrder []int64 `json:"out_of_order,omitempty"`
	LedgerRows int64   `json:"ledger_rows"`
}

// LedgerRun is one run of identical content at a path: the same hash, size
// and mtime in every folded snapshot from FirstSnapshotID to LastSnapshotID.
type LedgerRun struct {
	Hash            string    `json:"hash"`
	Size            int64     `json:"size"`
	ModifiedAt      time.Time `json:"modified_at,omitzero"`
	FirstSnapshotID int64     `json:"first_snapshot_id"`
	LastSnapshotID  int64     `json:"last_snapshot_id"`
	FirstSeen       time.Time `json:"first_seen"`
	LastSeen        time.Time `json:"last_seen"`
}

var errConcurrentFold = errors.New("another ledger build changed this drive's ledger; run it again")

// foldState returns the last folded snapshot of a drive (0 = none) and the
// first snapshot still scanning after it (0 = none).
func foldState(ctx context.Context, q queryRower, driveID string) (folded, horizon int64, err error) {
	err = q.QueryRowContext(ctx, `SELECT COALESCE((SELECT snapshot_id FROM fixity_folds WHERE drive_id=?1), 0),
		COALESCE((SELECT MIN(id) FROM snapshots WHERE drive_id=?1 AND status='scanning'
			AND id > COALESCE((SELECT snapshot_id FROM fixity_folds WHERE drive_id=?1), 0)), 0)`, driveID).Scan(&folded, &horizon)
	if err != nil {
		err = fmt.Errorf("read ledger state: %w", err)
	}
	return folded, horizon, err
}

type queryRower interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// BuildLedger folds the drive's complete snapshots that are not folded yet
// into the fixity ledger, oldest (lowest id) first. Each snapshot is folded in
// bounded batches; a batch is idempotent, so an interrupted build continues
// where it stopped. Failed snapshots are skipped and a snapshot still scanning
// stops the fold: it may complete later and must not be skipped.
func (c *Catalog) BuildLedger(ctx context.Context, driveID string) (LedgerFold, error) {
	drive, err := c.GetDrive(ctx, driveID)
	if err != nil {
		return LedgerFold{}, err
	}
	out := LedgerFold{DriveID: drive.ID, DriveName: drive.Name}
	for {
		folded, horizon, err := foldState(ctx, c.db, drive.ID)
		if err != nil {
			return out, err
		}
		out.FoldedThrough, out.BlockedBy = folded, horizon
		var next, completed int64
		err = c.db.QueryRowContext(ctx, `SELECT id, COALESCE(completed_at, started_at) FROM snapshots
			WHERE drive_id=?1 AND status='complete' AND id>?2 AND (?3=0 OR id<?3)
			AND id NOT IN (SELECT snapshot_id FROM fixity_skipped WHERE drive_id=?1) ORDER BY id LIMIT 1`,
			drive.ID, folded, horizon).Scan(&next, &completed)
		if errors.Is(err, sql.ErrNoRows) {
			break
		}
		if err != nil {
			return out, fmt.Errorf("find snapshot to fold: %w", err)
		}
		var newest int64
		if err := c.db.QueryRowContext(ctx, `SELECT COALESCE((SELECT completed_at FROM fixity_folds WHERE drive_id=?), 0)`, drive.ID).Scan(&newest); err != nil {
			return out, fmt.Errorf("read ledger state: %w", err)
		}
		if completed < newest {
			// Folding it would make older content the newest run (a false revert).
			if _, err := c.db.ExecContext(ctx, `INSERT OR IGNORE INTO fixity_skipped(drive_id, snapshot_id) VALUES(?,?)`, drive.ID, next); err != nil {
				return out, fmt.Errorf("record out-of-order snapshot: %w", err)
			}
			continue
		}
		if err := c.foldSnapshot(ctx, drive.ID, folded, next, completed); err != nil {
			return out, err
		}
		out.SnapshotsFolded++
	}
	rows, err := c.db.QueryContext(ctx, `SELECT snapshot_id FROM fixity_skipped WHERE drive_id=? ORDER BY snapshot_id`, drive.ID)
	if err != nil {
		return out, fmt.Errorf("read out-of-order snapshots: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return out, err
		}
		out.OutOfOrder = append(out.OutOfOrder, id)
	}
	if err := rows.Close(); err != nil {
		return out, err
	}
	err = c.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM fixity_ledger WHERE drive_id=?`, drive.ID).Scan(&out.LedgerRows)
	return out, err
}

// foldSnapshot folds snapshot next (completed at completed) after prev. A row
// whose run ended at prev and whose content is unchanged in next is extended;
// every other file of next starts a new run.
func (c *Catalog) foldSnapshot(ctx context.Context, driveID string, prev, next, completed int64) error {
	var low int64
	for {
		done := false
		err := c.inTx(ctx, "ledger fold", func(ctx context.Context, tx *sql.Tx) error {
			if folded, _, err := foldState(ctx, tx, driveID); err != nil {
				return err
			} else if folded != prev {
				return errConcurrentFold
			}
			var high sql.NullInt64
			if err := tx.QueryRowContext(ctx, `SELECT MAX(id) FROM (SELECT id FROM entries
				WHERE snapshot_id=? AND id>? ORDER BY id LIMIT ?)`, next, low, ledgerBatch).Scan(&high); err != nil {
				return fmt.Errorf("read fold batch: %w", err)
			}
			if !high.Valid {
				done = true
				_, err := tx.ExecContext(ctx, `INSERT INTO fixity_folds(drive_id, snapshot_id, updated_at, completed_at) VALUES(?,?,?,?)
					ON CONFLICT(drive_id) DO UPDATE SET snapshot_id=excluded.snapshot_id, updated_at=excluded.updated_at,
					completed_at=MAX(completed_at, excluded.completed_at)`,
					driveID, next, time.Now().Unix(), completed)
				if err != nil {
					return fmt.Errorf("record ledger fold: %w", err)
				}
				return nil
			}
			if _, err := tx.ExecContext(ctx, `UPDATE fixity_ledger AS l SET last_snapshot_id=?1, last_seen_at=?2
				FROM entries e WHERE e.snapshot_id=?1 AND e.id>?3 AND e.id<=?4 AND e.kind='file'
				AND l.drive_id=?5 AND l.path=e.path AND l.last_snapshot_id=?6
				AND l.hash=e.hash AND l.size=e.size AND l.modified_at=e.modified_at`,
				next, completed, low, high.Int64, driveID, prev); err != nil {
				return fmt.Errorf("extend ledger runs: %w", err)
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO fixity_ledger(drive_id, path, hash, size, modified_at,
				first_snapshot_id, last_snapshot_id, first_seen_at, last_seen_at)
				SELECT ?5, e.path, e.hash, e.size, e.modified_at, ?1, ?1, ?2, ?2 FROM entries e
				WHERE e.snapshot_id=?1 AND e.id>?3 AND e.id<=?4 AND e.kind='file'
				AND NOT EXISTS(SELECT 1 FROM fixity_ledger l WHERE l.drive_id=?5 AND l.path=e.path AND l.last_snapshot_id=?1)`,
				next, completed, low, high.Int64, driveID); err != nil {
				return fmt.Errorf("start ledger runs: %w", err)
			}
			low = high.Int64
			return nil
		})
		if err != nil {
			return fmt.Errorf("fold snapshot %d: %w", next, err)
		}
		if done {
			return nil
		}
	}
}

// History returns the content history of one path of a drive, oldest first:
// the ledger's runs merged with the complete snapshots not folded yet. Runs
// survive pruning; a gap between two runs means the path was absent (or not
// a file) in the snapshots between them.
func (c *Catalog) History(ctx context.Context, driveID, path string) ([]LedgerRun, error) {
	folded, _, err := foldState(ctx, c.db, driveID)
	if err != nil {
		return nil, err
	}
	runs := []LedgerRun{}
	rows, err := c.db.QueryContext(ctx, `SELECT hash, size, modified_at, first_snapshot_id, last_snapshot_id,
		first_seen_at, last_seen_at FROM fixity_ledger WHERE drive_id=? AND path=? ORDER BY first_snapshot_id`, driveID, path)
	if err != nil {
		return nil, fmt.Errorf("read ledger: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var run LedgerRun
		var modified, first, last int64
		if err := rows.Scan(&run.Hash, &run.Size, &modified, &run.FirstSnapshotID, &run.LastSnapshotID, &first, &last); err != nil {
			return nil, fmt.Errorf("read ledger run: %w", err)
		}
		run.ModifiedAt, run.FirstSeen, run.LastSeen = timeOrZero(modified), time.Unix(first, 0).UTC(), time.Unix(last, 0).UTC()
		runs = append(runs, run)
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}

	// chain is the folded state followed by the complete snapshots after it:
	// two of them are consecutive when they are neighbours here.
	chain := []int64{folded}
	type unfolded struct {
		snapshot, seen int64
		present        bool
		run            LedgerRun
	}
	var pending []unfolded
	rows, err = c.db.QueryContext(ctx, `SELECT s.id, COALESCE(s.completed_at, s.started_at), e.hash IS NOT NULL,
		COALESCE(e.hash, ''), COALESCE(e.size, 0), COALESCE(e.modified_at, 0)
		FROM snapshots s LEFT JOIN entries e ON e.snapshot_id=s.id AND e.path=? AND e.kind='file'
		WHERE s.drive_id=?2 AND s.status='complete' AND s.id>?3
		AND s.id NOT IN (SELECT snapshot_id FROM fixity_skipped WHERE drive_id=?2) ORDER BY s.id`, path, driveID, folded)
	if err != nil {
		return nil, fmt.Errorf("read unfolded snapshots: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var item unfolded
		var modified int64
		if err := rows.Scan(&item.snapshot, &item.seen, &item.present, &item.run.Hash, &item.run.Size, &modified); err != nil {
			return nil, fmt.Errorf("read unfolded snapshot: %w", err)
		}
		item.run.ModifiedAt = timeOrZero(modified)
		chain = append(chain, item.snapshot)
		pending = append(pending, item)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	position := make(map[int64]int, len(chain))
	for index, id := range chain {
		position[id] = index
	}
	for _, item := range pending {
		if !item.present {
			continue
		}
		seen := time.Unix(item.seen, 0).UTC()
		if n := len(runs); n > 0 {
			tail := &runs[n-1]
			same := tail.Hash == item.run.Hash && tail.Size == item.run.Size && tail.ModifiedAt.Equal(item.run.ModifiedAt)
			// A batch of an interrupted fold may already have reached item.
			at, known := position[tail.LastSnapshotID]
			if same && (tail.LastSnapshotID >= item.snapshot || (known && at+1 == position[item.snapshot])) {
				if item.snapshot > tail.LastSnapshotID {
					tail.LastSnapshotID, tail.LastSeen = item.snapshot, seen
				}
				continue
			}
			if tail.FirstSnapshotID == item.snapshot {
				continue // a new run a batch already started
			}
		}
		run := item.run
		run.FirstSnapshotID, run.LastSnapshotID, run.FirstSeen, run.LastSeen = item.snapshot, item.snapshot, seen, seen
		runs = append(runs, run)
	}
	return runs, nil
}

func timeOrZero(seconds int64) time.Time {
	if seconds == 0 {
		return time.Time{}
	}
	return time.Unix(seconds, 0).UTC()
}
