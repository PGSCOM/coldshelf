package catalog_test

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/CAOShurong/coldshelf/internal/catalog"
)

func file(path, hash string, size int64) catalog.Entry {
	return catalog.Entry{Path: path, Name: filepath.Base(path), Kind: "file", Hash: hash, Size: size}
}

func TestRedundancyCountsDistinctValidCopies(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := openCatalog(t, filepath.Join(t.TempDir(), "catalog.db"))
	drive := func(name string, patch catalog.PolicyPatch) catalog.Drive {
		created, err := db.CreateDrive(ctx, catalog.NewDrive{Name: name})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.SetDrivePolicy(ctx, created.ID, patch); err != nil {
			t.Fatal(err)
		}
		return created
	}
	a := drive("A", catalog.PolicyPatch{})
	b := drive("B", catalog.PolicyPatch{Site: ptr("offsite")})
	c := drive("C", catalog.PolicyPatch{MediaType: ptr("ssd")})
	r := drive("R", catalog.PolicyPatch{})
	drive("Empty", catalog.PolicyPatch{}) // never scanned

	// An older snapshot of A holds a content that is gone from the latest one.
	writeSnapshot(t, db, a.ID, []catalog.Entry{file("old.bin", "sha256:old", 900)})
	writeSnapshot(t, db, a.ID, []catalog.Entry{
		file("x.bin", "sha256:x", 1), file("y1.bin", "sha256:y", 100), file("dir/y2.bin", "sha256:y", 100),
		file("z.bin", "sha256:z", 2), file("d.bin", "sha256:d", 300), file("same.txt", "sha256:s1", 10),
		file("unhashed.txt", "", 7), {Path: "dir", Name: "dir", Kind: "directory"},
	})
	bSnapshot := writeSnapshot(t, db, b.ID, []catalog.Entry{
		file("x.bin", "sha256:x", 1), file("z.bin", "sha256:z", 2), file("d.bin", "sha256:d", 300), file("same.txt", "sha256:s2", 20),
	})
	writeSnapshot(t, db, c.ID, []catalog.Entry{file("x.bin", "sha256:x", 1), file("q.bin", "quick:q", 5)})
	writeSnapshot(t, db, r.ID, []catalog.Entry{file("r.bin", "sha256:r", 500), file("r.txt", "", 3)})
	if _, err := db.SetDrivePolicy(ctx, r.ID, catalog.PolicyPatch{Retired: ptr(true)}); err != nil {
		t.Fatal(err)
	}
	// Verification found B's copy of d corrupt: it is not a copy.
	finishRun(t, db, b.ID, bSnapshot.ID, "complete", time.Now(), catalog.VerifyResult{Path: "d.bin", Outcome: "corrupt", ExpectedHash: "sha256:d", ExpectedSize: 300})

	report, err := db.Redundancy(ctx, 2, 2)
	if err != nil {
		t.Fatal(err)
	}
	check := func(name string, got, want catalog.Totals) {
		t.Helper()
		if got != want {
			t.Errorf("%s = %+v, want %+v", name, got, want)
		}
	}
	if report.Drives != 3 || report.OffsiteDrives != 1 || !slices.Equal(report.MediaTypes, []string{"hdd", "ssd"}) {
		t.Errorf("fleet: %d drives, %d offsite, media %v", report.Drives, report.OffsiteDrives, report.MediaTypes)
	}
	check("hashed", report.Hashed, catalog.Totals{Contents: 7, Files: 10, Bytes: 1 + 100 + 2 + 300 + 10 + 20 + 500})
	check("under", report.UnderMin, catalog.Totals{Contents: 5, Files: 5, Bytes: 100 + 300 + 10 + 20 + 500})
	check("single", report.SingleCopy, catalog.Totals{Contents: 4, Files: 5, Bytes: 100 + 300 + 10 + 20})
	check("no valid copy", report.NoValidCopy, catalog.Totals{Contents: 1, Files: 0, Bytes: 500})
	check("3-2-1", report.ThreeTwoOne.Met, catalog.Totals{Contents: 1, Files: 3, Bytes: 1})
	if got := report.ThreeTwoOne; got.ThreeDrives != 1 || got.TwoMedia != 1 || got.Offsite != 3 {
		t.Errorf("3-2-1 rules: %+v", got)
	}
	if report.Unknown != (catalog.FileTotals{Files: 2, Bytes: 12}) {
		t.Errorf("unknown = %+v", report.Unknown)
	}
	perDrive := map[string]catalog.DriveRedundancy{}
	for _, item := range report.PerDrive {
		perDrive[item.Drive.Name] = item
	}
	if len(perDrive) != 3 {
		t.Fatalf("per drive: %+v", report.PerDrive)
	}
	check("only on A", perDrive["A"].OnlyHere, catalog.Totals{Contents: 3, Files: 4, Bytes: 100 + 300 + 10})
	check("only on B", perDrive["B"].OnlyHere, catalog.Totals{Contents: 1, Files: 1, Bytes: 20})
	check("only on C", perDrive["C"].OnlyHere, catalog.Totals{})
	if perDrive["A"].Unknown.Files != 1 || perDrive["C"].Unknown.Files != 1 {
		t.Errorf("unknown per drive: %+v", report.PerDrive)
	}

	// The list is largest first and capped at the limit.
	if len(report.Under) != 2 || report.Under[0].Hash != "sha256:r" || report.Under[1].Hash != "sha256:d" {
		t.Fatalf("under: %+v", report.Under)
	}
	if got := report.Under[0]; got.Copies != 0 || len(got.Locations) != 1 || !got.Locations[0].Retired || got.Locations[0].Path != "r.bin" {
		t.Errorf("retired-only content: %+v", got)
	}
	if got := report.Under[1]; got.Copies != 1 || got.DriveNames() != "A, B (damaged)" {
		t.Errorf("damaged copy: %+v (%s)", got, got.DriveNames())
	}
	if limited, err := db.Redundancy(ctx, 2, 1); err != nil || len(limited.Under) != 1 || limited.Under[0].Hash != "sha256:r" {
		t.Fatalf("limit 1: %+v, %v", limited.Under, err)
	}

	// A newer clean verification of B makes its copy count again.
	finishRun(t, db, b.ID, bSnapshot.ID, "complete", time.Now())
	report, err = db.Redundancy(ctx, 3, 10)
	if err != nil {
		t.Fatal(err)
	}
	check("single after clean verify", report.SingleCopy, catalog.Totals{Contents: 3, Files: 4, Bytes: 100 + 10 + 20})
	// With 3 required copies, everything but x is under.
	check("under 3", report.UnderMin, catalog.Totals{Contents: 6, Files: 8, Bytes: 100 + 2 + 300 + 10 + 20 + 500})
}

func TestRedundancyOfEmptyCatalog(t *testing.T) {
	t.Parallel()
	db := openCatalog(t, filepath.Join(t.TempDir(), "catalog.db"))
	report, err := db.Redundancy(context.Background(), 0, 0)
	if err != nil || report.MinCopies != 2 || report.Hashed.Contents != 0 || report.Under == nil || report.PerDrive == nil {
		t.Fatalf("empty report: %+v, %v", report, err)
	}
}

// BenchmarkRedundancyScale spreads COLDSHELF_BENCH_ENTRIES files over three
// drives (A holds half, B copies half of A's, C the rest with a fifth
// unhashed) and times one full report:
// COLDSHELF_BENCH_ENTRIES=1000000 go test -run '^$' -bench '^BenchmarkRedundancyScale$' -benchtime=1x ./internal/catalog
func BenchmarkRedundancyScale(b *testing.B) {
	if b.N != 1 {
		b.Fatalf("run this fixture with -benchtime=1x; got b.N=%d", b.N)
	}
	entries := configuredScaleEntries(b)
	ctx := context.Background()
	db, err := catalog.Open(filepath.Join(b.TempDir(), "redundancy-scale.db"))
	if err != nil {
		b.Fatal(err)
	}
	defer db.Close()
	plan := []struct {
		name        string
		first, last int
	}{{"A", 0, entries / 2}, {"B", 0, entries / 4}, {"C", entries / 2, entries - entries/4}}
	unhashed := 0
	for _, part := range plan {
		drive, err := db.CreateDrive(ctx, catalog.NewDrive{Name: part.name})
		if err != nil {
			b.Fatal(err)
		}
		writer, err := db.StartSnapshot(ctx, drive.ID, "/synthetic", "full")
		if err != nil {
			b.Fatal(err)
		}
		for index := part.first; index < part.last; index++ {
			hash := fmt.Sprintf("sha256:%064x", index)
			if part.name == "C" && index%5 == 0 {
				hash = ""
				unhashed++
			}
			parent := fmt.Sprintf("group-%04d", index%4096)
			name := fmt.Sprintf("file-%09d.bin", index)
			if err := writer.Add(catalog.Entry{Path: parent + "/" + name, ParentPath: parent, Name: name,
				Kind: "file", Size: int64(index%1_000_000 + 1), Hash: hash}); err != nil {
				b.Fatal(err)
			}
		}
		if _, err := writer.Complete(); err != nil {
			b.Fatal(err)
		}
	}
	b.ResetTimer()
	started := time.Now()
	report, err := db.Redundancy(ctx, 2, 50)
	elapsed := time.Since(started)
	b.StopTimer()
	if err != nil {
		b.Fatal(err)
	}
	wantContents := int64(entries/2 + (entries - entries/4 - entries/2) - unhashed)
	if report.Hashed.Contents != wantContents || report.Unknown.Files != int64(unhashed) || report.SingleCopy.Contents != wantContents-int64(entries/4) {
		b.Fatalf("report: hashed %d (want %d), unknown %d (want %d), single %d", report.Hashed.Contents, wantContents,
			report.Unknown.Files, unhashed, report.SingleCopy.Contents)
	}
	b.ReportMetric(float64(entries), "entries")
	b.ReportMetric(elapsed.Seconds(), "report-s")
}
