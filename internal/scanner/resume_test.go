package scanner_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/CAOShurong/coldshelf/internal/catalog"
	"github.com/CAOShurong/coldshelf/internal/scanner"
)

// scanRun runs one scan (new or resumed) of root into drive, stopping it
// after stopAfter yields (0: never). stop is "interrupt" (Ctrl-C: the
// cancelled scan is recorded interrupted), "crash" (the process dies: the
// writer is abandoned with its unflushed batch) or "unplug" (the root is
// renamed away: the scan fails).
func scanRun(t *testing.T, c *catalog.Catalog, driveID, root string, resume bool, stopAfter int, stop string) (*catalog.SnapshotWriter, error) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	options := catalog.ScanOptions{HashMode: string(scanner.HashFull), BatchRows: 7, BatchEvery: time.Hour}
	var writer *catalog.SnapshotWriter
	var err error
	if resume {
		writer, err = c.ResumeScan(ctx, driveID, root, options)
	} else {
		writer, err = c.StartScan(ctx, driveID, root, options)
	}
	if err != nil {
		return nil, err
	}
	n := 0
	crashed := errors.New("crashed")
	_, scanErr := scanner.Scan(ctx, root, scanner.Options{HashMode: scanner.HashFull, Skip: writer.Has}, func(entry catalog.Entry) error {
		if err := writer.Add(entry); err != nil {
			return err
		}
		if n++; n == stopAfter {
			switch stop {
			case "interrupt":
				cancel()
			case "crash":
				return crashed
			case "unplug":
				return os.Rename(root, root+"-unplugged")
			}
		}
		return nil
	}, nil, writer.AddError)
	switch {
	case errors.Is(scanErr, crashed):
	case scanErr != nil && ctx.Err() != nil:
		if err := writer.Interrupt(scanErr); err != nil {
			t.Fatal(err)
		}
	case scanErr != nil:
		if err := writer.Fail(scanErr); err != nil {
			t.Fatal(err)
		}
	default:
		if _, err := writer.Complete(); err != nil {
			t.Fatal(err)
		}
	}
	return writer, scanErr
}

// snapshotRows is every stored column of a snapshot's entries, in path order.
func snapshotRows(t *testing.T, path string, snapshotID int64) []string {
	t.Helper()
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	rows, err := raw.Query(`SELECT path, parent_path, name, extension, kind, size, modified_at, hash, hidden
		FROM entries WHERE snapshot_id=? ORDER BY path`, snapshotID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var p, parent, name, ext, kind, hash string
		var size, modified, hidden int64
		if err := rows.Scan(&p, &parent, &name, &ext, &kind, &size, &modified, &hash, &hidden); err != nil {
			t.Fatal(err)
		}
		out = append(out, fmt.Sprint(p, "|", parent, "|", name, "|", ext, "|", kind, "|", size, "|", modified, "|", hash, "|", hidden))
	}
	return out
}

// abandon makes a crashed scan's heartbeat stale, as five minutes of
// silence would.
func abandon(t *testing.T, path string, snapshotID int64) {
	t.Helper()
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	if _, err := raw.Exec(`UPDATE scan_runs SET updated_at=? WHERE snapshot_id=?`,
		time.Now().Add(-catalog.VerifyStaleAfter-time.Minute).Unix(), snapshotID); err != nil {
		t.Fatal(err)
	}
}

func TestInterruptedAndResumedScanEqualsACleanScan(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := makeDriveTree(t)
	permissions := runtime.GOOS != "windows" && os.Geteuid() != 0
	if permissions {
		// One unreadable file (a hash error) and one unlistable directory (a
		// walk error that every resumed walk meets again).
		chmodRestored(t, filepath.Join(root, "d0", "file-07.txt"), 0)
		chmodRestored(t, filepath.Join(root, "d1"), 0)
	}
	c, clean := openTestCatalog(t, root)
	resumed, err := c.CreateDrive(ctx, catalog.NewDrive{Name: "resumed"})
	if err != nil {
		t.Fatal(err)
	}
	dbPath := c.Path()

	cleanWriter, err := scanRun(t, c, clean.ID, root, false, 0, "")
	if err != nil {
		t.Fatal(err)
	}
	want := snapshotRows(t, dbPath, cleanWriter.ID())
	wantSnapshot, _ := c.GetSnapshot(ctx, cleanWriter.ID())

	// Ctrl-C, then a crash with an unflushed batch, then a clean finish.
	first, err := scanRun(t, c, resumed.ID, root, false, 40, "interrupt")
	if err == nil {
		t.Fatal("the interrupted scan finished")
	}
	if snapshot, _ := c.GetSnapshot(ctx, first.ID()); snapshot.Status != "scanning" {
		t.Fatalf("interrupted snapshot is %s", snapshot.Status)
	}
	if got := len(snapshotRows(t, dbPath, first.ID())); got == 0 || got >= len(want) {
		t.Fatalf("interrupted scan stored %d of %d entries", got, len(want))
	}
	second, err := scanRun(t, c, resumed.ID, root, true, 30, "crash")
	if err == nil || second.ID() != first.ID() {
		t.Fatalf("crashed resume: %v, snapshot %d", err, second.ID())
	}
	if _, err := scanRun(t, c, resumed.ID, root, true, 0, ""); !errors.Is(err, catalog.ErrScanBusy) {
		t.Fatalf("resume over a live heartbeat: %v", err)
	}
	abandon(t, dbPath, first.ID())
	last, err := scanRun(t, c, resumed.ID, root, true, 0, "")
	if err != nil || last.ID() != first.ID() {
		t.Fatalf("final resume: %v", err)
	}

	if got := snapshotRows(t, dbPath, first.ID()); !reflect.DeepEqual(got, want) {
		t.Fatalf("resumed snapshot differs from a clean scan:\ngot  %d rows\nwant %d rows", len(got), len(want))
	}
	gotSnapshot, err := c.GetSnapshot(ctx, first.ID())
	if err != nil || gotSnapshot.Status != "complete" || gotSnapshot.FileCount != wantSnapshot.FileCount ||
		gotSnapshot.DirectoryCount != wantSnapshot.DirectoryCount || gotSnapshot.TotalBytes != wantSnapshot.TotalBytes ||
		gotSnapshot.ErrorCount != wantSnapshot.ErrorCount {
		t.Fatalf("resumed snapshot %#v, clean %#v", gotSnapshot, wantSnapshot)
	}
	wantErrors, _ := c.SnapshotErrors(ctx, cleanWriter.ID(), 0)
	gotErrors, _ := c.SnapshotErrors(ctx, first.ID(), 0)
	if !reflect.DeepEqual(gotErrors.Errors, wantErrors.Errors) || (permissions && len(gotErrors.Errors) != 2) {
		t.Fatalf("scan errors: resumed %#v, clean %#v", gotErrors.Errors, wantErrors.Errors)
	}
	drive, err := c.GetDrive(ctx, resumed.ID)
	if err != nil || drive.LatestSnapshotID == nil || *drive.LatestSnapshotID != first.ID() {
		t.Fatalf("resumed scan is not the latest: %#v, %v", drive, err)
	}
	// FTS holds each entry once: one hit per drive.
	hits, err := c.Search(ctx, "needle", "", 10)
	if err != nil || len(hits) != 2 {
		t.Fatalf("search after resume: %#v, %v", hits, err)
	}
	// Nothing is left to resume.
	if _, err := scanRun(t, c, resumed.ID, root, true, 0, ""); err == nil || !strings.Contains(err.Error(), "nothing to resume") {
		t.Fatalf("resume of a complete scan: %v", err)
	}
}

func TestResumeRefusesOtherOptions(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := makeDriveTree(t)
	c, drive := openTestCatalog(t, root)
	writer, _ := scanRun(t, c, drive.ID, root, false, 20, "interrupt")
	for name, options := range map[string]catalog.ScanOptions{
		"hash mode": {HashMode: "quick"},
		"excludes":  {HashMode: "full", Exclude: []string{"d2/**"}},
	} {
		if _, err := c.ResumeScan(ctx, drive.ID, root, options); err == nil || !strings.Contains(err.Error(), "different options") {
			t.Fatalf("%s: resume accepted: %v", name, err)
		}
	}
	if _, err := c.ResumeScan(ctx, drive.ID, filepath.Join(root, "d0"), catalog.ScanOptions{HashMode: "full"}); err == nil || !strings.Contains(err.Error(), "different options") {
		t.Fatalf("another root: resume accepted: %v", err)
	}
	// The refusals changed nothing: the same options still resume.
	if _, err := scanRun(t, c, drive.ID, root, true, 0, ""); err != nil {
		t.Fatal(err)
	}
	if snapshot, err := c.GetSnapshot(ctx, writer.ID()); err != nil || snapshot.Status != "complete" || snapshot.FileCount != 150 {
		t.Fatalf("resumed: %#v, %v", snapshot, err)
	}
}

func TestLostRootDuringResumeFailsTheScan(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := makeDriveTree(t)
	c, drive := openTestCatalog(t, root)
	baseline, err := scanRun(t, c, drive.ID, root, false, 0, "")
	if err != nil {
		t.Fatal(err)
	}
	first, _ := scanRun(t, c, drive.ID, root, false, 40, "interrupt")
	if _, err := scanRun(t, c, drive.ID, root, true, 20, "unplug"); !errors.Is(err, scanner.ErrRootUnavailable) {
		t.Fatalf("expected ErrRootUnavailable, got %v", err)
	}
	snapshot, err := c.GetSnapshot(ctx, first.ID())
	if err != nil || snapshot.Status != "failed" {
		t.Fatalf("snapshot after losing the root: %#v, %v", snapshot, err)
	}
	if rows := snapshotRows(t, c.Path(), first.ID()); len(rows) != 0 {
		t.Fatalf("a failed scan kept %d partial entries", len(rows))
	}
	if got, err := c.GetDrive(ctx, drive.ID); err != nil || *got.LatestSnapshotID != baseline.ID() || got.FileCount != 150 {
		t.Fatalf("latest snapshot changed: %#v, %v", got, err)
	}
	if err := os.Rename(root+"-unplugged", root); err != nil {
		t.Fatal(err)
	}
	if _, err := c.ResumeScan(ctx, drive.ID, root, catalog.ScanOptions{HashMode: "full"}); err == nil || !strings.Contains(err.Error(), "nothing to resume") {
		t.Fatalf("a failed scan was resumable: %v", err)
	}
}
