package catalog_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/CAOShurong/coldshelf/internal/catalog"
)

// readerViews is what every reader returns, as JSON, so a partial scan can be
// shown to change none of them.
func readerViews(t *testing.T, db *catalog.Catalog, driveID string) map[string]string {
	t.Helper()
	ctx := context.Background()
	views := map[string]string{}
	add := func(name string, value any, err error) {
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		encoded, _ := json.Marshal(value)
		views[name] = string(encoded)
	}
	drives, err := db.ListDrives(ctx)
	add("drives", drives, err)
	hits, err := db.Search(ctx, "needle OR keep", "", 100)
	add("search", hits, err)
	stats, err := db.Stats(ctx)
	add("stats", stats, err)
	extensions, err := db.ExtensionStats(ctx, driveID, 100)
	add("extensions", extensions, err)
	duplicates, err := db.Duplicates(ctx, "", 100)
	add("duplicates", duplicates, err)
	redundancy, err := db.Redundancy(ctx, catalog.RedundancyOptions{Limit: 50, Now: time.Unix(2_000_000_000, 0)})
	add("redundancy", redundancy, err)
	project, err := db.ProjectReport(ctx, "Keep", 50)
	add("project", project, err)
	projectHits, err := db.SearchProject(ctx, "needle OR keep", project.ID, 100)
	add("project search", projectHits, err)
	var exported, csv bytes.Buffer
	add("export json", nil, db.ExportJSON(ctx, &exported))
	add("export csv", nil, db.ExportCSV(ctx, &csv))
	views["export json"] = regexp.MustCompile(`"exported_at": "[^"]*"`).ReplaceAllString(exported.String(), "")
	views["export csv"] = csv.String()
	var manifest bytes.Buffer
	_, err = db.WriteManifest(ctx, driveID, 0, &manifest)
	add("manifest", manifest.String(), err)
	return views
}

func TestPartialScanIsInvisibleToEveryReader(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "catalog.db")
	db := openCatalog(t, path)
	drive, err := db.GetDrive(ctx, newDrive(t, db, "Keep", file("keep.txt", "sha256:aa", 3)).ID)
	if err != nil {
		t.Fatal(err)
	}
	project, err := db.CreateProject(ctx, catalog.NewProject{Name: "Keep"})
	if err != nil {
		t.Fatal(err)
	}
	addRoot(t, db, project, drive, "", "master")
	before := readerViews(t, db, drive.ID)

	writer, err := db.StartScan(ctx, drive.ID, "/mounted", catalog.ScanOptions{HashMode: "full", BatchRows: 1})
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range []catalog.Entry{file("keep.txt", "sha256:aa", 3), file("needle.txt", "sha256:bb", 4), file("copy-of-keep.txt", "sha256:aa", 3)} {
		if err := writer.Add(entry); err != nil {
			t.Fatal(err)
		}
	}
	writer.AddError("bad.txt", "hash", errors.New("denied"))
	if err := writer.Add(catalog.Entry{Path: "dir", Name: "dir", Kind: "directory"}); err != nil {
		t.Fatal(err)
	}
	raw := openRaw(t, path)
	var committed int
	if err := raw.QueryRow(`SELECT COUNT(*) FROM entries WHERE snapshot_id=?`, writer.ID()).Scan(&committed); err != nil || committed != 4 {
		t.Fatalf("batches were not committed: %d, %v", committed, err)
	}
	check := func(when string) {
		t.Helper()
		after := readerViews(t, db, drive.ID)
		for name, view := range before {
			// Failed scans stay in the exported history, as they always did.
			if name == "export json" && when == "superseded" {
				if strings.Contains(after[name], "needle") {
					t.Fatalf("superseded scan entries exported: %s", after[name])
				}
				continue
			}
			if after[name] != view {
				t.Fatalf("%s: partial scan visible in %s:\nbefore %s\nafter  %s", when, name, view, after[name])
			}
		}
		if entries, err := db.ListEntries(ctx, writer.ID(), "", 100, 0); err != nil || len(entries) != 0 {
			t.Fatalf("%s: partial entries listed: %#v, %v", when, entries, err)
		}
		if _, err := db.Diff(ctx, drive.ID, *drive.LatestSnapshotID, writer.ID(), 100); err == nil {
			t.Fatalf("%s: diff against a partial snapshot", when)
		}
		if _, err := db.WriteManifest(ctx, drive.ID, writer.ID(), &bytes.Buffer{}); err == nil {
			t.Fatalf("%s: manifest of a partial snapshot", when)
		}
		// What an upstream v2 binary reads: only drives.latest_snapshot_id.
		var upstreamHits int
		if err := raw.QueryRow(`SELECT COUNT(*) FROM entries_fts f JOIN entries e ON e.id=f.rowid
			JOIN drives d ON d.latest_snapshot_id=e.snapshot_id WHERE entries_fts MATCH 'needle'`).Scan(&upstreamHits); err != nil || upstreamHits != 0 {
			t.Fatalf("%s: upstream search sees the partial scan: %d, %v", when, upstreamHits, err)
		}
		assertCatalogIntegrity(t, path)
	}
	check("running")

	// A live scan holds the drive against verification and restore.
	if _, err := db.StartVerifyRun(ctx, drive.ID, *drive.LatestSnapshotID, "/mounted"); !errors.Is(err, catalog.ErrVerifyBusy) {
		t.Fatalf("verify during a scan: %v", err)
	}
	if _, err := db.StartRestoreRun(ctx, catalog.RestoreRun{DriveID: drive.ID, SnapshotID: *drive.LatestSnapshotID, MountPath: "/mounted", DestPath: "/dest"}); !errors.Is(err, catalog.ErrRestoreBusy) {
		t.Fatalf("restore during a scan: %v", err)
	}
	if _, err := db.StartScan(ctx, drive.ID, "/mounted", catalog.ScanOptions{}); !errors.Is(err, catalog.ErrScanBusy) {
		t.Fatalf("second scan of the drive: %v", err)
	}

	if err := writer.Interrupt(errors.New("stopped")); err != nil {
		t.Fatal(err)
	}
	check("interrupted")
	if report, err := db.SnapshotErrors(ctx, writer.ID(), 10); err != nil || report.Status != "scanning" || report.Stored != 1 {
		t.Fatalf("errors of the interrupted scan: %#v, %v", report, err)
	}
	// An interrupted scan does not hold the drive.
	run, err := db.StartVerifyRun(ctx, drive.ID, *drive.LatestSnapshotID, "/mounted")
	if err != nil {
		t.Fatalf("verify after the scan stopped: %v", err)
	}
	if _, err := db.ResumeScan(ctx, drive.ID, "/mounted", catalog.ScanOptions{HashMode: "full"}); !errors.Is(err, catalog.ErrScanBusy) {
		t.Fatalf("resume during a verification: %v", err)
	}
	run.Status = "complete"
	if err := db.SaveVerifyProgress(ctx, run.UpdatedAt, run, nil); err != nil {
		t.Fatal(err)
	}
	before = readerViews(t, db, drive.ID) // the verification is news; the scan is not

	// A new scan supersedes the interrupted one: failed, entries dropped,
	// errors kept, FTS consistent.
	next, err := db.StartScan(ctx, drive.ID, "/mounted", catalog.ScanOptions{HashMode: "full"})
	if err != nil {
		t.Fatal(err)
	}
	if got := next.Superseded(); len(got) != 1 || got[0] != writer.ID() {
		t.Fatalf("superseded = %v", got)
	}
	old, err := db.GetSnapshot(ctx, writer.ID())
	if err != nil || old.Status != "failed" || !strings.Contains(old.Failure, "superseded") {
		t.Fatalf("superseded snapshot: %#v, %v", old, err)
	}
	if err := raw.QueryRow(`SELECT COUNT(*) FROM entries WHERE snapshot_id=?`, writer.ID()).Scan(&committed); err != nil || committed != 0 {
		t.Fatalf("superseded entries kept: %d, %v", committed, err)
	}
	if report, err := db.SnapshotErrors(ctx, writer.ID(), 10); err != nil || report.Stored != 1 {
		t.Fatalf("errors of the superseded scan: %#v, %v", report, err)
	}
	if _, err := raw.Exec(`INSERT INTO entries_fts(entries_fts) VALUES('integrity-check')`); err != nil {
		t.Fatalf("FTS index inconsistent: %v", err)
	}
	if err := next.Fail(errors.New("done")); err != nil {
		t.Fatal(err)
	}
	check("superseded")
}

func TestScanDoesNotBlockOtherWriters(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "catalog.db")
	db := openCatalog(t, path)
	drive := newDrive(t, db, "Scanning")
	writer, err := db.StartScan(ctx, drive.ID, "/mounted", catalog.ScanOptions{BatchRows: 3, BatchEvery: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	other := openCatalog(t, path)
	for i := range 10 {
		if err := writer.Add(file("f"+string(rune('a'+i)), "", 1)); err != nil {
			t.Fatal(err)
		}
		// Between and inside batches another process writes without waiting.
		started := time.Now()
		if _, err := other.CreateDrive(ctx, catalog.NewDrive{Name: "other " + string(rune('a'+i))}); err != nil {
			t.Fatalf("write during the scan: %v", err)
		}
		if elapsed := time.Since(started); elapsed > time.Second {
			t.Fatalf("a write during the scan waited %v", elapsed)
		}
	}
	snapshot, err := writer.Complete()
	if err != nil || snapshot.FileCount != 10 || snapshot.Status != "complete" {
		t.Fatalf("complete: %#v, %v", snapshot, err)
	}
}

func TestOpenMigratesPreservationVersionSixCatalog(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "preservation-v6.db")
	createSchemaFixture(t, path, "preservation-v6.sql")

	db := openCatalog(t, path)
	if got := metadataValue(t, path, "preservation_schema_version"); got != "10" {
		t.Fatalf("preservation_schema_version = %q, want 10", got)
	}
	if got := metadataValue(t, path, "schema_version"); got != "2" {
		t.Fatalf("schema_version = %q, want upstream 2 untouched", got)
	}
	raw := openRaw(t, path)
	var kept int
	if err := raw.QueryRow(`SELECT (SELECT COUNT(*) FROM verify_runs) + (SELECT COUNT(*) FROM device_identities)
		+ (SELECT COUNT(*) FROM drive_policies) + (SELECT COUNT(*) FROM drive_events)
		+ (SELECT COUNT(*) FROM smart_reports) + (SELECT COUNT(*) FROM restore_runs)
		+ (SELECT COUNT(*) FROM projects) + (SELECT COUNT(*) FROM project_roots)`).Scan(&kept); err != nil || kept != 8 {
		t.Fatalf("v6 rows lost: %d, %v", kept, err)
	}
	// A pre-v7 scan left 'scanning' has no scan run: the 24-hour rule.
	if stale, err := db.GetSnapshot(ctx, 2); err != nil || stale.Status != "failed" || stale.Failure != "scan interrupted before completion" {
		t.Fatalf("legacy stale scan: %#v, %v", stale, err)
	}
	drive, err := db.ResolveDrive(ctx, "Upstream")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ResumeScan(ctx, drive.ID, "E:/UPSTREAM", catalog.ScanOptions{}); err == nil || !strings.Contains(err.Error(), "nothing to resume") {
		t.Fatalf("a legacy failed scan was resumable: %v", err)
	}
	writer, err := db.StartScan(ctx, drive.ID, "E:/UPSTREAM", catalog.ScanOptions{HashMode: "full"})
	if err != nil {
		t.Fatalf("scan on a migrated catalog: %v", err)
	}
	if err := writer.Add(file("upstream.txt", "sha256:ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad", 3)); err != nil {
		t.Fatal(err)
	}
	if snapshot, err := writer.Complete(); err != nil || snapshot.FileCount != 1 {
		t.Fatalf("complete on a migrated catalog: %#v, %v", snapshot, err)
	}
	if _, err := raw.Exec(`INSERT INTO scan_runs(snapshot_id, drive_id, status, options, updated_at) VALUES(1, ?, 'paused', '{}', 0)`, drive.ID); err == nil {
		t.Fatal("an unknown scan run status was accepted by the schema")
	}
	assertCatalogIntegrity(t, path)
}

func TestRecoveryKeepsInterruptedScansResumableForThirtyDays(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "catalog.db")
	db := openCatalog(t, path)
	drive := newDrive(t, db, "Old", file("a.txt", "", 1))
	options := catalog.ScanOptions{BatchRows: 1}
	writer, err := db.StartScan(ctx, drive.ID, "/mnt/old", options)
	if err != nil {
		t.Fatal(err)
	}
	if err := writer.Add(file("a.txt", "", 1)); err != nil {
		t.Fatal(err)
	}
	if err := writer.Interrupt(nil); err != nil {
		t.Fatal(err)
	}
	raw := openRaw(t, path)
	age := func(days int) {
		t.Helper()
		at := time.Now().Add(-time.Duration(days) * 24 * time.Hour).Unix()
		if _, err := raw.Exec(`UPDATE scan_runs SET updated_at=? WHERE snapshot_id=?`, at, writer.ID()); err != nil {
			t.Fatal(err)
		}
		if _, err := raw.Exec(`UPDATE snapshots SET started_at=? WHERE id=?`, at, writer.ID()); err != nil {
			t.Fatal(err)
		}
	}
	// Older than the 24-hour rule for scans without a run, still resumable.
	age(29)
	openCatalog(t, path).Close()
	resumed, err := db.ResumeScan(ctx, drive.ID, "/mnt/old", options)
	if err != nil || resumed.ID() != writer.ID() {
		t.Fatalf("a 29-day-old interrupted scan was not resumable: %v", err)
	}
	if found, err := resumed.Has("a.txt"); err != nil || !found {
		t.Fatalf("stored path not reported: %v, %v", found, err)
	}
	if err := resumed.Interrupt(nil); err != nil {
		t.Fatal(err)
	}
	age(31)
	openCatalog(t, path).Close()
	expired, err := db.GetSnapshot(ctx, writer.ID())
	if err != nil || expired.Status != "failed" || !strings.Contains(expired.Failure, "not resumed within 30 days") {
		t.Fatalf("expired scan: %#v, %v", expired, err)
	}
	if _, err := db.ResumeScan(ctx, drive.ID, "/mnt/old", options); err == nil || !strings.Contains(err.Error(), "nothing to resume") {
		t.Fatalf("an expired scan was resumable: %v", err)
	}
	// Its partial entries go with the next scan of the drive.
	next, err := db.StartScan(ctx, drive.ID, "/mnt/old", options)
	if err != nil {
		t.Fatal(err)
	}
	defer next.Fail(nil)
	var left int
	if err := raw.QueryRow(`SELECT COUNT(*) FROM entries WHERE snapshot_id=?`, writer.ID()).Scan(&left); err != nil || left != 0 {
		t.Fatalf("expired scan entries kept: %d, %v", left, err)
	}
}

func TestResumeVerifyRefusedWhileScanHoldsDrive(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "catalog.db")
	db := openCatalog(t, path)
	drive := newDrive(t, db, "Old", file("a.txt", "", 1))
	run, err := db.StartVerifyRun(ctx, drive.ID, 1, "/mnt/old")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := openRaw(t, path).Exec(`UPDATE verify_runs SET status='interrupted' WHERE id=?`, run.ID); err != nil {
		t.Fatal(err)
	}
	writer, err := db.StartScan(ctx, drive.ID, "/mnt/old", catalog.ScanOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Fail(nil)
	if err := db.ResumeVerifyRun(ctx, run.ID, "/mnt/old"); !errors.Is(err, catalog.ErrVerifyBusy) {
		t.Fatalf("resume verify during a scan: %v", err)
	}
	if got, err := db.GetVerifyRun(ctx, run.ID); err != nil || got.Status != "interrupted" {
		t.Fatalf("refused resume changed the run: %#v, %v", got, err)
	}
}

func TestFailAfterTakeoverLeavesLiveScanAlone(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "catalog.db")
	db := openCatalog(t, path)
	drive := newDrive(t, db, "Old", file("a.txt", "", 1))
	options := catalog.ScanOptions{BatchRows: 1}
	old, err := db.StartScan(ctx, drive.ID, "/mnt/old", options)
	if err != nil {
		t.Fatal(err)
	}
	raw := openRaw(t, path)
	if _, err := raw.Exec(`UPDATE scan_runs SET updated_at=unixepoch()-86400 WHERE snapshot_id=?`, old.ID()); err != nil {
		t.Fatal(err)
	}
	live, err := db.ResumeScan(ctx, drive.ID, "/mnt/old", options)
	if err != nil || live.ID() != old.ID() {
		t.Fatalf("takeover: %v", err)
	}
	defer live.Interrupt(nil)
	old.AddError("zombie.txt", "stat", errors.New("late error"))
	if err := old.Fail(errors.New("zombie failed")); err != nil {
		t.Fatal(err)
	}
	var status string
	var events, stored int
	if err := raw.QueryRow(`SELECT status FROM snapshots WHERE id=?`, live.ID()).Scan(&status); err != nil || status != "scanning" {
		t.Fatalf("snapshot after zombie Fail: %q, %v", status, err)
	}
	raw.QueryRow(`SELECT COUNT(*) FROM drive_events WHERE detail LIKE '%zombie failed%'`).Scan(&events)
	raw.QueryRow(`SELECT COUNT(*) FROM scan_errors WHERE snapshot_id=?`, live.ID()).Scan(&stored)
	if events != 0 || stored != 0 {
		t.Fatalf("zombie wrote %d events and %d errors into the live scan", events, stored)
	}
}
