package catalog_test

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/CAOShurong/coldshelf/internal/catalog"
)

func ledgerFile(name, hash string, mtime int64) catalog.Entry {
	return catalog.Entry{Path: "docs/" + name, ParentPath: "docs", Name: name, Extension: "txt", Kind: "file",
		Size: int64(len(hash)), ModifiedAt: time.Unix(mtime, 0), Hash: hash}
}

var ledgerDir = catalog.Entry{Path: "docs", Name: "docs", Kind: "directory"}

// writeLedgerHistory writes five snapshots: alpha changes once, beta changes,
// disappears and comes back.
func writeLedgerHistory(t *testing.T, db *catalog.Catalog, driveID string) []int64 {
	t.Helper()
	sets := [][]catalog.Entry{
		{ledgerDir, ledgerFile("alpha.txt", "sha256:a1", 10), ledgerFile("beta.txt", "sha256:b1", 10)},
		{ledgerDir, ledgerFile("alpha.txt", "sha256:a1", 10), ledgerFile("beta.txt", "sha256:b2", 20)},
		{ledgerDir, ledgerFile("alpha.txt", "sha256:a1", 10)},
		{ledgerDir, ledgerFile("alpha.txt", "sha256:a3", 30), ledgerFile("beta.txt", "sha256:b2", 20)},
		{ledgerDir, ledgerFile("alpha.txt", "sha256:a3", 30)},
	}
	ids := make([]int64, len(sets))
	for i, entries := range sets {
		ids[i] = writeSnapshot(t, db, driveID, entries).ID
	}
	return ids
}

type runSpan struct {
	hash        string
	first, last int64
}

func spans(t *testing.T, db *catalog.Catalog, driveID, path string) []runSpan {
	t.Helper()
	runs, err := db.History(context.Background(), driveID, path)
	if err != nil {
		t.Fatal(err)
	}
	out := []runSpan{}
	for _, run := range runs {
		out = append(out, runSpan{run.Hash, run.FirstSnapshotID, run.LastSnapshotID})
	}
	return out
}

func TestLedgerFoldIsIdempotentAndHistorySurvivesPrune(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "catalog.db")
	db := openCatalog(t, path)
	drive, err := db.CreateDrive(ctx, catalog.NewDrive{Name: "Ledger"})
	if err != nil {
		t.Fatal(err)
	}
	s := writeLedgerHistory(t, db, drive.ID)
	wantAlpha := []runSpan{{"sha256:a1", s[0], s[2]}, {"sha256:a3", s[3], s[4]}}
	wantBeta := []runSpan{{"sha256:b1", s[0], s[0]}, {"sha256:b2", s[1], s[1]}, {"sha256:b2", s[3], s[3]}}

	// Before any fold, history comes from the snapshots alone.
	if got := spans(t, db, drive.ID, "docs/alpha.txt"); !reflect.DeepEqual(got, wantAlpha) {
		t.Fatalf("unfolded alpha = %v, want %v", got, wantAlpha)
	}
	fold, err := db.BuildLedger(ctx, drive.ID)
	if err != nil || fold.SnapshotsFolded != 5 || fold.FoldedThrough != s[4] || fold.LedgerRows != 5 {
		t.Fatalf("fold = %#v, %v", fold, err)
	}
	raw := openRaw(t, path)
	ledgerRows := func() [][]any {
		rows, err := raw.Query(`SELECT path, hash, first_snapshot_id, last_snapshot_id FROM fixity_ledger ORDER BY path, first_snapshot_id`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var out [][]any
		for rows.Next() {
			var p, h string
			var f, l int64
			if err := rows.Scan(&p, &h, &f, &l); err != nil {
				t.Fatal(err)
			}
			out = append(out, []any{p, h, f, l})
		}
		return out
	}
	before := ledgerRows()
	if again, err := db.BuildLedger(ctx, drive.ID); err != nil || again.SnapshotsFolded != 0 || !reflect.DeepEqual(ledgerRows(), before) {
		t.Fatalf("second fold changed the ledger: %#v, %v", again, err)
	}
	// A fold that committed its batches but crashed before recording the
	// snapshot folds it again to the same ledger, and history meanwhile
	// does not double-count it.
	if _, err := raw.Exec(`UPDATE fixity_folds SET snapshot_id=?`, s[3]); err != nil {
		t.Fatal(err)
	}
	if got := spans(t, db, drive.ID, "docs/alpha.txt"); !reflect.DeepEqual(got, wantAlpha) {
		t.Fatalf("half-folded alpha = %v, want %v", got, wantAlpha)
	}
	if again, err := db.BuildLedger(ctx, drive.ID); err != nil || again.SnapshotsFolded != 1 || !reflect.DeepEqual(ledgerRows(), before) {
		t.Fatalf("refold changed the ledger: %#v, %v\n%v\n%v", again, err, ledgerRows(), before)
	}

	result, err := db.Prune(ctx, drive.ID, catalog.PruneOptions{KeepLast: 1, Now: time.Now(), NoBackup: true})
	if err != nil {
		t.Fatal(err)
	}
	if result.DeletedSnapshots != 4 || len(result.Keep) != 1 || result.Keep[0].ID != s[4] || result.DeletedEntries != 3+3+2+3 {
		t.Fatalf("prune = %#v", result)
	}
	if got := spans(t, db, drive.ID, "docs/alpha.txt"); !reflect.DeepEqual(got, wantAlpha) {
		t.Fatalf("pruned alpha = %v, want %v", got, wantAlpha)
	}
	if got := spans(t, db, drive.ID, "docs/beta.txt"); !reflect.DeepEqual(got, wantBeta) {
		t.Fatalf("pruned beta = %v, want %v", got, wantBeta)
	}
	// Entries and their FTS rows went together.
	var entries, fts, snapshots int
	if err := raw.QueryRow(`SELECT (SELECT COUNT(*) FROM entries), (SELECT COUNT(*) FROM entries_fts WHERE entries_fts MATCH 'alpha'),
		(SELECT COUNT(*) FROM snapshots)`).Scan(&entries, &fts, &snapshots); err != nil || entries != 2 || fts != 1 || snapshots != 1 {
		t.Fatalf("after prune: %d entries, %d fts hits, %d snapshots, %v", entries, fts, snapshots, err)
	}
	if _, err := raw.Exec(`INSERT INTO entries_fts(entries_fts) VALUES('integrity-check')`); err != nil {
		t.Fatalf("FTS index inconsistent after prune: %v", err)
	}
	if hits, err := db.Search(ctx, "alpha", "", 10); err != nil || len(hits) != 1 || hits[0].SnapshotID != s[4] {
		t.Fatalf("search after prune: %#v, %v", hits, err)
	}
	assertCatalogIntegrity(t, path)
}

func TestPruneKeepsProtectedSnapshotsAndBacksUp(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	path := filepath.Join(dir, "catalog.db")
	db := openCatalog(t, path)
	drive, err := db.CreateDrive(ctx, catalog.NewDrive{Name: "Guarded"})
	if err != nil {
		t.Fatal(err)
	}
	s := writeLedgerHistory(t, db, drive.ID)
	raw := openRaw(t, path)
	for _, statement := range []string{
		`INSERT INTO verify_runs(drive_id, snapshot_id, mount_path, status, started_at, updated_at) VALUES(?1, ?2, '/m', 'complete', 1, 1)`,
		`INSERT INTO restore_runs(drive_id, snapshot_id, mount_path, dest_path, status, started_at, updated_at) VALUES(?1, ?3, '/m', '/d', 'complete', 1, 1)`,
		`INSERT INTO drive_events(drive_id, kind, at, detail) VALUES(?1, 'retired', 1, json_object('old_snapshot', ?4))`,
	} {
		if _, err := raw.Exec(statement, drive.ID, s[0], s[1], s[2]); err != nil {
			t.Fatal(err)
		}
	}
	// A scan still in progress, then a later complete snapshot: that one
	// cannot be folded yet, so it is kept.
	if _, err := raw.Exec(`INSERT INTO snapshots(drive_id, source_path, status, hash_mode, started_at) VALUES(?, '/m', 'scanning', 'full', 1)`, drive.ID); err != nil {
		t.Fatal(err)
	}
	late := writeSnapshotRaw(t, raw, drive.ID, 1)
	newest := writeSnapshotRaw(t, raw, drive.ID, 2)

	// An earlier prune was interrupted after marking s[3] and deleting one
	// of its entries: the snapshot reads as failed, and this prune finishes it.
	if _, err := raw.Exec(`UPDATE snapshots SET status='failed', failure='pruned: coldshelf prune is deleting this snapshot' WHERE id=?`, s[3]); err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(`DELETE FROM entries WHERE snapshot_id=? AND kind='directory'`, s[3]); err != nil {
		t.Fatal(err)
	}

	options := catalog.PruneOptions{KeepLast: 1, Now: time.Now(), BackupPath: filepath.Join(dir, "before-prune.db")}
	plan, err := db.PlanPrune(ctx, drive.ID, options)
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Delete) != 2 || plan.Delete[0].ID != s[4] || plan.Delete[1].ID != s[3] || plan.Entries != 2+2 || plan.Delete[1].Reason != "finishes an interrupted prune" {
		t.Fatalf("plan deletes %#v, want snapshots %d and %d; keeps %#v", plan.Delete, s[4], s[3], plan.Keep)
	}
	reasons := map[int64]string{}
	for _, kept := range plan.Keep {
		reasons[kept.ID] = kept.Reason
	}
	want := map[int64]string{
		newest: "latest snapshot of the drive", late: "not folded into the ledger: snapshot " + strconv.FormatInt(late-1, 10) + " is still scanning",
		s[0]: "referenced by a verify run", s[1]: "referenced by a restore run", s[2]: "referenced by a migration retirement",
	}
	for id, reason := range want {
		if reasons[id] != reason {
			t.Errorf("snapshot %d kept for %q, want %q", id, reasons[id], reason)
		}
	}
	// The dry run wrote nothing: no fold, no backup, no deletion.
	var ledger, snapshots int
	if err := raw.QueryRow(`SELECT (SELECT COUNT(*) FROM fixity_ledger), (SELECT COUNT(*) FROM snapshots)`).Scan(&ledger, &snapshots); err != nil || ledger != 0 || snapshots != 8 {
		t.Fatalf("dry run wrote: %d ledger rows, %d snapshots, %v", ledger, snapshots, err)
	}
	if _, err := os.Stat(options.BackupPath); !os.IsNotExist(err) {
		t.Fatalf("dry run wrote a backup: %v", err)
	}

	result, err := db.Prune(ctx, drive.ID, options)
	if err != nil {
		t.Fatal(err)
	}
	if result.DeletedSnapshots != 2 || result.DeletedEntries != 4 || result.Backup == nil || result.Fold.BlockedBy != late-1 {
		t.Fatalf("prune = %#v", result)
	}
	if _, err := catalog.VerifyBackup(ctx, options.BackupPath); err != nil {
		t.Fatalf("backup: %v", err)
	}
	// The backup still has the deleted snapshot; it is never overwritten.
	if _, err := db.Prune(ctx, drive.ID, options); err != nil {
		t.Fatalf("a prune with nothing to delete needs no backup: %v", err)
	}
	if err := raw.QueryRow(`SELECT COUNT(*) FROM snapshots`).Scan(&snapshots); err != nil || snapshots != 6 {
		t.Fatalf("snapshots after prune: %d, %v", snapshots, err)
	}
	assertCatalogIntegrity(t, path)
}

// writeSnapshotRaw adds a complete snapshot with one file, as the drive's
// latest, without the snapshot writer (which would supersede a scan).
func writeSnapshotRaw(t *testing.T, raw *sql.DB, driveID string, n int64) int64 {
	t.Helper()
	result, err := raw.Exec(`INSERT INTO snapshots(drive_id, source_path, status, hash_mode, file_count, started_at, completed_at)
		VALUES(?, '/m', 'complete', 'full', 1, ?, ?)`, driveID, 100+n, 100+n)
	if err != nil {
		t.Fatal(err)
	}
	id, _ := result.LastInsertId()
	if _, err := raw.Exec(`INSERT INTO entries(snapshot_id, path, name, extension, kind, size, modified_at, hash)
		VALUES(?, 'docs/alpha.txt', 'alpha.txt', 'txt', 'file', 3, 30, 'sha256:a3')`, id); err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(`UPDATE drives SET latest_snapshot_id=? WHERE id=?`, id, driveID); err != nil {
		t.Fatal(err)
	}
	return id
}

func TestOpenMigratesPreservationVersionEightCatalogToFixityLedger(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "preservation-v8.db")
	createSchemaFixture(t, path, "preservation-v8.sql")

	db := openCatalog(t, path)
	if got := metadataValue(t, path, "preservation_schema_version"); got != "10" {
		t.Fatalf("preservation_schema_version = %q, want 10", got)
	}
	if got := metadataValue(t, path, "schema_version"); got != "2" {
		t.Fatalf("schema_version = %q, want upstream 2 untouched", got)
	}
	raw := openRaw(t, path)
	var tables int
	if err := raw.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE name IN ('pruned_imports','fixity_skipped')`).Scan(&tables); err != nil || tables != 2 {
		t.Fatalf("v9 tables = %d, %v", tables, err)
	}
	var kept int
	if err := raw.QueryRow(`SELECT (SELECT COUNT(*) FROM verify_runs) + (SELECT COUNT(*) FROM verify_run_orders)
		+ (SELECT COUNT(*) FROM restore_runs) + (SELECT COUNT(*) FROM projects)`).Scan(&kept); err != nil || kept != 5 {
		t.Fatalf("v8 rows lost: %d, %v", kept, err)
	}
	drive, err := db.ResolveDrive(ctx, "Upstream")
	if err != nil {
		t.Fatal(err)
	}
	fold, err := db.BuildLedger(ctx, drive.ID)
	if err != nil || fold.SnapshotsFolded != 1 || fold.LedgerRows != 1 {
		t.Fatalf("fold = %#v, %v", fold, err)
	}
	runs, err := db.History(ctx, drive.ID, "upstream.txt")
	if err != nil || len(runs) != 1 || runs[0].FirstSnapshotID != 1 || runs[0].LastSeen.Unix() != 110 {
		t.Fatalf("history = %#v, %v", runs, err)
	}
	result, err := db.Prune(ctx, drive.ID, catalog.PruneOptions{KeepLast: 1, Now: time.Now()})
	if err != nil || result.DeletedSnapshots != 0 || result.Backup != nil {
		t.Fatalf("the only complete snapshot was pruned: %#v, %v", result, err)
	}
	assertCatalogIntegrity(t, path)
}

var (
	h1 = "sha256:" + strings.Repeat("a", 64)
	h2 = "sha256:" + strings.Repeat("b", 64)
)

func alphaSnapshot(hash string, mtime int64) []catalog.Entry {
	return []catalog.Entry{ledgerDir, ledgerFile("alpha.txt", hash, mtime)}
}

func TestReimportAfterPruneDoesNotResurrectSnapshot(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	sourcePath := filepath.Join(t.TempDir(), "source.db")
	source := openCatalog(t, sourcePath)
	drive, err := source.CreateDrive(ctx, catalog.NewDrive{Name: "Synced"})
	if err != nil {
		t.Fatal(err)
	}
	writeSnapshot(t, source, drive.ID, alphaSnapshot(h1, 10))
	writeSnapshot(t, source, drive.ID, alphaSnapshot(h2, 20))
	if err := source.Close(); err != nil {
		t.Fatal(err)
	}
	targetPath := filepath.Join(t.TempDir(), "target.db")
	target := openCatalog(t, targetPath)
	if r, err := target.ImportCatalog(ctx, sourcePath, catalog.ImportCatalogOptions{TrustFullHashes: true}); err != nil || r.SnapshotsImported != 2 {
		t.Fatalf("import = %#v, %v", r, err)
	}
	if r, err := target.Prune(ctx, drive.ID, catalog.PruneOptions{KeepLast: 1, NoBackup: true, Now: time.Now()}); err != nil || r.DeletedSnapshots != 1 {
		t.Fatalf("prune = %#v, %v", r, err)
	}
	again, err := target.ImportCatalog(ctx, sourcePath, catalog.ImportCatalogOptions{TrustFullHashes: true})
	if err != nil || again.SnapshotsImported != 0 || again.SnapshotsPreviouslyPruned != 1 || again.SnapshotsSkipped != 1 {
		t.Fatalf("re-import = %#v, %v", again, err)
	}
	if _, err := target.BuildLedger(ctx, drive.ID); err != nil {
		t.Fatal(err)
	}
	got := spans(t, target, drive.ID, "docs/alpha.txt")
	if len(got) != 2 || got[0].hash != h1 || got[1].hash != h2 {
		t.Fatalf("history = %v, want a1 then a2 with no revert", got)
	}
}

func TestLedgerSkipsOutOfOrderSnapshot(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "catalog.db")
	db := openCatalog(t, path)
	drive, err := db.CreateDrive(ctx, catalog.NewDrive{Name: "Late"})
	if err != nil {
		t.Fatal(err)
	}
	writeSnapshot(t, db, drive.ID, alphaSnapshot(h1, 10))
	newest := writeSnapshot(t, db, drive.ID, alphaSnapshot(h2, 20))
	if _, err := db.BuildLedger(ctx, drive.ID); err != nil {
		t.Fatal(err)
	}
	// An older scan that is only imported now gets the highest id.
	late := writeSnapshot(t, db, drive.ID, alphaSnapshot(h1, 10))
	if _, err := openRaw(t, path).Exec(`UPDATE snapshots SET completed_at=completed_at-1000 WHERE id=?`, late.ID); err != nil {
		t.Fatal(err)
	}
	fold, err := db.BuildLedger(ctx, drive.ID)
	if err != nil || fold.SnapshotsFolded != 0 || !reflect.DeepEqual(fold.OutOfOrder, []int64{late.ID}) || fold.FoldedThrough != newest.ID {
		t.Fatalf("fold = %#v, %v", fold, err)
	}
	if got := spans(t, db, drive.ID, "docs/alpha.txt"); len(got) != 2 || got[1].hash != h2 {
		t.Fatalf("history = %v, want no revert to a1", got)
	}
	if again, err := db.BuildLedger(ctx, drive.ID); err != nil || len(again.OutOfOrder) != 1 {
		t.Fatalf("second build = %#v, %v", again, err)
	}
	plan, err := db.PlanPrune(ctx, drive.ID, catalog.PruneOptions{KeepLast: 1})
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range plan.Delete {
		if item.ID == late.ID {
			t.Fatalf("prune would delete the out-of-order snapshot: %#v", plan)
		}
	}
}
