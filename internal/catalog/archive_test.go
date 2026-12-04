package catalog_test

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/CAOShurong/coldshelf/internal/catalog"
)

func zipEntry(path string) catalog.Entry {
	return catalog.Entry{Path: path, Name: path, Extension: "zip", Kind: "file", Size: 10}
}

func members(container string, names ...string) []catalog.ArchiveMember {
	out := []catalog.ArchiveMember{}
	for _, name := range names {
		out = append(out, catalog.ArchiveMember{ContainerPath: container, MemberPath: name, Size: 5, ModifiedAt: time.Unix(1000, 0), CRC32: 0xdeadbeef})
	}
	return out
}

func TestOpenMigratesPreservationVersionNineCatalogToArchives(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "preservation-v9.db")
	createSchemaFixture(t, path, "preservation-v9.sql")

	db := openCatalog(t, path)
	if got := metadataValue(t, path, "preservation_schema_version"); got != "11" {
		t.Fatalf("preservation_schema_version = %q, want 11", got)
	}
	if got := metadataValue(t, path, "schema_version"); got != "2" {
		t.Fatalf("schema_version = %q, want upstream 2 untouched", got)
	}
	raw := openRaw(t, path)
	var kept int
	if err := raw.QueryRow(`SELECT (SELECT COUNT(*) FROM scan_errors WHERE op='hash') + (SELECT COUNT(*) FROM pruned_imports)
		+ (SELECT COUNT(*) FROM verify_runs) + (SELECT COUNT(*) FROM archive_members)`).Scan(&kept); err != nil || kept != 4 {
		t.Fatalf("v9 rows lost: %d, %v", kept, err)
	}
	// The rebuilt scan_errors table accepts the new operation.
	if _, err := raw.Exec(`INSERT INTO scan_errors(snapshot_id, path, op, message) VALUES(1, 'a.zip', 'archive', 'corrupt')`); err != nil {
		t.Fatalf("archive op rejected after migration: %v", err)
	}
	drive, err := db.ResolveDrive(ctx, "Upstream")
	if err != nil {
		t.Fatal(err)
	}
	writeSnapshotMembers(t, db, drive.ID, catalog.ScanOptions{IndexArchives: true}, map[string][]catalog.ArchiveMember{"a.zip": members("a.zip", "inner/report.txt")})
	hits, err := db.SearchArchiveMembers(ctx, "report", drive.ID, 10)
	if err != nil || len(hits) != 1 || hits[0].ContainerPath != "a.zip" || hits[0].MemberPath != "inner/report.txt" || hits[0].CRC32 != 0xdeadbeef {
		t.Fatalf("hits = %#v, %v", hits, err)
	}
	assertCatalogIntegrity(t, path)
}

func writeSnapshotMembers(t *testing.T, db *catalog.Catalog, driveID string, options catalog.ScanOptions, containers map[string][]catalog.ArchiveMember) catalog.Snapshot {
	t.Helper()
	w, err := db.StartScan(context.Background(), driveID, "/mounted", options)
	if err != nil {
		t.Fatal(err)
	}
	for container, list := range containers {
		if err := w.AddWithMembers(zipEntry(container), list); err != nil {
			t.Fatal(err)
		}
	}
	snapshot, err := w.Complete()
	if err != nil {
		t.Fatal(err)
	}
	return snapshot
}

func TestArchiveMembersResumeWithTheirContainer(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "catalog.db")
	db := openCatalog(t, path)
	drive := newDrive(t, db, "Box")
	options := catalog.ScanOptions{IndexArchives: true, BatchRows: 1}

	w, err := db.StartScan(ctx, drive.ID, "/mounted", options)
	if err != nil {
		t.Fatal(err)
	}
	// BatchRows 1 commits the container and its members together.
	if err := w.AddWithMembers(zipEntry("a.zip"), members("a.zip", "one.txt", "two.txt")); err != nil {
		t.Fatal(err)
	}
	// This one is still buffered: Interrupt commits it with its members.
	if err := w.AddWithMembers(zipEntry("b.zip"), members("b.zip", "three.txt")); err != nil {
		t.Fatal(err)
	}
	if err := w.Interrupt(errors.New("stopped")); err != nil {
		t.Fatal(err)
	}
	// Nothing of a partial scan is visible.
	if hits, err := db.SearchArchiveMembers(ctx, "one", "", 10); err != nil || len(hits) != 0 {
		t.Fatalf("partial scan visible: %#v, %v", hits, err)
	}
	// A resume without the flag is refused: stored containers carry members.
	if _, err := db.ResumeScan(ctx, drive.ID, "/mounted", catalog.ScanOptions{}); err == nil || !strings.Contains(err.Error(), "--index-archives") {
		t.Fatalf("resume without --index-archives: %v", err)
	}
	r, err := db.ResumeScan(ctx, drive.ID, "/mounted", options)
	if err != nil {
		t.Fatal(err)
	}
	for _, container := range []string{"a.zip", "b.zip"} {
		if has, err := r.Has(container); err != nil || !has {
			t.Fatalf("Has(%s) = %v, %v", container, has, err)
		}
	}
	if err := r.AddWithMembers(zipEntry("c.zip"), members("c.zip", "four.txt")); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Complete(); err != nil {
		t.Fatal(err)
	}
	for container, want := range map[string]int{"a.zip": 2, "b.zip": 1, "c.zip": 1} {
		if got, err := db.ListArchiveMembers(ctx, drive.ID, container, 10); err != nil || len(got) != want {
			t.Fatalf("%s members = %#v, %v", container, got, err)
		}
	}
	assertCatalogIntegrity(t, path)
}

func TestFailedScanDropsItsMembers(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "catalog.db")
	db := openCatalog(t, path)
	drive := newDrive(t, db, "Box")
	w, err := db.StartScan(ctx, drive.ID, "/mounted", catalog.ScanOptions{IndexArchives: true, BatchRows: 1})
	if err != nil {
		t.Fatal(err)
	}
	if err := w.AddWithMembers(zipEntry("a.zip"), members("a.zip", "one.txt")); err != nil {
		t.Fatal(err)
	}
	if err := w.Fail(errors.New("unplugged")); err != nil {
		t.Fatal(err)
	}
	var members, fts int
	if err := openRaw(t, path).QueryRow(`SELECT (SELECT COUNT(*) FROM archive_members), (SELECT COUNT(*) FROM archive_members_fts WHERE archive_members_fts MATCH 'one')`).Scan(&members, &fts); err != nil || members != 0 || fts != 0 {
		t.Fatalf("members after failed scan: %d, fts %d, %v", members, fts, err)
	}
}

func TestPruneDeletesMembersAndSearchRows(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "catalog.db")
	db := openCatalog(t, path)
	drive := newDrive(t, db, "Box")
	options := catalog.ScanOptions{IndexArchives: true}
	writeSnapshotMembers(t, db, drive.ID, options, map[string][]catalog.ArchiveMember{"a.zip": members("a.zip", "old.txt", "keep.txt")})
	latest := writeSnapshotMembers(t, db, drive.ID, options, map[string][]catalog.ArchiveMember{"a.zip": members("a.zip", "keep.txt")})

	result, err := db.Prune(ctx, drive.ID, catalog.PruneOptions{KeepLast: 1, Now: time.Now(), NoBackup: true})
	if err != nil || result.DeletedSnapshots != 1 {
		t.Fatalf("prune = %#v, %v", result, err)
	}
	raw := openRaw(t, path)
	var rows, snapshots int
	if err := raw.QueryRow(`SELECT (SELECT COUNT(*) FROM archive_members WHERE snapshot_id<>?), (SELECT COUNT(*) FROM archive_members), (SELECT COUNT(*) FROM snapshots)`, latest.ID).
		Scan(&rows, new(int), &snapshots); err != nil || rows != 0 || snapshots != 1 {
		t.Fatalf("members of pruned snapshot: %d, snapshots %d, %v", rows, snapshots, err)
	}
	if _, err := raw.Exec(`INSERT INTO archive_members_fts(archive_members_fts) VALUES('integrity-check')`); err != nil {
		t.Fatalf("archive FTS inconsistent after prune: %v", err)
	}
	var old int
	if err := raw.QueryRow(`SELECT COUNT(*) FROM archive_members_fts WHERE archive_members_fts MATCH 'old'`).Scan(&old); err != nil || old != 0 {
		t.Fatalf("pruned member still indexed: %d, %v", old, err)
	}
	if hits, err := db.SearchArchiveMembers(ctx, "keep", "", 10); err != nil || len(hits) != 1 {
		t.Fatalf("search after prune: %#v, %v", hits, err)
	}
	assertCatalogIntegrity(t, path)
}
