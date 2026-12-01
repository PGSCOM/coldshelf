package catalog_test

import (
	"context"
	"errors"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/CAOShurong/coldshelf/internal/catalog"
	"github.com/CAOShurong/coldshelf/internal/device"
)

func entryIn(dir, name, hash string, size int64) catalog.Entry {
	path := name
	if dir != "" {
		path = dir + "/" + name
	}
	return catalog.Entry{Path: path, ParentPath: dir, Name: name, Kind: "file", Hash: hash, Size: size}
}

func TestMigrationCheck(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := openCatalog(t, filepath.Join(t.TempDir(), "catalog.db"))
	drive := func(name string, entries ...catalog.Entry) catalog.Drive {
		created, err := db.CreateDrive(ctx, catalog.NewDrive{Name: name})
		if err != nil {
			t.Fatal(err)
		}
		if entries != nil {
			writeSnapshot(t, db, created.ID, entries)
		}
		return created
	}
	oldFiles := []catalog.Entry{
		entryIn("", "a.txt", "sha256:a", 1), entryIn("docs", "b.txt", "sha256:b", 2),
		{Path: "docs", Name: "docs", Kind: "directory"}, {Path: "link", Name: "link", Kind: "symlink"},
	}
	old := drive("Old", oldFiles...)
	exact := drive("Exact", entryIn("", "a.txt", "sha256:a", 1), entryIn("docs", "b.txt", "sha256:b", 2), entryIn("", "extra", "sha256:x", 9))

	report, err := db.MigrationCheck(ctx, old.ID, exact.ID, false, 10)
	if err != nil || !report.Passed() || report.Files != 2 || report.Verified != 2 || report.Bytes != 3 || len(report.Problems) != 0 {
		t.Fatalf("exact copy: %v %+v", err, report)
	}

	// Each failure kind, listed in path order, limited.
	messy := drive("Old2",
		entryIn("", "a.txt", "sha256:a", 1), entryIn("", "b.txt", "sha256:b", 2), entryIn("", "c.txt", "sha256:c", 3),
		entryIn("", "d.txt", "sha256:d", 4), entryIn("", "e.txt", "quick:e", 5), entryIn("moved", "f.txt", "sha256:f", 6))
	partial := drive("Partial",
		entryIn("", "a.txt", "sha256:a", 1), entryIn("", "b.txt", "sha256:other", 2), entryIn("", "c.txt", "", 3),
		entryIn("", "e.txt", "sha256:e", 5), entryIn("", "f.txt", "sha256:f", 6))
	report, err = db.MigrationCheck(ctx, messy.ID, partial.ID, false, 3)
	if err != nil || report.Passed() {
		t.Fatalf("partial: %v %+v", err, report)
	}
	got := [5]int64{report.Verified, report.Missing, report.Different, report.UnhashedOld, report.UnhashedNew}
	if got != [5]int64{1, 2, 1, 1, 1} || report.MoreProblems != 2 {
		t.Fatalf("partial counts %v, more %d", got, report.MoreProblems)
	}
	want := []catalog.MigrationItem{{"b.txt", 2, catalog.MigrationDifferent}, {"c.txt", 3, catalog.MigrationUnhashedNew}, {"d.txt", 4, catalog.MigrationMissing}}
	if !reflect.DeepEqual(report.Problems, want) {
		t.Fatalf("problems %+v", report.Problems)
	}
	// --any-path finds moved/f.txt at f.txt; the rest stay problems.
	report, err = db.MigrationCheck(ctx, messy.ID, partial.ID, true, 10)
	if err != nil || report.Verified != 2 || report.Missing != 1 || report.Passed() {
		t.Fatalf("any path: %v %+v", err, report)
	}

	// Refusals: same drive, same physical disk, no complete scan.
	if _, err := db.MigrationCheck(ctx, old.ID, old.ID, false, 10); !errors.Is(err, catalog.ErrSameDisk) {
		t.Fatalf("same drive: %v", err)
	}
	record(t, db, old.ID, device.Identity{Kind: device.DiskSerial, Value: "S1"}, device.Identity{Kind: device.FSUUID, Value: "u1"})
	record(t, db, exact.ID, device.Identity{Kind: device.DiskSerial, Value: "S1"}, device.Identity{Kind: device.FSUUID, Value: "u2"})
	if _, err := db.MigrationCheck(ctx, old.ID, exact.ID, false, 10); !errors.Is(err, catalog.ErrSameDisk) {
		t.Fatalf("same disk: %v", err)
	}
	// A clone carrying the same filesystem UUID on another disk is a migration.
	clone := drive("Clone", oldFiles...)
	record(t, db, clone.ID, device.Identity{Kind: device.DiskSerial, Value: "S2"}, device.Identity{Kind: device.FSUUID, Value: "u1"})
	if report, err := db.MigrationCheck(ctx, old.ID, clone.ID, false, 10); err != nil || !report.Passed() {
		t.Fatalf("clone on another disk: %v %+v", err, report)
	}
	if _, err := db.MigrationCheck(ctx, old.ID, drive("Unscanned").ID, false, 10); err == nil {
		t.Fatal("a drive without a complete scan was compared")
	}
	// An old drive with no files never passes.
	if report, err := db.MigrationCheck(ctx, drive("Empty", catalog.Entry{Path: "d", Name: "d", Kind: "directory"}).ID, exact.ID, false, 10); err != nil || report.Passed() {
		t.Fatalf("empty old drive: %v %+v", err, report)
	}
}

// A retirement refuses when either drive was rescanned after the check.
func TestRetireReplacementMustBeCurrent(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := openCatalog(t, filepath.Join(t.TempDir(), "catalog.db"))
	var drives []catalog.Drive
	var snapshots []int64
	for _, name := range []string{"Old", "New"} {
		created, err := db.CreateDrive(ctx, catalog.NewDrive{Name: name})
		if err != nil {
			t.Fatal(err)
		}
		drives = append(drives, created)
		snapshots = append(snapshots, writeSnapshot(t, db, created.ID, []catalog.Entry{entryIn("", "a", "sha256:a", 1)}).ID)
	}
	retired := true
	replacement := catalog.Replacement{Drive: catalog.DriveRef{ID: drives[1].ID, Name: "New"}, OldSnapshot: snapshots[0], NewSnapshot: snapshots[1]}
	writeSnapshot(t, db, drives[1].ID, []catalog.Entry{entryIn("", "a", "quick:a", 1)})
	if _, err := db.SetDrivePolicy(ctx, drives[0].ID, catalog.PolicyPatch{Retired: &retired, ReplacedBy: &replacement}); !errors.Is(err, catalog.ErrMigrationStale) {
		t.Fatalf("stale: %v", err)
	}
	if policy, _ := db.GetDrivePolicy(ctx, drives[0].ID); policy.Retired() {
		t.Fatal("retired on a stale check")
	}
}
