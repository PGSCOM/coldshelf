package catalog_test

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/CAOShurong/coldshelf/internal/catalog"
	"github.com/CAOShurong/coldshelf/internal/device"
)

func newDrive(t *testing.T, db *catalog.Catalog, name string, entries ...catalog.Entry) catalog.Drive {
	t.Helper()
	drive, err := db.CreateDrive(context.Background(), catalog.NewDrive{Name: name})
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) > 0 {
		writeSnapshot(t, db, drive.ID, entries)
	}
	return drive
}

func addRoot(t *testing.T, db *catalog.Catalog, project catalog.Project, drive catalog.Drive, root, role string) {
	t.Helper()
	if _, err := db.AddProjectRoot(context.Background(), project.ID, drive.ID, root, role); err != nil {
		t.Fatal(err)
	}
}

// projectFixture: master root "work" on A, copy root "backup/work" on B
// (whose b.txt a verification found corrupt), and a retired drive C that
// also holds d.bin. Copies: a.txt 2 (A, B), b.txt 1 (B damaged), d.bin 1
// (C retired), c.txt unhashed. "work-old" and "work.bak" are siblings of
// the root, not under it.
func projectFixture(t *testing.T) (*catalog.Catalog, string, catalog.Project, []catalog.Drive) {
	t.Helper()
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "catalog.db")
	db := openCatalog(t, dbPath)
	a := newDrive(t, db, "Alpha",
		file("work/a.txt", "sha256:aa", 10), file("work/b.txt", "sha256:bb", 20),
		file("work/c.txt", "quick:cc", 5), file("work/sub/d.bin", "sha256:dd", 40),
		file("work-old/x.txt", "sha256:aa", 10), file("work.bak", "sha256:xx", 1))
	b := newDrive(t, db, "Bravo", file("backup/work/a.txt", "sha256:aa", 10), file("backup/work/b.txt", "sha256:bb", 20))
	c := newDrive(t, db, "Charlie", file("other/d.bin", "sha256:dd", 40))
	raw := openRaw(t, dbPath)
	if _, err := raw.Exec(`INSERT INTO drive_policies(drive_id, retired_at) VALUES(?, 1)`, c.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(`INSERT INTO verify_runs(id, drive_id, snapshot_id, mount_path, status, files_ok, files_corrupt, started_at, updated_at, completed_at)
		SELECT 7, id, latest_snapshot_id, '/mnt/b', 'complete', 1, 1, 10, 20, 20 FROM drives WHERE id=?`, b.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(`INSERT INTO verify_results(run_id, path, outcome, expected_hash, expected_size, expected_mtime)
		VALUES(7, 'backup/work/b.txt', 'corrupt', 'sha256:bb', 20, 0)`); err != nil {
		t.Fatal(err)
	}
	project, err := db.CreateProject(ctx, catalog.NewProject{Name: "Thesis", Tags: []string{"phd", "phd", " 2024 "}, StartedOn: "2020-01-01"})
	if err != nil {
		t.Fatal(err)
	}
	addRoot(t, db, project, a, "/work/", "master")
	addRoot(t, db, project, b, `backup\work`, "copy")
	return db, dbPath, project, []catalog.Drive{a, b, c}
}

func TestProjectReportCountsCopiesIntegrityAndUnhashed(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db, _, project, drives := projectFixture(t)
	// A nested root on the same drive must not count its files twice.
	addRoot(t, db, project, drives[0], "work/sub", "export")

	report, err := db.ProjectReport(ctx, "thesis", 0)
	if err != nil {
		t.Fatal(err)
	}
	if report.MinCopies != 2 || strings.Join(report.Tags, ",") != "phd,2024" || report.StartedOn != "2020-01-01" {
		t.Fatalf("project fields: %#v", report.Project)
	}
	if len(report.RootReports) != 3 {
		t.Fatalf("roots: %#v", report.RootReports)
	}
	work := report.RootReports[0]
	if work.Path != "work" || work.Role != "master" || !work.Scanned || work.Total.Files != 4 || work.Total.Bytes != 75 ||
		work.Unhashed.Files != 1 || work.Unhashed.Bytes != 5 || work.Damaged != 0 {
		t.Fatalf("work root (siblings work-old and work.bak must not count): %#v", work)
	}
	if sub := report.RootReports[1]; sub.Path != "work/sub" || sub.Total.Files != 1 {
		t.Fatalf("nested root: %#v", sub)
	}
	backup := report.RootReports[2]
	if backup.Path != "backup/work" || backup.Total.Files != 2 || backup.Damaged != 1 {
		t.Fatalf("backup root: %#v", backup)
	}
	if report.Total.Files != 6 || report.Total.Bytes != 105 || report.Unhashed.Files != 1 || report.Damaged != 1 {
		t.Fatalf("project totals (deduplicated): total %#v unhashed %#v damaged %d", report.Total, report.Unhashed, report.Damaged)
	}

	copies := report.Copies
	if copies.Contents != 3 || copies.LowestCopies == nil || *copies.LowestCopies != 1 {
		t.Fatalf("copies: %#v", copies)
	}
	if copies.ByCopies[1].Contents != 2 || copies.ByCopies[2].Contents != 1 || copies.ByCopies[0].Contents != 0 {
		t.Fatalf("copy distribution: %#v", copies.ByCopies)
	}
	if copies.UnderMin.Contents != 2 || copies.UnderMin.Bytes != 60 || copies.UnderMin.Files != 3 {
		t.Fatalf("under min: %#v", copies.UnderMin)
	}
	if len(copies.Under) != 2 || copies.Under[0].Hash != "sha256:dd" || copies.Under[0].Drive.Name != "Alpha" ||
		copies.Under[0].Path != "work/sub/d.bin" || copies.Under[1].Hash != "sha256:bb" {
		t.Fatalf("under list (largest first): %#v", copies.Under)
	}

	if len(report.Drives) != 2 {
		t.Fatalf("drives: %#v", report.Drives)
	}
	for _, item := range report.Drives {
		switch item.Drive.Name {
		case "Alpha":
			if item.LastVerify != nil || !item.Scanned {
				t.Fatalf("Alpha integrity: %#v", item)
			}
		case "Bravo":
			if item.LastVerify == nil || item.LastVerify.Status != "complete" || !item.Current {
				t.Fatalf("Bravo integrity: %#v", item)
			}
		}
	}
	if len(report.Problems) != 1 || report.Problems[0].Path != "backup/work/b.txt" || report.Problems[0].Outcome != "corrupt" || report.Problems[0].Drive.Name != "Bravo" {
		t.Fatalf("problems: %#v", report.Problems)
	}
}

func TestProjectReportCleanRescanClearsDamageAndRootsOfUnscannedDrives(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db, _, project, drives := projectFixture(t)
	// A rescan of Bravo is a new latest snapshot: the old verification no
	// longer applies to it, so b.txt counts again.
	writeSnapshot(t, db, drives[1].ID, []catalog.Entry{file("backup/work/a.txt", "sha256:aa", 10), file("backup/work/b.txt", "sha256:bb", 20)})
	empty := newDrive(t, db, "Delta")
	addRoot(t, db, project, empty, "", "reference")

	report, err := db.ProjectReport(ctx, project.ID, 0)
	if err != nil {
		t.Fatal(err)
	}
	if report.Damaged != 0 || len(report.Problems) != 0 || report.Copies.UnderMin.Contents != 1 {
		t.Fatalf("after a rescan: damaged %d problems %#v under %#v", report.Damaged, report.Problems, report.Copies.UnderMin)
	}
	for _, item := range report.Drives {
		if item.Drive.Name == "Bravo" && item.Current {
			t.Fatalf("a run against an older snapshot is not current: %#v", item)
		}
	}
	var delta *catalog.RootReport
	for index := range report.RootReports {
		if report.RootReports[index].Drive.Name == "Delta" {
			delta = &report.RootReports[index]
		}
	}
	if delta == nil || delta.Scanned || delta.Path != "" || delta.Total.Files != 0 {
		t.Fatalf("root of an unscanned drive: %#v", delta)
	}
}

func TestProjectWholeDriveRoot(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := openCatalog(t, filepath.Join(t.TempDir(), "catalog.db"))
	// \xff is not valid UTF-8; Linux file names can be anything but '/'.
	drive := newDrive(t, db, "Whole", file("a", "sha256:1", 1), file("z/\xffodd", "sha256:2", 2), file("\U0010FFFF", "sha256:3", 3))
	project, err := db.CreateProject(ctx, catalog.NewProject{Name: "All", MinCopies: 1})
	if err != nil {
		t.Fatal(err)
	}
	addRoot(t, db, project, drive, "/", "")
	report, err := db.ProjectReport(ctx, "All", 0)
	if err != nil {
		t.Fatal(err)
	}
	if report.Roots[0].Path != "" || report.Roots[0].Role != "master" || report.Total.Files != 3 || report.Copies.UnderMin.Contents != 0 {
		t.Fatalf("whole-drive root: %#v %#v %#v", report.Roots, report.Total, report.Copies)
	}
}

func TestSearchProjectOnlyMatchesUnderRoots(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db, _, project, _ := projectFixture(t)
	hits, err := db.SearchProject(ctx, "a", project.ID, 0)
	if err != nil {
		t.Fatal(err)
	}
	var paths []string
	for _, hit := range hits {
		paths = append(paths, hit.DriveName+":"+hit.Path)
	}
	if strings.Join(paths, " ") != "Alpha:work/a.txt Bravo:backup/work/a.txt" && strings.Join(paths, " ") != "Bravo:backup/work/a.txt Alpha:work/a.txt" {
		t.Fatalf("project search: %v", paths)
	}
	if hits, err := db.SearchProject(ctx, "x", project.ID, 0); err != nil || len(hits) != 0 {
		t.Fatalf("a sibling folder matched: %#v, %v", hits, err)
	}
	if hits, err := db.Search(ctx, "x", "", 0); err != nil || len(hits) != 1 {
		t.Fatalf("global search after refactor: %#v, %v", hits, err)
	}
}

func TestProjectLifecycleAndValidation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db, dbPath, project, drives := projectFixture(t)

	for _, input := range []catalog.NewProject{
		{Name: "THESIS"},
		{Name: " "},
		{Name: "Dates", StartedOn: "2020-13-01"},
		{Name: "Order", StartedOn: "2021-01-01", EndedOn: "2020-01-01"},
		{Name: "Copies", MinCopies: -1},
	} {
		if _, err := db.CreateProject(ctx, input); err == nil {
			t.Fatalf("accepted %#v", input)
		}
	}
	if _, err := db.AddProjectRoot(ctx, project.ID, drives[0].ID, "work", "owner"); err == nil {
		t.Fatal("unknown role accepted")
	}
	if _, err := db.AddProjectRoot(ctx, project.ID, drives[0].ID, "work/", "copy"); err == nil || !strings.Contains(err.Error(), "already") {
		t.Fatalf("duplicate root: %v", err)
	}
	if found, err := db.AddProjectRoot(ctx, project.ID, drives[0].ID, "typo", "reference"); err != nil || found {
		t.Fatalf("a path missing from the snapshot must be added but reported: %v %v", found, err)
	}
	if found, err := db.AddProjectRoot(ctx, project.ID, drives[2].ID, "other", "copy"); err != nil || !found {
		t.Fatalf("existing path: %v %v", found, err)
	}
	if err := db.RemoveProjectRoot(ctx, project.ID, drives[0].ID, "nope"); err == nil {
		t.Fatal("removing a missing root succeeded")
	}
	if err := db.RemoveProjectRoot(ctx, project.ID, drives[0].ID, "/typo"); err != nil {
		t.Fatal(err)
	}
	projects, err := db.ListProjects(ctx)
	if err != nil || len(projects) != 1 || len(projects[0].Roots) != 3 {
		t.Fatalf("list: %#v, %v", projects, err)
	}

	// Deleting a drive drops its roots; deleting the project drops the rest.
	raw := openRaw(t, dbPath)
	if _, err := raw.Exec(`PRAGMA foreign_keys=ON; DELETE FROM drives WHERE id=?`, drives[2].ID); err != nil {
		t.Fatal(err)
	}
	if got, err := db.ResolveProject(ctx, project.ID); err != nil || len(got.Roots) != 2 {
		t.Fatalf("roots after deleting a drive: %#v, %v", got.Roots, err)
	}
	if err := db.DeleteProject(ctx, project.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ResolveProject(ctx, "Thesis"); !errors.Is(err, catalog.ErrProjectNotFound) {
		t.Fatalf("deleted project still resolves: %v", err)
	}
	if err := db.DeleteProject(ctx, project.ID); !errors.Is(err, catalog.ErrProjectNotFound) {
		t.Fatalf("second delete: %v", err)
	}
	var left int
	if err := raw.QueryRow(`SELECT COUNT(*) FROM project_roots`).Scan(&left); err != nil || left != 0 {
		t.Fatalf("roots left: %d %v", left, err)
	}
	if got, err := db.ListDrives(ctx); err != nil || len(got) != 2 {
		t.Fatalf("deleting a project must not touch drives: %d %v", len(got), err)
	}
	assertCatalogIntegrity(t, dbPath)
}

func TestOpenMigratesPreservationVersionFiveCatalog(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "preservation-v5.db")
	createSchemaFixture(t, path, "preservation-v5.sql")

	db := openCatalog(t, path)
	if got := metadataValue(t, path, "preservation_schema_version"); got != "11" {
		t.Fatalf("preservation_schema_version = %q, want 11", got)
	}
	if got := metadataValue(t, path, "schema_version"); got != "2" {
		t.Fatalf("schema_version = %q, want upstream 2 untouched", got)
	}
	drive, err := db.ResolveDrive(ctx, "Upstream")
	if err != nil {
		t.Fatal(err)
	}
	raw := openRaw(t, path)
	var kept int
	if err := raw.QueryRow(`SELECT (SELECT COUNT(*) FROM verify_runs) + (SELECT COUNT(*) FROM device_identities)
		+ (SELECT COUNT(*) FROM drive_policies) + (SELECT COUNT(*) FROM drive_events)
		+ (SELECT COUNT(*) FROM smart_reports) + (SELECT COUNT(*) FROM restore_runs)`).Scan(&kept); err != nil || kept != 6 {
		t.Fatalf("v5 rows lost: %d, %v", kept, err)
	}
	project, err := db.CreateProject(ctx, catalog.NewProject{Name: "Migrated"})
	if err != nil {
		t.Fatalf("projects unusable after migration: %v", err)
	}
	addRoot(t, db, project, drive, "", "copy")
	report, err := db.ProjectReport(ctx, "Migrated", 0)
	if err != nil || report.Total.Files != 1 || report.Copies.Contents != 1 || len(report.Drives) != 1 || report.Drives[0].LastVerify == nil {
		t.Fatalf("report on a migrated catalog: %#v, %v", report, err)
	}
	if _, err := raw.Exec(`INSERT INTO project_roots(project_id, drive_id, path, role) VALUES(?, ?, 'x', 'owner')`, project.ID, drive.ID); err == nil {
		t.Fatal("an unknown role was accepted by the schema")
	}
	assertCatalogIntegrity(t, path)
}

func TestProjectCopiesCountOnePerPhysicalDisk(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := openCatalog(t, filepath.Join(t.TempDir(), "catalog.db"))
	// Two partitions of one disk, cataloged as two drives: one copy, like
	// `coldshelf redundancy` counts it.
	a := newDrive(t, db, "Part 1", file("work/a.bin", "sha256:a", 5))
	b := newDrive(t, db, "Part 2", file("backup/a.bin", "sha256:a", 5))
	for _, drive := range []catalog.Drive{a, b} {
		if err := db.RecordIdentities(ctx, drive.ID, []device.Identity{{Kind: device.WWN, Value: "0x5000"}}); err != nil {
			t.Fatal(err)
		}
	}
	project, err := db.CreateProject(ctx, catalog.NewProject{Name: "One disk"})
	if err != nil {
		t.Fatal(err)
	}
	addRoot(t, db, project, a, "work", "")
	addRoot(t, db, project, b, "backup", "copy")
	report, err := db.ProjectReport(ctx, project.ID, 0)
	if err != nil || report.Copies.UnderMin.Contents != 1 || *report.Copies.LowestCopies != 1 {
		t.Fatalf("two partitions of one disk counted as two copies: %#v, %v", report.Copies, err)
	}
}

func TestNormalizeRootPath(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{
		"": "", "/": "", ".": "", "./": "", `\`: "", "./Photos": "Photos", "a//b": "a/b", "a/./b/": "a/b",
		`a\b\`: "a/b", "/work/": "work", " a ": "a",
	} {
		if got, err := catalog.NormalizeRootPath(in); err != nil || got != want {
			t.Errorf("%q: got %q, %v; want %q", in, got, err, want)
		}
	}
	for _, in := range []string{"..", "../x", "a/../b", `a\..\b`, "a/.."} {
		if got, err := catalog.NormalizeRootPath(in); err == nil {
			t.Errorf("%q accepted as %q", in, got)
		}
	}
}
