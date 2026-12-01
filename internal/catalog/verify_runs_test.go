package catalog_test

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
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
	if got := metadataValue(t, path, "preservation_schema_version"); got != "10" {
		t.Fatalf("preservation_schema_version = %q, want 10", got)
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

// backdateVerifyRun moves a run's heartbeat into the past, as if its process
// had died that long ago.
func backdateVerifyRun(t *testing.T, path string, id int64, age time.Duration) {
	t.Helper()
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	if _, err := raw.Exec(`UPDATE verify_runs SET updated_at=updated_at-? WHERE id=?`, int64(age/time.Second), id); err != nil {
		t.Fatal(err)
	}
}

func TestOnlyAnAbandonedVerifyRunGivesWayToANewOne(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "catalog.db")
	db := openCatalog(t, path)
	drive, err := db.CreateDrive(ctx, catalog.NewDrive{Name: "Twice"})
	if err != nil {
		t.Fatal(err)
	}
	snapshot := writeSnapshot(t, db, drive.ID, []catalog.Entry{{Path: "a", Name: "a", Kind: "file"}})
	first, err := db.StartVerifyRun(ctx, drive.ID, snapshot.ID, "/mnt/a")
	if err != nil {
		t.Fatal(err)
	}
	// A second process (another catalog handle) sees a live run and refuses,
	// both to start and to resume it.
	other := openCatalog(t, path)
	if _, err := other.StartVerifyRun(ctx, drive.ID, snapshot.ID, "/mnt/a"); !errors.Is(err, catalog.ErrVerifyBusy) {
		t.Fatalf("start over a live run: %v", err)
	}
	if err := other.ResumeVerifyRun(ctx, first.ID, "/mnt/a"); !errors.Is(err, catalog.ErrVerifyBusy) {
		t.Fatalf("resume of a live run: %v", err)
	}
	// One second short of stale it still counts as alive.
	backdateVerifyRun(t, path, first.ID, catalog.VerifyStaleAfter-2*time.Second)
	if _, err := other.StartVerifyRun(ctx, drive.ID, snapshot.ID, "/mnt/a"); !errors.Is(err, catalog.ErrVerifyBusy) {
		t.Fatalf("start over a run with a recent heartbeat: %v", err)
	}
	backdateVerifyRun(t, path, first.ID, 3*time.Second)
	second, err := other.StartVerifyRun(ctx, drive.ID, snapshot.ID, "/mnt/a")
	if err != nil {
		t.Fatal(err)
	}
	runs, err := db.ListVerifyRuns(ctx, drive.ID, 10)
	if err != nil || len(runs) != 2 || runs[0].ID != second.ID || runs[0].Status != "running" ||
		runs[1].Status != "interrupted" || runs[1].Failure == "" {
		t.Fatalf("runs: %#v, %v", runs, err)
	}
	// The abandoned run can no longer write progress or heartbeats.
	first.FilesOK = 99
	if err := db.SaveVerifyProgress(ctx, first.UpdatedAt, first, nil); !errors.Is(err, catalog.ErrVerifyRunNotRunning) {
		t.Fatalf("an interrupted run accepted progress: %v", err)
	}
	if _, err := db.HeartbeatVerifyRun(ctx, first.ID, first.UpdatedAt); !errors.Is(err, catalog.ErrVerifyRunNotRunning) {
		t.Fatalf("an interrupted run accepted a heartbeat: %v", err)
	}
	if resumable, err := db.ResumableVerifyRun(ctx, drive.ID); err != nil || resumable.ID != second.ID {
		t.Fatalf("resumable run: %#v, %v", resumable, err)
	}
}

func TestAHeartbeatFarInTheFutureIsAbandoned(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "catalog.db")
	db := openCatalog(t, path)
	drive, err := db.CreateDrive(ctx, catalog.NewDrive{Name: "Clock skew"})
	if err != nil {
		t.Fatal(err)
	}
	snapshot := writeSnapshot(t, db, drive.ID, []catalog.Entry{{Path: "a", Name: "a", Kind: "file"}})
	run, err := db.StartVerifyRun(ctx, drive.ID, snapshot.ID, "/mnt/a")
	if err != nil {
		t.Fatal(err)
	}
	// Written two minutes ahead of the clock: still a live owner, and the
	// message says so instead of claiming "0s ago".
	backdateVerifyRun(t, path, run.ID, -2*time.Minute)
	if err := db.ResumeVerifyRun(ctx, run.ID, "/mnt/a"); !errors.Is(err, catalog.ErrVerifyBusy) || !strings.Contains(err.Error(), "ahead of this clock") {
		t.Fatalf("resume over a heartbeat slightly ahead: %v", err)
	}
	// Written a day ahead, then the clock was corrected and the process died:
	// abandoned now, for resume and for a new run alike.
	backdateVerifyRun(t, path, run.ID, -24*time.Hour)
	if err := db.ResumeVerifyRun(ctx, run.ID, "/mnt/b"); err != nil {
		t.Fatalf("resume over a heartbeat a day ahead: %v", err)
	}
	backdateVerifyRun(t, path, run.ID, -24*time.Hour)
	if _, err := db.StartVerifyRun(ctx, drive.ID, snapshot.ID, "/mnt/a"); err != nil {
		t.Fatalf("start over a heartbeat a day ahead: %v", err)
	}
	if old, err := db.GetVerifyRun(ctx, run.ID); err != nil || old.Status != "interrupted" {
		t.Fatalf("future-dated run: %#v, %v", old, err)
	}
}

func TestStartingWhileACatalogWriterHoldsTheLockIsCatalogBusy(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "catalog.db")
	db := openCatalog(t, path)
	drive, err := db.CreateDrive(ctx, catalog.NewDrive{Name: "Locked"})
	if err != nil {
		t.Fatal(err)
	}
	snapshot := writeSnapshot(t, db, drive.ID, []catalog.Entry{{Path: "a", Name: "a", Kind: "file"}})
	holder, err := openCatalog(t, path).StartSnapshot(ctx, drive.ID, "/mnt/a", "none")
	if err != nil {
		t.Fatal(err)
	}
	if err := holder.Add(catalog.Entry{Path: "held", Name: "held", Kind: "file"}); err != nil {
		t.Fatal(err)
	}
	defer holder.Fail(errors.New("released"))
	if _, err := db.StartVerifyRun(ctx, drive.ID, snapshot.ID, "/mnt/a"); !errors.Is(err, catalog.ErrCatalogBusy) {
		t.Fatalf("start while a scan holds the catalog: %v", err)
	}
}

func TestATakenOverRunRejectsItsFormerOwner(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "catalog.db")
	db := openCatalog(t, path)
	drive, err := db.CreateDrive(ctx, catalog.NewDrive{Name: "Hung"})
	if err != nil {
		t.Fatal(err)
	}
	snapshot := writeSnapshot(t, db, drive.ID, []catalog.Entry{{Path: "a", Name: "a", Kind: "file"}})
	run, err := db.StartVerifyRun(ctx, drive.ID, snapshot.ID, "/mnt/a")
	if err != nil {
		t.Fatal(err)
	}
	beat, err := db.HeartbeatVerifyRun(ctx, run.ID, run.UpdatedAt)
	if err != nil {
		t.Fatal(err)
	}
	// The owner hangs on a read; another process resumes the abandoned run.
	// (Back-dating moves the owner's last write with it, as real time would.)
	backdateVerifyRun(t, path, run.ID, catalog.VerifyStaleAfter+time.Second)
	beat = beat.Add(-catalog.VerifyStaleAfter - time.Second)
	if err := openCatalog(t, path).ResumeVerifyRun(ctx, run.ID, "/mnt/b"); err != nil {
		t.Fatal(err)
	}
	// When the old owner wakes up, neither its heartbeat nor its save lands.
	if _, err := db.HeartbeatVerifyRun(ctx, run.ID, beat); !errors.Is(err, catalog.ErrVerifyRunNotRunning) {
		t.Fatalf("former owner heartbeat: %v", err)
	}
	stale := run
	stale.FilesOK, stale.UpdatedAt = 42, time.Now().UTC().Truncate(time.Second)
	if err := db.SaveVerifyProgress(ctx, beat, stale, nil); !errors.Is(err, catalog.ErrVerifyRunNotRunning) {
		t.Fatalf("former owner save: %v", err)
	}
	if current, err := db.GetVerifyRun(ctx, run.ID); err != nil || current.FilesOK != 0 || current.MountPath != "/mnt/b" || current.Status != "running" {
		t.Fatalf("taken-over run changed: %#v, %v", current, err)
	}
}

func TestVerifyTotalsCountFilesAndHashedBytes(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := openCatalog(t, filepath.Join(t.TempDir(), "catalog.db"))
	drive, err := db.CreateDrive(ctx, catalog.NewDrive{Name: "Totals"})
	if err != nil {
		t.Fatal(err)
	}
	snapshot := writeSnapshot(t, db, drive.ID, []catalog.Entry{
		{Path: "a", Name: "a", Kind: "file", Size: 10, Hash: "sha256:aa"},
		{Path: "b", Name: "b", Kind: "file", Size: 20, Hash: "quick:bb"},
		{Path: "c", Name: "c", Kind: "file", Size: 30},
		{Path: "d", Name: "d", Kind: "directory"},
	})
	files, bytes, err := db.VerifyTotals(ctx, snapshot.ID)
	if err != nil || files != 3 || bytes != 10 {
		t.Fatalf("totals: %d files, %d bytes, %v", files, bytes, err)
	}
}
