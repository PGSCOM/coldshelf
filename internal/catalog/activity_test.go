package catalog_test

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/CAOShurong/coldshelf/internal/catalog"
)

func TestSpaceOverTimeGroupsLatestFilesByModificationDate(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db, err := catalog.Open(filepath.Join(t.TempDir(), "catalog.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	zone := time.FixedZone("CET", 3600)
	now := time.Date(2026, 12, 4, 10, 0, 0, 0, zone)
	file := func(name string, size int64, at time.Time) catalog.Entry {
		return catalog.Entry{Path: name, Name: name, Extension: "bin", Kind: "file", Size: size, ModifiedAt: at}
	}
	drive, err := db.CreateDrive(ctx, catalog.NewDrive{Name: "A"})
	if err != nil {
		t.Fatal(err)
	}
	writeSnapshot(t, db, drive.ID, []catalog.Entry{file("old.bin", 999, now)}) // replaced below: must not count
	writeSnapshot(t, db, drive.ID, []catalog.Entry{
		file("today.bin", 10, now.Add(-time.Hour)),
		// 23:30 local on 3 Dec is 22:30 UTC: still the 3rd in the local calendar.
		file("late.bin", 20, time.Date(2026, 12, 3, 23, 30, 0, 0, zone)),
		file("early.bin", 5, time.Date(2026, 12, 3, 0, 30, 0, 0, zone)),
		file("year-ago.bin", 7, time.Date(2025, 2, 10, 12, 0, 0, 0, zone)),
		file("future.bin", 1000, now.Add(48*time.Hour)),
		{Path: "dir", Name: "dir", Kind: "directory", ModifiedAt: now},
		{Path: "undated.bin", Name: "undated.bin", Kind: "file", Size: 3},
	})

	week, err := db.SpaceOverTime(ctx, "7d", now)
	if err != nil {
		t.Fatal(err)
	}
	if len(week) != 7 || week[0].Start != "2026-11-28" || week[6].Start != "2026-12-04" {
		t.Fatalf("7d buckets = %#v", week)
	}
	if week[5] != (catalog.SpaceBucket{Start: "2026-12-03", Files: 2, Bytes: 25}) || week[6] != (catalog.SpaceBucket{Start: "2026-12-04", Files: 1, Bytes: 10}) || week[0].Files != 0 {
		t.Fatalf("7d buckets = %#v", week)
	}

	months, err := db.SpaceOverTime(ctx, "12m", now)
	if err != nil {
		t.Fatal(err)
	}
	if len(months) != 12 || months[0].Start != "2026-01" || months[11] != (catalog.SpaceBucket{Start: "2026-12", Files: 3, Bytes: 35}) {
		t.Fatalf("12m buckets = %#v", months)
	}

	years, err := db.SpaceOverTime(ctx, "all", now)
	if err != nil {
		t.Fatal(err)
	}
	want := []catalog.SpaceBucket{{Start: "2025", Files: 1, Bytes: 7}, {Start: "2026", Files: 3, Bytes: 35}}
	if len(years) != 2 || years[0] != want[0] || years[1] != want[1] {
		t.Fatalf("all buckets = %#v, want %#v", years, want)
	}

	if _, err := db.SpaceOverTime(ctx, "3w", now); err == nil {
		t.Fatal("an unknown period was accepted")
	}
}

func TestSpaceOverTimeOfAnEmptyCatalog(t *testing.T) {
	t.Parallel()
	db, err := catalog.Open(filepath.Join(t.TempDir(), "catalog.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if got, err := db.SpaceOverTime(context.Background(), "all", time.Now()); err != nil || len(got) != 0 {
		t.Fatalf("all = %#v, %v", got, err)
	}
	if got, err := db.SpaceOverTime(context.Background(), "30d", time.Now()); err != nil || len(got) != 30 {
		t.Fatalf("30d = %d buckets, %v", len(got), err)
	}
}
