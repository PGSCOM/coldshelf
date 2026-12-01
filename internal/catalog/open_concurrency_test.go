package catalog_test

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"github.com/CAOShurong/coldshelf/internal/catalog"
)

func openCatalog(t *testing.T, path string) *catalog.Catalog {
	t.Helper()
	db, err := catalog.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func openRaw(t *testing.T, path string) *sql.DB {
	t.Helper()
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { raw.Close() })
	return raw
}

func insertStaleScan(t *testing.T, path, driveID string) int64 {
	t.Helper()
	result, err := openRaw(t, path).Exec(`INSERT INTO snapshots(drive_id, source_path, status, hash_mode, started_at)
		VALUES(?, '/mnt/stale', 'scanning', 'none', ?)`, driveID, time.Now().Add(-25*time.Hour).Unix())
	if err != nil {
		t.Fatal(err)
	}
	id, err := result.LastInsertId()
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func snapshotStatus(t *testing.T, path string, id int64) string {
	t.Helper()
	var status string
	if err := openRaw(t, path).QueryRow(`SELECT status FROM snapshots WHERE id=?`, id).Scan(&status); err != nil {
		t.Fatal(err)
	}
	return status
}

func TestOpenWhileScanInProgress(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "catalog.db")
	scanner := openCatalog(t, path)
	drive, err := scanner.CreateDrive(ctx, catalog.NewDrive{Name: "Busy"})
	if err != nil {
		t.Fatal(err)
	}
	writer, err := scanner.StartSnapshot(ctx, drive.ID, "/mnt/busy", "none")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"alpha.txt", "beta.txt", "gamma.txt"} {
		if err := writer.Add(catalog.Entry{Path: name, Name: name, Extension: "txt", Kind: "file", Size: 1}); err != nil {
			t.Fatal(err)
		}
	}

	started := time.Now()
	reader, err := catalog.Open(path)
	if err != nil {
		t.Fatalf("open during scan: %v", err)
	}
	if elapsed := time.Since(started); elapsed > 2*time.Second {
		t.Fatalf("open during scan took %v", elapsed)
	}
	drives, err := reader.ListDrives(ctx)
	if err != nil || len(drives) != 1 {
		t.Fatalf("ListDrives during scan: %d drives, %v", len(drives), err)
	}
	hits, err := reader.Search(ctx, "alpha", "", 10)
	if err != nil {
		t.Fatalf("Search during scan: %v", err)
	}
	if len(hits) != 0 {
		t.Fatalf("Search saw %d uncommitted entries", len(hits))
	}
	if err := reader.Close(); err != nil {
		t.Fatal(err)
	}

	if _, err := writer.Complete(); err != nil {
		t.Fatalf("complete after concurrent open: %v", err)
	}
	hits, err = openCatalog(t, path).Search(ctx, "alpha", "", 10)
	if err != nil || len(hits) != 1 {
		t.Fatalf("Search after complete: %d hits, %v", len(hits), err)
	}
}

func TestOpenFreshCatalogRecordsSchemaVersion(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "fresh.db")
	openCatalog(t, path)
	var version string
	if err := openRaw(t, path).QueryRow(`SELECT value FROM metadata WHERE key='schema_version'`).Scan(&version); err != nil {
		t.Fatal(err)
	}
	if version != "2" {
		t.Fatalf("schema_version = %q, want 2", version)
	}
}

func TestOpenRecoversStaleScan(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "stale.db")
	db, err := catalog.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	drive, err := db.CreateDrive(context.Background(), catalog.NewDrive{Name: "Stale"})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	id := insertStaleScan(t, path, drive.ID)
	openCatalog(t, path)
	if status := snapshotStatus(t, path, id); status != "failed" {
		t.Fatalf("stale scan status = %q, want failed", status)
	}
}

func TestOpenSkipsStaleRecoveryWhileBusy(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "stale-busy.db")
	scanner := openCatalog(t, path)
	drive, err := scanner.CreateDrive(ctx, catalog.NewDrive{Name: "Stale busy"})
	if err != nil {
		t.Fatal(err)
	}
	id := insertStaleScan(t, path, drive.ID)
	release := holdWriteLock(t, path)

	reader, err := catalog.Open(path)
	if err != nil {
		t.Fatalf("open with stale scan during scan: %v", err)
	}
	reader.Close()
	if status := snapshotStatus(t, path, id); status != "scanning" {
		t.Fatalf("stale scan status while busy = %q, want scanning", status)
	}

	release()
	openCatalog(t, path)
	if status := snapshotStatus(t, path, id); status != "failed" {
		t.Fatalf("stale scan status after scan = %q, want failed", status)
	}
}

// holdWriteLock takes the catalog's write lock in another connection, as a
// writer in another process does, until release is called.
func holdWriteLock(t *testing.T, path string) (release func()) {
	t.Helper()
	ctx := context.Background()
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	conn, err := raw.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		t.Fatal(err)
	}
	released := false
	release = func() {
		if !released {
			released = true
			conn.ExecContext(ctx, "ROLLBACK")
			conn.Close()
			raw.Close()
		}
	}
	t.Cleanup(release)
	return release
}
