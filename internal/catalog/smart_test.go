package catalog_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/CAOShurong/coldshelf/internal/catalog"
	"github.com/CAOShurong/coldshelf/internal/smart"
)

func TestOpenMigratesPreservationVersionThreeCatalog(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "preservation-v3.db")
	createSchemaFixture(t, path, "preservation-v3.sql")

	db := openCatalog(t, path)
	if got := metadataValue(t, path, "preservation_schema_version"); got != "10" {
		t.Fatalf("preservation_schema_version = %q, want 10", got)
	}
	if got := metadataValue(t, path, "schema_version"); got != "2" {
		t.Fatalf("schema_version = %q, want upstream 2 untouched", got)
	}
	drive, err := db.ResolveDrive(ctx, "Upstream")
	if err != nil {
		t.Fatal(err)
	}
	if stored, err := db.DriveIdentities(ctx, drive.ID); err != nil || len(stored) != 1 || stored[0].Value != "uuid-upstream" {
		t.Fatalf("v3 identities lost: %#v, %v", stored, err)
	}
	if runs, err := db.ListVerifyRuns(ctx, drive.ID, 10); err != nil || len(runs) != 1 {
		t.Fatalf("v3 verify runs lost: %#v, %v", runs, err)
	}
	var policyDays int
	if err := openRaw(t, path).QueryRow(`SELECT verify_every_days FROM drive_policies WHERE drive_id=?`, drive.ID).Scan(&policyDays); err != nil || policyDays != 180 {
		t.Fatalf("v3 policy lost: %d, %v", policyDays, err)
	}
	if events, err := db.DriveEvents(ctx, drive.ID, 10); err != nil || len(events) != 0 {
		t.Fatalf("events of a migrated drive: %#v, %v", events, err)
	}
	if _, err := addFixture(t, db, drive.ID, "healthy.json"); err != nil {
		t.Fatalf("smart_reports unusable after migration: %v", err)
	}
	if _, err := openRaw(t, path).Exec(`INSERT INTO drive_events(drive_id, kind, at) VALUES(?, 'exploded', 1)`, drive.ID); err == nil {
		t.Fatal("an unknown event kind was accepted")
	}
	assertCatalogIntegrity(t, path)
}

// addFixture stores a captured smartctl output of internal/smart/testdata.
func addFixture(t *testing.T, db *catalog.Catalog, driveID, name string) (catalog.SmartReport, error) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "smart", "testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	report, err := smart.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	return db.AddSmartReport(context.Background(), driveID, report, raw)
}

func TestSmartReportsWarningsAndHistory(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "catalog.db")
	db := openCatalog(t, path)
	drive, err := db.CreateDrive(ctx, catalog.NewDrive{Name: "Archive 03"})
	if err != nil {
		t.Fatal(err)
	}
	if warnings, err := db.LatestSmartWarnings(ctx, drive.ID); err != nil || len(warnings) != 0 {
		t.Fatalf("warnings of a never-read drive: %v, %v", warnings, err)
	}
	healthy, err := addFixture(t, db, drive.ID, "healthy.json")
	if err != nil {
		t.Fatal(err)
	}
	if !healthy.Available || len(healthy.Warnings) != 0 || *healthy.Passed != true || *healthy.PowerOnHours != 12345 ||
		healthy.Model != "WDC WUH721818ALE6L4" || healthy.Serial != "3GHXXXXX" || healthy.Device != "/dev/sdb" {
		t.Fatalf("healthy report: %#v", healthy)
	}
	// A bridge without SMART passthrough: stored, all values NULL, no
	// warnings, and the CRC comparison skips it.
	unavailable, err := addFixture(t, db, drive.ID, "scsi-nosmart.json")
	if err != nil {
		t.Fatal(err)
	}
	if unavailable.Available || unavailable.Passed != nil || unavailable.Reallocated != nil || len(unavailable.Warnings) != 0 {
		t.Fatalf("unavailable report: %#v", unavailable)
	}
	failing, err := addFixture(t, db, drive.ID, "failing.json")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"SMART overall self-assessment FAILED", "attributes at or below threshold now: 5 Reallocated_Sector_Ct",
		"the device error log has error records", "the device self-test log has errors", "2048 reallocated sectors", "16 pending sectors",
		"16 offline uncorrectable sectors", "UDMA CRC errors rose from 0 to 7 (check the cable or USB bridge)"}
	if strings.Join(failing.Warnings, "|") != strings.Join(want, "|") {
		t.Fatalf("failing warnings = %q", failing.Warnings)
	}
	if warnings, err := db.LatestSmartWarnings(ctx, drive.ID); err != nil || len(warnings) != len(want) {
		t.Fatalf("latest warnings: %v, %v", warnings, err)
	}
	// The same disk read later through a bridge without SMART: a missing
	// reading never cancels the warnings.
	if _, err := addFixture(t, db, drive.ID, "scsi-nosmart.json"); err != nil {
		t.Fatal(err)
	}
	if warnings, err := db.LatestSmartWarnings(ctx, drive.ID); err != nil || len(warnings) != len(want) {
		t.Fatalf("warnings after an unavailable read: %v, %v", warnings, err)
	}
	if last, err := db.LatestSmartData(ctx, drive.ID); err != nil || last == nil || last.ID != failing.ID {
		t.Fatalf("latest data: %#v, %v", last, err)
	}
	history, err := db.SmartReports(ctx, drive.ID, 10)
	if err != nil || len(history) != 4 || history[1].ID != failing.ID || history[3].ID != healthy.ID || len(history[1].Warnings) != len(want) {
		t.Fatalf("history: %#v, %v", history, err)
	}
	var raw string
	if err := openRaw(t, path).QueryRow(`SELECT raw_json FROM smart_reports WHERE id=?`, failing.ID).Scan(&raw); err != nil || !json.Valid([]byte(raw)) || !strings.Contains(raw, "UDMA_CRC_Error_Count") {
		t.Fatalf("raw smartctl output not kept: %v", err)
	}
	events, err := db.DriveEvents(ctx, drive.ID, 10)
	if err != nil || len(events) != 4 || events[1].Kind != catalog.EventSmart || !strings.Contains(events[1].Summary, "8 warning(s)") ||
		events[2].Summary != "SMART not available through this connection" || events[3].Summary != "SMART: no warnings" {
		t.Fatalf("smart events: %#v, %v", events, err)
	}
	if _, err := addFixture(t, db, "drv_missing", "healthy.json"); err == nil {
		t.Fatal("a report for an unknown drive was stored")
	}
}

func TestScanAndVerifyRecordDriveEvents(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "catalog.db")
	db := openCatalog(t, path)
	drive, err := db.CreateDrive(ctx, catalog.NewDrive{Name: "Archive 03"})
	if err != nil {
		t.Fatal(err)
	}
	complete, err := db.StartSnapshot(ctx, drive.ID, "/mnt/a3", "full")
	if err != nil {
		t.Fatal(err)
	}
	if err := complete.Add(catalog.Entry{Path: "a.txt", Name: "a.txt", Kind: "file", Size: 3, Hash: "sha256:00"}); err != nil {
		t.Fatal(err)
	}
	if _, err := complete.Complete(); err != nil {
		t.Fatal(err)
	}
	failed, err := db.StartSnapshot(ctx, drive.ID, "/mnt/a3", "full")
	if err != nil {
		t.Fatal(err)
	}
	if err := failed.Fail(errors.New("scan root is no longer available")); err != nil {
		t.Fatal(err)
	}
	run, err := db.StartVerifyRun(ctx, drive.ID, complete.ID(), "/mnt/a3")
	if err != nil {
		t.Fatal(err)
	}
	// save writes next as this process would: since is the updated_at it
	// last wrote.
	save := func(next catalog.VerifyRun, results []catalog.VerifyResult) error {
		since := run.UpdatedAt
		next.UpdatedAt = time.Now().UTC().Truncate(time.Second)
		if err := db.SaveVerifyProgress(ctx, since, next, results); err != nil {
			return err
		}
		run = next
		return nil
	}
	// Progress saves of a running verification are not events.
	next := run
	next.LastPath, next.FilesOK = "a.txt", 1
	if err := save(next, nil); err != nil {
		t.Fatal(err)
	}
	next.Status, next.Failure = "interrupted", "context canceled"
	if err := save(next, nil); err != nil {
		t.Fatal(err)
	}
	if err := db.ResumeVerifyRun(ctx, run.ID, "/mnt/a3"); err != nil {
		t.Fatal(err)
	}
	if run, err = db.GetVerifyRun(ctx, run.ID); err != nil {
		t.Fatal(err)
	}
	next = run
	next.Status, next.CompletedAt = "complete", time.Now()
	if err := save(next, []catalog.VerifyResult{{Path: "b.txt", Outcome: "missing", ExpectedHash: "sha256:01"}}); err != nil {
		t.Fatal(err)
	}
	// A finished run cannot be saved again, so it cannot add a second event.
	if err := save(next, nil); !errors.Is(err, catalog.ErrVerifyRunNotRunning) {
		t.Fatalf("second save of a finished run: %v", err)
	}
	events, err := db.DriveEvents(ctx, drive.ID, 10)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, event := range events {
		got = append(got, event.Kind+": "+event.Summary)
	}
	want := []string{
		"verified: Verification 1 complete: 1 OK, 0 problems, 0 unhashed",
		"verified: Verification 1 interrupted: context canceled",
		"scanned: Snapshot 2 failed: scan root is no longer available",
		"scanned: Snapshot 1 complete: 1 files, 0 read errors",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("events:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	var detail struct {
		RunID  int64  `json:"run_id"`
		Status string `json:"status"`
	}
	if err := json.Unmarshal(events[0].Detail, &detail); err != nil || detail.RunID != run.ID || detail.Status != "complete" {
		t.Fatalf("verify event detail %s: %v", events[0].Detail, err)
	}
	if limited, err := db.DriveEvents(ctx, drive.ID, 1); err != nil || len(limited) != 1 || limited[0].ID != events[0].ID {
		t.Fatalf("limited events: %#v, %v", limited, err)
	}
	raw := openRaw(t, path)
	if _, err := raw.Exec(`PRAGMA foreign_keys=ON; DELETE FROM drives WHERE id=?`, drive.ID); err != nil {
		t.Fatal(err)
	}
	var left int
	if err := raw.QueryRow(`SELECT (SELECT COUNT(*) FROM drive_events) + (SELECT COUNT(*) FROM smart_reports)`).Scan(&left); err != nil || left != 0 {
		t.Fatalf("rows left after deleting the drive: %d, %v", left, err)
	}
}
