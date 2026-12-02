package catalog_test

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/CAOShurong/coldshelf/internal/catalog"
)

func TestOpenMigratesPreservationVersionSevenCatalogToReadOrders(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "preservation-v7.db")
	createSchemaFixture(t, path, "preservation-v7.sql")

	db := openCatalog(t, path)
	if got := metadataValue(t, path, "preservation_schema_version"); got != "10" {
		t.Fatalf("preservation_schema_version = %q, want 10", got)
	}
	if got := metadataValue(t, path, "schema_version"); got != "2" {
		t.Fatalf("schema_version = %q, want upstream 2 untouched", got)
	}
	raw := openRaw(t, path)
	var kept int
	if err := raw.QueryRow(`SELECT (SELECT COUNT(*) FROM verify_runs) + (SELECT COUNT(*) FROM restore_runs)
		+ (SELECT COUNT(*) FROM projects) + (SELECT COUNT(*) FROM project_roots)`).Scan(&kept); err != nil || kept != 4 {
		t.Fatalf("v7 rows lost: %d, %v", kept, err)
	}
	// Runs from before v8 read in path order.
	old, err := db.GetVerifyRun(ctx, 1)
	if err != nil || old.ReadOrder != "path" {
		t.Fatalf("old verify run: %#v, %v", old, err)
	}
	oldRestore, err := db.GetRestoreRun(ctx, 1)
	if err != nil || oldRestore.ReadOrder != "path" {
		t.Fatalf("old restore run: %#v, %v", oldRestore, err)
	}

	drive, err := db.ResolveDrive(ctx, "Upstream")
	if err != nil {
		t.Fatal(err)
	}
	tape, err := db.StartVerifyRunInOrder(ctx, drive.ID, 1, "/mnt/tape", "tape")
	if err != nil || tape.ReadOrder != "tape" {
		t.Fatalf("tape verify run: %#v, %v", tape, err)
	}
	if runs, err := db.ListVerifyRuns(ctx, drive.ID, 10); err != nil || len(runs) != 2 || runs[0].ReadOrder != "tape" || runs[1].ReadOrder != "path" {
		t.Fatalf("listed orders: %#v, %v", runs, err)
	}
	if _, err := raw.Exec(`UPDATE verify_runs SET status='complete' WHERE id=?`, tape.ID); err != nil {
		t.Fatal(err)
	}
	restoreRun, err := db.StartRestoreRun(ctx, catalog.RestoreRun{DriveID: drive.ID, SnapshotID: 1, MountPath: "/mnt/tape", DestPath: "/srv/new", ReadOrder: "tape"})
	if err != nil || restoreRun.ReadOrder != "tape" {
		t.Fatalf("tape restore run: %#v, %v", restoreRun, err)
	}
	if _, err := raw.Exec(`INSERT INTO verify_run_orders(run_id, read_order) VALUES(1, 'random')`); err == nil {
		t.Fatal("an unknown read order was accepted by the schema")
	}
	// Path order stores no row: a restore without an order adds nothing.
	var rows int
	if err := raw.QueryRow(`SELECT (SELECT COUNT(*) FROM verify_run_orders) + (SELECT COUNT(*) FROM restore_run_orders)`).Scan(&rows); err != nil || rows != 2 {
		t.Fatalf("order rows: %d, %v", rows, err)
	}
	// What an upstream v2 binary reads is untouched and consistent.
	var drives, entries int
	if err := raw.QueryRow(`SELECT (SELECT COUNT(*) FROM drives), (SELECT COUNT(*) FROM entries)`).Scan(&drives, &entries); err != nil || drives != 1 || entries != 1 {
		t.Fatalf("upstream tables: %d drives, %d entries, %v", drives, entries, err)
	}
	assertCatalogIntegrity(t, path)
}
