package catalog_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/CAOShurong/coldshelf/internal/catalog"
)

func scanErrorRows(t *testing.T, path string, snapshotID int64) []catalog.ScanError {
	t.Helper()
	rows, err := openRaw(t, path).Query(`SELECT path, op, message FROM scan_errors WHERE snapshot_id=? ORDER BY path, op`, snapshotID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []catalog.ScanError
	for rows.Next() {
		var item catalog.ScanError
		if err := rows.Scan(&item.Path, &item.Op, &item.Message); err != nil {
			t.Fatal(err)
		}
		out = append(out, item)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func metadataValue(t *testing.T, path, key string) string {
	t.Helper()
	var value string
	if err := openRaw(t, path).QueryRow(`SELECT value FROM metadata WHERE key=?`, key).Scan(&value); err != nil {
		t.Fatalf("read metadata %s: %v", key, err)
	}
	return value
}

func TestCompletedScanStoresErrorsOnceAndCountsAll(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "catalog.db")
	db := openCatalog(t, path)
	drive, err := db.CreateDrive(ctx, catalog.NewDrive{Name: "Errors"})
	if err != nil {
		t.Fatal(err)
	}
	writer, err := db.StartSnapshot(ctx, drive.ID, "/mnt/errors", "full")
	if err != nil {
		t.Fatal(err)
	}
	if err := writer.Add(catalog.Entry{Path: "bad.bin", Name: "bad.bin", Kind: "file", Size: 1}); err != nil {
		t.Fatal(err)
	}
	denied := errors.New("open for hashing: permission denied")
	writer.AddError("bad.bin", "hash", denied)
	writer.AddError("bad.bin", "hash", denied) // duplicate (path, op): stored once
	writer.AddError("bad.bin", "stat", denied) // same path, other op: stored
	writer.AddError("", "walk", errors.New("root listing failed"))
	snapshot, err := writer.Complete()
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.Status != "complete" || snapshot.ErrorCount != 4 {
		t.Fatalf("snapshot = %#v, want complete with error_count 4", snapshot)
	}
	want := []catalog.ScanError{
		{Path: "", Op: "walk", Message: "root listing failed"},
		{Path: "bad.bin", Op: "hash", Message: denied.Error()},
		{Path: "bad.bin", Op: "stat", Message: denied.Error()},
	}
	if got := scanErrorRows(t, path, snapshot.ID); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("scan_errors = %#v, want %#v", got, want)
	}

	report, err := db.SnapshotErrors(ctx, snapshot.ID, 2)
	if err != nil {
		t.Fatal(err)
	}
	if report.Status != "complete" || report.ErrorCount != 4 || report.Stored != 3 || len(report.Errors) != 2 || report.Errors[0].Op != "walk" {
		t.Fatalf("unexpected report: %#v", report)
	}
	if _, err := db.SnapshotErrors(ctx, snapshot.ID+100, 10); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("missing snapshot: %v", err)
	}
}

func TestScanErrorsRespectStorageCap(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "catalog.db")
	db := openCatalog(t, path)
	drive, err := db.CreateDrive(ctx, catalog.NewDrive{Name: "Dying"})
	if err != nil {
		t.Fatal(err)
	}
	writer, err := db.StartSnapshot(ctx, drive.ID, "/mnt/dying", "full")
	if err != nil {
		t.Fatal(err)
	}
	total := catalog.MaxStoredScanErrors + 25
	for i := 0; i < total; i++ {
		writer.AddError(fmt.Sprintf("f%06d", i), "hash", errors.New("input/output error"))
	}
	writer.AddError("x", "read", errors.New("unknown op is counted, never stored"))
	snapshot, err := writer.Complete()
	if err != nil {
		t.Fatal(err)
	}
	report, err := db.SnapshotErrors(ctx, snapshot.ID, 1)
	if err != nil {
		t.Fatal(err)
	}
	if report.ErrorCount != int64(total+1) || report.Stored != catalog.MaxStoredScanErrors {
		t.Fatalf("error_count=%d stored=%d, want %d and %d", report.ErrorCount, report.Stored, total+1, catalog.MaxStoredScanErrors)
	}
}

func TestFailedScanKeepsItsErrors(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "catalog.db")
	db := openCatalog(t, path)
	drive, err := db.CreateDrive(ctx, catalog.NewDrive{Name: "Unplugged"})
	if err != nil {
		t.Fatal(err)
	}
	writer, err := db.StartSnapshot(ctx, drive.ID, "/mnt/unplugged", "none")
	if err != nil {
		t.Fatal(err)
	}
	if err := writer.Add(catalog.Entry{Path: "a.txt", Name: "a.txt", Kind: "file"}); err != nil {
		t.Fatal(err)
	}
	writer.AddError("b.txt", "stat", errors.New("lstat b.txt: no such device"))
	if err := writer.Fail(errors.New("scan root is no longer available")); err != nil {
		t.Fatal(err)
	}
	report, err := db.SnapshotErrors(ctx, writer.ID(), 10)
	if err != nil {
		t.Fatal(err)
	}
	if report.Status != "failed" || report.Failure != "scan root is no longer available" || report.ErrorCount != 1 || report.Stored != 1 || report.Errors[0].Path != "b.txt" {
		t.Fatalf("failed scan lost its errors: %#v", report)
	}
	if hits, err := db.Search(ctx, "a", "", 10); err != nil || len(hits) != 0 {
		t.Fatalf("failed scan entries leaked: %#v, %v", hits, err)
	}
}

func TestOpenForkCatalogWhileScanHoldsWriteLock(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "catalog.db")
	scanner := openCatalog(t, path)
	if got := metadataValue(t, path, "preservation_schema_version"); got != "11" {
		t.Fatalf("preservation_schema_version = %q, want 11", got)
	}
	drive, err := scanner.CreateDrive(ctx, catalog.NewDrive{Name: "Busy fork"})
	if err != nil {
		t.Fatal(err)
	}
	writer, err := scanner.StartSnapshot(ctx, drive.ID, "/mnt/busy", "full")
	if err != nil {
		t.Fatal(err)
	}
	// The first Add takes the write lock for the whole scan.
	if err := writer.Add(catalog.Entry{Path: "held.txt", Name: "held.txt", Kind: "file"}); err != nil {
		t.Fatal(err)
	}
	writer.AddError("held.txt", "hash", errors.New("denied"))

	started := time.Now()
	reader, err := catalog.Open(path)
	if err != nil {
		t.Fatalf("open fork catalog during scan: %v", err)
	}
	if elapsed := time.Since(started); elapsed > 2*time.Second {
		t.Fatalf("open during scan took %v", elapsed)
	}
	if report, err := reader.SnapshotErrors(ctx, writer.ID(), 10); err != nil || report.Status != "scanning" || report.Stored != 0 {
		t.Fatalf("errors of a running scan: %#v, %v", report, err)
	}
	if err := reader.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := writer.Complete(); err != nil {
		t.Fatal(err)
	}
	if got := scanErrorRows(t, path, writer.ID()); len(got) != 1 {
		t.Fatalf("scan_errors after complete = %#v", got)
	}
}

func createSchemaFixture(t *testing.T, database, name string) {
	t.Helper()
	schema, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	raw, err := sql.Open("sqlite", database)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	if _, err := raw.Exec(string(schema)); err != nil {
		t.Fatal(err)
	}
}

func assertCatalogIntegrity(t *testing.T, path string) {
	t.Helper()
	raw := openRaw(t, path)
	var integrity string
	if err := raw.QueryRow(`PRAGMA integrity_check`).Scan(&integrity); err != nil || integrity != "ok" {
		t.Fatalf("integrity_check = %q, %v", integrity, err)
	}
	rows, err := raw.Query(`PRAGMA foreign_key_check`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	if rows.Next() {
		t.Fatal("foreign_key_check reported a violation")
	}
}

func TestOpenUpstreamVersionTwoCatalogAddsForkTables(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "schema-v2.db")
	createSchemaFixture(t, path, "schema-v2.sql")

	db := openCatalog(t, path)
	if got := metadataValue(t, path, "schema_version"); got != "2" {
		t.Fatalf("schema_version = %q, want upstream 2 untouched", got)
	}
	if got := metadataValue(t, path, "preservation_schema_version"); got != "11" {
		t.Fatalf("preservation_schema_version = %q, want 11", got)
	}
	drives, err := db.ListDrives(ctx)
	if err != nil || len(drives) != 1 || drives[0].Name != "Upstream" || drives[0].FileCount != 1 {
		t.Fatalf("upstream data changed: %#v, %v", drives, err)
	}
	hits, err := db.Search(ctx, "upstream", "", 10)
	if err != nil || len(hits) != 1 || !strings.HasPrefix(hits[0].Hash, "sha256:") {
		t.Fatalf("upstream entry not searchable: %#v, %v", hits, err)
	}
	// Errors counted before per-path tracking stay counted, with no paths.
	report, err := db.SnapshotErrors(ctx, *drives[0].LatestSnapshotID, 10)
	if err != nil || report.ErrorCount != 2 || report.Stored != 0 || len(report.Errors) != 0 {
		t.Fatalf("pre-fork snapshot errors: %#v, %v", report, err)
	}
	assertCatalogIntegrity(t, path)
}

func TestOpenRejectsNewerPreservationSchemaWithoutChangingDatabase(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "future-fork.db")
	db, err := catalog.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(`PRAGMA journal_mode=DELETE`); err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(`UPDATE metadata SET value='99' WHERE key='preservation_schema_version'`); err != nil {
		t.Fatal(err)
	}
	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}
	before := fileSHA256(t, path)
	if opened, err := catalog.Open(path); err == nil || !strings.Contains(err.Error(), "newer than supported") {
		if opened != nil {
			opened.Close()
		}
		t.Fatalf("newer preservation schema was not rejected: %v", err)
	}
	if opened, err := catalog.OpenImportTarget(path); err == nil {
		opened.Close()
		t.Fatal("import target with a newer preservation schema was accepted")
	}
	if _, _, err := catalog.OpenImportPreview(path); err == nil {
		t.Fatal("import preview with a newer preservation schema was accepted")
	}
	if after := fileSHA256(t, path); after != before {
		t.Fatalf("rejection changed database bytes: %s -> %s", before, after)
	}
	assertNoSQLiteSidecars(t, path)
}

func TestImportForkCatalogIntoForkCatalogSkipsSourceForkTables(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	sourcePath := filepath.Join(t.TempDir(), "source.db")
	source, err := catalog.Open(sourcePath)
	if err != nil {
		t.Fatal(err)
	}
	drive, err := source.CreateDrive(ctx, catalog.NewDrive{Name: "Fork source"})
	if err != nil {
		t.Fatal(err)
	}
	writer, err := source.StartSnapshot(ctx, drive.ID, "/mnt/source", "full")
	if err != nil {
		t.Fatal(err)
	}
	if err := writer.Add(catalog.Entry{Path: "kept.txt", Name: "kept.txt", Kind: "file", Size: 4}); err != nil {
		t.Fatal(err)
	}
	writer.AddError("lost.txt", "hash", errors.New("denied"))
	if _, err := writer.Complete(); err != nil {
		t.Fatal(err)
	}
	if err := source.Close(); err != nil {
		t.Fatal(err)
	}

	targetPath := filepath.Join(t.TempDir(), "target.db")
	target := openCatalog(t, targetPath)
	result, err := target.ImportCatalog(ctx, sourcePath, catalog.ImportCatalogOptions{})
	if err != nil || result.SnapshotsImported != 1 || result.EntriesImported != 1 {
		t.Fatalf("fork-to-fork import: %#v, %v", result, err)
	}
	var stored int
	if err := openRaw(t, targetPath).QueryRow(`SELECT COUNT(*) FROM scan_errors`).Scan(&stored); err != nil || stored != 0 {
		t.Fatalf("source scan_errors were copied: %d, %v", stored, err)
	}
	snapshots, err := target.ListSnapshots(ctx, drive.ID)
	if err != nil || len(snapshots) != 1 || snapshots[0].ErrorCount != 1 {
		t.Fatalf("imported snapshot: %#v, %v", snapshots, err)
	}
	assertCatalogIntegrity(t, targetPath)
}

func TestImportMigratesUpstreamTargetInsideItsTransaction(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	sourcePath := filepath.Join(t.TempDir(), "source.db")
	source, err := catalog.Open(sourcePath)
	if err != nil {
		t.Fatal(err)
	}
	drive, err := source.CreateDrive(ctx, catalog.NewDrive{Name: "Into upstream"})
	if err != nil {
		t.Fatal(err)
	}
	writeSnapshot(t, source, drive.ID, []catalog.Entry{{Path: "one.txt", Name: "one.txt", Kind: "file", Size: 1}})
	if err := source.Close(); err != nil {
		t.Fatal(err)
	}

	targetPath := filepath.Join(t.TempDir(), "upstream-target.db")
	createSchemaFixture(t, targetPath, "schema-v2.sql")
	target, err := catalog.OpenImportTarget(targetPath)
	if err != nil {
		t.Fatal(err)
	}
	defer target.Close()
	if _, err := target.ImportCatalog(ctx, sourcePath, catalog.ImportCatalogOptions{}); err != nil {
		t.Fatal(err)
	}
	if got := metadataValue(t, targetPath, "preservation_schema_version"); got != "11" {
		t.Fatalf("preservation_schema_version = %q, want 10 after import", got)
	}
	if got := metadataValue(t, targetPath, "schema_version"); got != "2" {
		t.Fatalf("schema_version = %q, want 2", got)
	}
	assertCatalogIntegrity(t, targetPath)
}
