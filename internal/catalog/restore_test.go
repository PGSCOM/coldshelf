package catalog_test

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/CAOShurong/coldshelf/internal/catalog"
)

func TestOpenMigratesPreservationVersionFourCatalog(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "preservation-v4.db")
	createSchemaFixture(t, path, "preservation-v4.sql")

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
	if runs, err := db.ListVerifyRuns(ctx, drive.ID, 10); err != nil || len(runs) != 1 {
		t.Fatalf("v4 verify runs lost: %#v, %v", runs, err)
	}
	if stored, err := db.DriveIdentities(ctx, drive.ID); err != nil || len(stored) != 1 {
		t.Fatalf("v4 identities lost: %#v, %v", stored, err)
	}
	var site string
	if err := openRaw(t, path).QueryRow(`SELECT site FROM drive_policies WHERE drive_id=?`, drive.ID).Scan(&site); err != nil || site != "offsite" {
		t.Fatalf("v4 policy lost: %q, %v", site, err)
	}

	var events int
	if err := openRaw(t, path).QueryRow(`SELECT COUNT(*) FROM drive_events WHERE drive_id=?`, drive.ID).Scan(&events); err != nil || events != 1 {
		t.Fatalf("v4 events lost: %d, %v", events, err)
	}
	run, err := db.StartRestoreRun(ctx, catalog.RestoreRun{DriveID: drive.ID, SnapshotID: 1, MountPath: "/mnt/u", DestPath: "/srv/out", Selection: []string{"a"}})
	if err != nil {
		t.Fatalf("restore_runs unusable after migration: %v", err)
	}
	next := run
	next.Status, next.LastPath, next.FilesMissing = "complete", "upstream.txt", 1
	next.UpdatedAt = time.Now().UTC().Truncate(time.Second)
	next.CompletedAt = next.UpdatedAt
	if err := db.SaveRestoreProgress(ctx, run.UpdatedAt, next, []catalog.RestoreItem{{Path: "upstream.txt", Outcome: "missing",
		ExpectedHash: "sha256:ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad", Size: 3}}); err != nil {
		t.Fatal(err)
	}
	if events, err := db.DriveEvents(ctx, drive.ID, 10); err != nil || len(events) != 2 || events[0].Kind != catalog.EventRestored {
		t.Fatalf("restored event: %#v, %v", events, err)
	}
	if err := db.SaveRestoreProgress(ctx, run.UpdatedAt, next, nil); !errors.Is(err, catalog.ErrRestoreRunNotRunning) {
		t.Fatalf("a finished run was saved again: %v", err)
	}
	items, total, err := db.RestoreItems(ctx, run.ID, 10)
	if err != nil || total != 1 || items[0].Outcome != "missing" || len(items[0].Copies) != 0 {
		t.Fatalf("items = %#v, %d, %v", items, total, err)
	}
	if got, err := db.GetRestoreRun(ctx, run.ID); err != nil || got.Status != "complete" || got.Selection[0] != "a" || got.CompletedAt.IsZero() {
		t.Fatalf("run = %#v, %v", got, err)
	}
	if _, err := openRaw(t, path).Exec(`INSERT INTO restore_items(run_id, path, outcome, expected_hash, size) VALUES(?, 'x', 'ok', '', 0)`, run.ID); err == nil {
		t.Fatal("an unknown restore outcome was accepted")
	}
	assertCatalogIntegrity(t, path)

	raw := openRaw(t, path)
	if _, err := raw.Exec(`PRAGMA foreign_keys=ON; DELETE FROM drives WHERE id=?`, drive.ID); err != nil {
		t.Fatal(err)
	}
	var left int
	if err := raw.QueryRow(`SELECT (SELECT COUNT(*) FROM restore_runs) + (SELECT COUNT(*) FROM restore_items)`).Scan(&left); err != nil || left != 0 {
		t.Fatalf("restore rows left after deleting the drive: %d, %v", left, err)
	}
}

func TestStaleRestoreRunIsInterruptedAndResumable(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "catalog.db")
	db := openCatalog(t, path)
	drive, err := db.CreateDrive(ctx, catalog.NewDrive{Name: "Stale"})
	if err != nil {
		t.Fatal(err)
	}
	raw := openRaw(t, path)
	if _, err := raw.Exec(`INSERT INTO snapshots(id, drive_id, source_path, status, started_at) VALUES(1, ?, '/', 'complete', 1)`, drive.ID); err != nil {
		t.Fatal(err)
	}
	run, err := db.StartRestoreRun(ctx, catalog.RestoreRun{DriveID: drive.ID, SnapshotID: 1, DestPath: "/out"})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.ResumeRestoreRun(ctx, run.ID, "/mnt"); !errors.Is(err, catalog.ErrRestoreBusy) {
		t.Fatalf("resumed a live run: %v", err)
	}
	// The owner died ten minutes ago.
	if _, err := raw.Exec(`UPDATE restore_runs SET updated_at=updated_at-600 WHERE id=?`, run.ID); err != nil {
		t.Fatal(err)
	}
	if resumable, err := db.ResumableRestoreRun(ctx, drive.ID); err != nil || resumable.ID != run.ID {
		t.Fatalf("resumable = %#v, %v", resumable, err)
	}
	if err := db.ResumeRestoreRun(ctx, run.ID, "/mnt"); err != nil {
		t.Fatalf("resume an abandoned run: %v", err)
	}
	if got, _ := db.GetRestoreRun(ctx, run.ID); got.Status != "running" || got.MountPath != "/mnt" {
		t.Fatalf("resumed run = %#v", got)
	}
	if _, err := raw.Exec(`UPDATE restore_runs SET updated_at=updated_at-600 WHERE id=?`, run.ID); err != nil {
		t.Fatal(err)
	}
	// A new run takes over the abandoned one's lock and marks it interrupted.
	second, err := db.StartRestoreRun(ctx, catalog.RestoreRun{DriveID: drive.ID, SnapshotID: 1, DestPath: "/out"})
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := db.GetRestoreRun(ctx, run.ID); got.Status != "interrupted" || got.Failure == "" {
		t.Fatalf("abandoned run = %#v", got)
	}
	if err := db.ResumeRestoreRun(ctx, run.ID, "/mnt"); err == nil {
		t.Fatal("an older run was resumed after a newer one started")
	}
	if _, err := db.HeartbeatRestoreRun(ctx, second.ID, second.UpdatedAt.Add(-time.Hour)); !errors.Is(err, catalog.ErrRestoreRunNotRunning) {
		t.Fatalf("heartbeat with a stale owner stamp: %v", err)
	}
}

// Not parallel: it swaps the package-level publish functions. Restore sets a
// copy's mode and date before publishing; the O_EXCL copy fallback keeps them.
func TestPublishCopyFallbackKeepsModeAndTime(t *testing.T) {
	restore := catalog.SetLinkFileForTest(func(string, string) error { return errors.New("no hard links") })
	defer restore()
	dir := t.TempDir()
	temp, final := filepath.Join(dir, ".temp"), filepath.Join(dir, "final")
	if err := os.WriteFile(temp, []byte("data"), 0o640); err != nil {
		t.Fatal(err)
	}
	when := time.Date(2019, 4, 1, 10, 30, 0, 0, time.UTC)
	if err := os.Chtimes(temp, when, when); err != nil {
		t.Fatal(err)
	}
	if err := catalog.PublishNoReplace(temp, final); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(final)
	if err != nil || !info.ModTime().Equal(when) || (runtime.GOOS != "windows" && info.Mode().Perm() != 0o640) {
		t.Fatalf("published %v %v, %v", info.ModTime(), info.Mode(), err)
	}
	if err := catalog.PublishNoReplace(temp, final); !errors.Is(err, fs.ErrExist) {
		t.Fatalf("second publish: %v", err)
	}
}

// Not parallel: it swaps the package-level publish functions. Restore never
// uses the non-atomic copy: without rename or link it gets an error.
func TestPublishNoReplaceAtomicNeverCopies(t *testing.T) {
	restore := catalog.SetLinkFileForTest(func(string, string) error { return errors.New("no hard links") })
	defer restore()
	dir := t.TempDir()
	temp, final := filepath.Join(dir, ".temp"), filepath.Join(dir, "final")
	if err := os.WriteFile(temp, []byte("data"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := catalog.PublishNoReplaceAtomic(temp, final); !errors.Is(err, catalog.ErrNoAtomicPublish) {
		t.Fatalf("publish without rename or link: %v", err)
	}
	if _, err := os.Lstat(final); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("something was published: %v", err)
	}
}
