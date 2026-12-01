package catalog_test

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/CAOShurong/coldshelf/internal/catalog"
)

func TestOpenMigratesPreservationVersionOneCatalog(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "preservation-v1.db")
	db, err := catalog.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	drive, err := db.CreateDrive(ctx, catalog.NewDrive{Name: "Before verify"})
	if err != nil {
		t.Fatal(err)
	}
	writer, err := db.StartSnapshot(ctx, drive.ID, "/mnt/v1", "full")
	if err != nil {
		t.Fatal(err)
	}
	writer.AddError("old.txt", "hash", errors.New("denied"))
	snapshot, err := writer.Complete()
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	// Reduce it to exactly what a preservation-v1 binary wrote.
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(`DROP TABLE verify_results; DROP TABLE verify_runs;
		UPDATE metadata SET value='1' WHERE key='preservation_schema_version'`); err != nil {
		t.Fatal(err)
	}
	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}

	migrated := openCatalog(t, path)
	if got := metadataValue(t, path, "preservation_schema_version"); got != "3" {
		t.Fatalf("preservation_schema_version = %q, want 3", got)
	}
	if got := metadataValue(t, path, "schema_version"); got != "2" {
		t.Fatalf("schema_version = %q, want upstream 2 untouched", got)
	}
	if report, err := migrated.SnapshotErrors(ctx, snapshot.ID, 10); err != nil || report.Stored != 1 {
		t.Fatalf("v1 scan errors lost: %#v, %v", report, err)
	}
	if _, err := migrated.StartVerifyRun(ctx, drive.ID, snapshot.ID, "/mnt/v1"); err != nil {
		t.Fatalf("verify tables unusable after migration: %v", err)
	}
	assertCatalogIntegrity(t, path)
}

func TestPreEpochModificationTimesRoundTrip(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := openCatalog(t, filepath.Join(t.TempDir(), "catalog.db"))
	drive, err := db.CreateDrive(ctx, catalog.NewDrive{Name: "Old scans"})
	if err != nil {
		t.Fatal(err)
	}
	old := time.Date(1965, time.March, 1, 12, 0, 0, 0, time.UTC)
	snapshot := writeSnapshot(t, db, drive.ID, []catalog.Entry{{Path: "1965.tif", Name: "1965.tif", Kind: "file", Size: 1, ModifiedAt: old}})
	listed, err := db.ListEntries(ctx, snapshot.ID, "", 10, 0)
	if err != nil || len(listed) != 1 || !listed[0].ModifiedAt.Equal(old) {
		t.Fatalf("ListEntries lost a pre-1970 mtime: %#v, %v", listed, err)
	}
	files, err := db.VerifyFiles(ctx, snapshot.ID, "", 10)
	if err != nil || len(files) != 1 || !files[0].ModifiedAt.Equal(old) {
		t.Fatalf("VerifyFiles lost a pre-1970 mtime: %#v, %v", files, err)
	}
}

func TestStartingAVerifyRunInterruptsTheRunningOne(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := openCatalog(t, filepath.Join(t.TempDir(), "catalog.db"))
	drive, err := db.CreateDrive(ctx, catalog.NewDrive{Name: "Twice"})
	if err != nil {
		t.Fatal(err)
	}
	snapshot := writeSnapshot(t, db, drive.ID, []catalog.Entry{{Path: "a", Name: "a", Kind: "file"}})
	first, err := db.StartVerifyRun(ctx, drive.ID, snapshot.ID, "/mnt/a")
	if err != nil {
		t.Fatal(err)
	}
	second, err := db.StartVerifyRun(ctx, drive.ID, snapshot.ID, "/mnt/a")
	if err != nil {
		t.Fatal(err)
	}
	runs, err := db.ListVerifyRuns(ctx, drive.ID, 10)
	if err != nil || len(runs) != 2 || runs[0].ID != second.ID || runs[0].Status != "running" || runs[1].Status != "interrupted" {
		t.Fatalf("runs: %#v, %v", runs, err)
	}
	// The interrupted run can no longer write progress over the new one.
	first.FilesOK = 99
	if err := db.SaveVerifyProgress(ctx, first, nil); err == nil {
		t.Fatal("an interrupted run accepted progress")
	}
	if resumable, err := db.ResumableVerifyRun(ctx, drive.ID); err != nil || resumable.ID != second.ID {
		t.Fatalf("resumable run: %#v, %v", resumable, err)
	}
}
