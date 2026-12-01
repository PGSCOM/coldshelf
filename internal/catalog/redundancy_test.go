package catalog_test

import (
	"context"
	"fmt"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/CAOShurong/coldshelf/internal/catalog"
	"github.com/CAOShurong/coldshelf/internal/device"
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

	report, err := db.Redundancy(ctx, catalog.RedundancyOptions{MinCopies: 2, Limit: 2})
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
	if limited, err := db.Redundancy(ctx, catalog.RedundancyOptions{MinCopies: 2, Limit: 1}); err != nil || len(limited.Under) != 1 || limited.Under[0].Hash != "sha256:r" {
		t.Fatalf("limit 1: %+v, %v", limited.Under, err)
	}
	// Only B was verified (just now): no content has 2 verified copies.
	if report.VerifiedDrives != 1 || report.UnderMinVerified.Contents != 7 || report.Under[1].VerifiedCopies != 0 {
		t.Errorf("verified copies: %d drives, %+v under, d has %d", report.VerifiedDrives, report.UnderMinVerified, report.Under[1].VerifiedCopies)
	}
	// What retiring B would do: z drops to one copy, s2 (only on B) to none.
	hypothetical, err := db.Redundancy(ctx, catalog.RedundancyOptions{AssumeRetired: b.ID})
	if err != nil {
		t.Fatal(err)
	}
	check("under if B retired", hypothetical.UnderMin, catalog.Totals{Contents: 6, Files: 5, Bytes: 100 + 2 + 300 + 10 + 20 + 500})
	check("no copy if B retired", hypothetical.NoValidCopy, catalog.Totals{Contents: 2, Files: 0, Bytes: 500 + 20})
	if policy, _ := db.GetDrivePolicy(ctx, b.ID); policy.Retired() {
		t.Fatal("AssumeRetired retired the drive")
	}
	if _, err := db.Redundancy(ctx, catalog.RedundancyOptions{Limit: catalog.MaxRedundancyLimit + 1}); err == nil {
		t.Fatal("a limit over the maximum was accepted")
	}

	// A newer clean verification of B makes its copy count again.
	finishRun(t, db, b.ID, bSnapshot.ID, "complete", time.Now())
	report, err = db.Redundancy(ctx, catalog.RedundancyOptions{MinCopies: 3, Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	check("single after clean verify", report.SingleCopy, catalog.Totals{Contents: 3, Files: 4, Bytes: 100 + 10 + 20})
	// With 3 required copies, everything but x is under.
	check("under 3", report.UnderMin, catalog.Totals{Contents: 6, Files: 8, Bytes: 100 + 2 + 300 + 10 + 20 + 500})
}

// seedPhysicalDisks catalogs partitions of one disk (P1, P2: same WWN), a
// third drive linked to P2 by a serial (Q), and two clones with their own
// hardware (K1, K2: same filesystem UUID, different WWNs).
func seedPhysicalDisks(t *testing.T, db *catalog.Catalog) map[string]catalog.Drive {
	t.Helper()
	ctx := context.Background()
	drives := map[string]catalog.Drive{}
	for name, spec := range map[string]struct {
		ids   []device.Identity
		files []catalog.Entry
	}{
		"P1": {[]device.Identity{{Kind: device.WWN, Value: "0xdisk"}, {Kind: device.FSUUID, Value: "p1"}}, []catalog.Entry{file("p.bin", "sha256:p", 10)}},
		"P2": {[]device.Identity{{Kind: device.WWN, Value: "0xdisk"}, {Kind: device.DiskSerial, Value: "S9"}}, []catalog.Entry{file("p.bin", "sha256:p", 10), file("old.bin", "sha256:o", 1)}},
		"Q":  {[]device.Identity{{Kind: device.DiskSerial, Value: "S9"}}, []catalog.Entry{file("q.bin", "sha256:q", 30)}},
		"K1": {[]device.Identity{{Kind: device.WWN, Value: "0xk1"}, {Kind: device.FSUUID, Value: "clone"}}, []catalog.Entry{file("k.bin", "sha256:k", 20), file("q.bin", "sha256:q", 30)}},
		"K2": {[]device.Identity{{Kind: device.WWN, Value: "0xk2"}, {Kind: device.FSUUID, Value: "clone"}}, []catalog.Entry{file("k.bin", "sha256:k", 20)}},
	} {
		drive, err := db.CreateDrive(ctx, catalog.NewDrive{Name: name})
		if err != nil {
			t.Fatal(err)
		}
		writeSnapshot(t, db, drive.ID, []catalog.Entry{file("history.bin", "sha256:h-"+name, 5)})
		writeSnapshot(t, db, drive.ID, spec.files)
		if err := db.RecordIdentities(ctx, drive.ID, spec.ids); err != nil {
			t.Fatal(err)
		}
		drives[name] = drive
	}
	return drives
}

func TestRedundancyCountsPhysicalDisksOnce(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := openCatalog(t, filepath.Join(t.TempDir(), "catalog.db"))
	drives := seedPhysicalDisks(t, db)
	report, err := db.Redundancy(ctx, catalog.RedundancyOptions{Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	copies := map[string]int{}
	for _, item := range report.Under {
		copies[item.Hash] = item.Copies
	}
	// p is on two partitions of one disk: one copy. k is on two clones with
	// their own hardware: two copies. q is on Q (same disk group) and K1.
	if copies["sha256:p"] != 1 || copies["sha256:o"] != 1 || len(copies) != 2 || report.Hashed.Contents != 4 {
		t.Fatalf("copies under 2: %v (hashed %d)", copies, report.Hashed.Contents)
	}
	if len(report.SharedDisks) != 1 {
		t.Fatalf("shared disks: %+v", report.SharedDisks)
	}
	group := report.SharedDisks[0]
	var names []string
	for _, drive := range group.Drives {
		names = append(names, drive.Name)
	}
	if !slices.Equal(names, []string{"P1", "P2", "Q"}) || len(group.Identities) != 2 {
		t.Fatalf("group: %v %+v", names, group.Identities)
	}
	// Retiring P2 breaks the link between P1 and Q.
	hypothetical, err := db.Redundancy(ctx, catalog.RedundancyOptions{AssumeRetired: drives["P2"].ID})
	if err != nil || len(hypothetical.SharedDisks) != 0 || hypothetical.NoValidCopy.Contents != 1 {
		t.Fatalf("P2 retired: %+v, %v", hypothetical, err)
	}
}

// The latest-snapshot-first join is an optimisation only: a plain join must
// give the same report on a catalog with history, damaged copies, a retired
// drive and shared disks.
func TestRedundancyJoinOrderDoesNotChangeTheReport(t *testing.T) {
	ctx := context.Background()
	db := openCatalog(t, filepath.Join(t.TempDir(), "catalog.db"))
	drives := seedPhysicalDisks(t, db)
	snapshots, err := db.ListSnapshots(ctx, drives["K1"].ID)
	if err != nil {
		t.Fatal(err)
	}
	finishRun(t, db, drives["K1"].ID, snapshots[0].ID, "complete", time.Now(), catalog.VerifyResult{Path: "q.bin", Outcome: "missing", ExpectedHash: "sha256:q"})
	if _, err := db.SetDrivePolicy(ctx, drives["K2"].ID, catalog.PolicyPatch{Retired: ptr(true)}); err != nil {
		t.Fatal(err)
	}
	options := catalog.RedundancyOptions{MinCopies: 3, Limit: 10, Now: time.Now()}
	fast, err := db.Redundancy(ctx, options)
	if err != nil {
		t.Fatal(err)
	}
	restore := catalog.SetLatestJoinForTest("JOIN")
	plain, err := db.Redundancy(ctx, options)
	restore()
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(fast, plain) || len(fast.Under) != 4 {
		t.Fatalf("join order changed the report:\n%+v\n%+v", fast, plain)
	}
}

func TestRedundancyOfEmptyCatalog(t *testing.T) {
	t.Parallel()
	db := openCatalog(t, filepath.Join(t.TempDir(), "catalog.db"))
	report, err := db.Redundancy(context.Background(), catalog.RedundancyOptions{})
	if err != nil || report.MinCopies != 2 || report.Hashed.Contents != 0 || report.Under == nil || report.PerDrive == nil {
		t.Fatalf("empty report: %+v, %v", report, err)
	}
}

// benchHash is a reproducible sha256-shaped value in random order, so the
// hash index is not in insertion order. generation gives older snapshots
// different contents.
func benchHash(index, generation int) string {
	x := uint64(index)*0x9e3779b97f4a7c15 + uint64(generation)*0xbf58476d1ce4e5b9
	return fmt.Sprintf("sha256:%016x%016x%016x%016x", x, x^0x94d049bb133111eb, x*31, x*131)
}

// BenchmarkRedundancyScale spreads COLDSHELF_BENCH_ENTRIES latest files over
// three drives (A holds half, B copies half of A's, C the rest with a fifth
// unhashed), each drive with two older snapshots of other contents, and a
// complete verification of A with 50,000 missing files. It times the summary
// the UI loads (limit 0), the default listing and the largest one:
// COLDSHELF_BENCH_ENTRIES=1000000 go test -run '^$' -bench '^BenchmarkRedundancyScale$' -benchtime=1x ./internal/catalog
func BenchmarkRedundancyScale(b *testing.B) {
	if b.N != 1 {
		b.Fatalf("run this fixture with -benchtime=1x; got b.N=%d", b.N)
	}
	entries := configuredScaleEntries(b)
	const snapshotsPerDrive = 3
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
	var latestA catalog.Snapshot
	var driveA string
	for _, part := range plan {
		drive, err := db.CreateDrive(ctx, catalog.NewDrive{Name: part.name})
		if err != nil {
			b.Fatal(err)
		}
		for generation := snapshotsPerDrive - 1; generation >= 0; generation-- {
			writer, err := db.StartSnapshot(ctx, drive.ID, "/synthetic", "full")
			if err != nil {
				b.Fatal(err)
			}
			for index := part.first; index < part.last; index++ {
				hash := benchHash(index, generation)
				if part.name == "C" && index%5 == 0 {
					hash = ""
					if generation == 0 {
						unhashed++
					}
				}
				parent := fmt.Sprintf("group-%04d", index%4096)
				name := fmt.Sprintf("file-%09d.bin", index)
				if err := writer.Add(catalog.Entry{Path: parent + "/" + name, ParentPath: parent, Name: name,
					Kind: "file", Size: int64(index%1_000_000 + 1), Hash: hash}); err != nil {
					b.Fatal(err)
				}
			}
			snapshot, err := writer.Complete()
			if err != nil {
				b.Fatal(err)
			}
			if part.name == "A" {
				latestA, driveA = snapshot, drive.ID
			}
		}
	}
	missing := min(50_000, entries/4)
	results := make([]catalog.VerifyResult, 0, missing)
	for index := 0; index < missing; index++ {
		path := fmt.Sprintf("group-%04d/file-%09d.bin", index%4096, index)
		results = append(results, catalog.VerifyResult{Path: path, Outcome: "missing", ExpectedHash: benchHash(index, 0)})
	}
	run, err := db.StartVerifyRun(ctx, driveA, latestA.ID, "/synthetic")
	if err != nil {
		b.Fatal(err)
	}
	since := run.UpdatedAt
	run.Status, run.CompletedAt, run.FilesMissing = "complete", time.Now(), int64(missing)
	if err := db.SaveVerifyProgress(ctx, since, run, results); err != nil {
		b.Fatal(err)
	}

	wantContents := int64(entries/2 + (entries - entries/4 - entries/2) - unhashed)
	wantSingle := wantContents - int64(entries/4) + int64(missing)
	measure := func(limit int) (catalog.RedundancyReport, float64) {
		started := time.Now()
		report, err := db.Redundancy(ctx, catalog.RedundancyOptions{MinCopies: 2, Limit: limit})
		if err != nil {
			b.Fatal(err)
		}
		if report.Hashed.Contents != wantContents || report.Unknown.Files != int64(unhashed) || report.SingleCopy.Contents != wantSingle || len(report.Under) != limit {
			b.Fatalf("limit %d: hashed %d (want %d), unknown %d (want %d), single %d (want %d), listed %d", limit,
				report.Hashed.Contents, wantContents, report.Unknown.Files, unhashed, report.SingleCopy.Contents, wantSingle, len(report.Under))
		}
		return report, time.Since(started).Seconds()
	}
	b.ResetTimer()
	_, summary := measure(0)
	_, listed := measure(catalog.DefaultRedundancyLimit)
	_, largest := measure(catalog.MaxRedundancyLimit)
	b.StopTimer()
	restore := catalog.SetLatestJoinForTest("JOIN")
	_, plainJoin := measure(0)
	restore()
	b.ReportMetric(float64(entries), "latest-entries")
	b.ReportMetric(float64(entries*snapshotsPerDrive), "entry-rows")
	b.ReportMetric(summary, "summary-s")
	b.ReportMetric(listed, "limit50-s")
	b.ReportMetric(largest, "limit1000-s")
	b.ReportMetric(plainJoin, "plain-join-summary-s")
}
