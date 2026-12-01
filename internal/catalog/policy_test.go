package catalog_test

import (
	"context"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/CAOShurong/coldshelf/internal/catalog"
)

func ptr[T any](value T) *T { return &value }

// finishRun records a verification run that ended with status at the given
// time, with problems non-OK results.
func finishRun(t *testing.T, db *catalog.Catalog, driveID string, snapshotID int64, status string, at time.Time, problems ...catalog.VerifyResult) catalog.VerifyRun {
	t.Helper()
	run, err := db.StartVerifyRun(context.Background(), driveID, snapshotID, "/mnt")
	if err != nil {
		t.Fatal(err)
	}
	since := run.UpdatedAt
	run.Status, run.UpdatedAt = status, at
	if status == "complete" {
		run.CompletedAt = at
	}
	for _, item := range problems {
		switch item.Outcome {
		case "corrupt":
			run.FilesCorrupt++
		case "missing":
			run.FilesMissing++
		}
	}
	if err := db.SaveVerifyProgress(context.Background(), since, run, problems); err != nil {
		t.Fatal(err)
	}
	return run
}

func TestDrivePolicyDefaultsPatchAndValidation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := openCatalog(t, filepath.Join(t.TempDir(), "catalog.db"))
	drive, err := db.CreateDrive(ctx, catalog.NewDrive{Name: "Policy"})
	if err != nil {
		t.Fatal(err)
	}
	policy, err := db.GetDrivePolicy(ctx, drive.ID)
	if err != nil || policy.Site != "onsite" || policy.MediaType != "hdd" || policy.VerifyEveryDays != nil || policy.Retired() {
		t.Fatalf("defaults: %#v, %v", policy, err)
	}
	policy, err = db.SetDrivePolicy(ctx, drive.ID, catalog.PolicyPatch{Site: ptr("offsite"), VerifyEveryDays: ptr(90), PurchasedOn: ptr("2018-02-03")})
	if err != nil || policy.Site != "offsite" || policy.MediaType != "hdd" || *policy.VerifyEveryDays != 90 || policy.PurchasedOn != "2018-02-03" {
		t.Fatalf("patched: %#v, %v", policy, err)
	}
	// A later patch keeps the other fields; 0 resets the cadence.
	policy, err = db.SetDrivePolicy(ctx, drive.ID, catalog.PolicyPatch{MediaType: ptr("lto"), VerifyEveryDays: ptr(0)})
	if err != nil || policy.Site != "offsite" || policy.MediaType != "lto" || policy.VerifyEveryDays != nil || policy.PurchasedOn != "2018-02-03" {
		t.Fatalf("second patch: %#v, %v", policy, err)
	}
	// Retiring twice keeps the first date; unretiring clears it.
	policy, err = db.SetDrivePolicy(ctx, drive.ID, catalog.PolicyPatch{Retired: ptr(true)})
	if err != nil || !policy.Retired() {
		t.Fatalf("retire: %#v, %v", policy, err)
	}
	again, err := db.SetDrivePolicy(ctx, drive.ID, catalog.PolicyPatch{Retired: ptr(true)})
	if err != nil || !again.RetiredAt.Equal(policy.RetiredAt) {
		t.Fatalf("retire twice moved the date: %v -> %v (%v)", policy.RetiredAt, again.RetiredAt, err)
	}
	if policy, err = db.SetDrivePolicy(ctx, drive.ID, catalog.PolicyPatch{Retired: ptr(false)}); err != nil || policy.Retired() {
		t.Fatalf("unretire: %#v, %v", policy, err)
	}

	for name, patch := range map[string]catalog.PolicyPatch{
		"site":     {Site: ptr("moon")},
		"media":    {MediaType: ptr("tape")},
		"days":     {VerifyEveryDays: ptr(-1)},
		"too many": {VerifyEveryDays: ptr(catalog.MaxVerifyEveryDays + 1)},
		"date":     {PurchasedOn: ptr("03/02/2018")},
		"future":   {PurchasedOn: ptr(time.Now().AddDate(1, 0, 0).Format(time.DateOnly))},
	} {
		if _, err := db.SetDrivePolicy(ctx, drive.ID, patch); err == nil {
			t.Errorf("%s: invalid patch accepted", name)
		}
	}
	if after, _ := db.GetDrivePolicy(ctx, drive.ID); after.MediaType != "lto" || after.Site != "offsite" {
		t.Fatalf("a refused patch changed the policy: %#v", after)
	}
	if _, err := db.SetDrivePolicy(ctx, "drv_missing", catalog.PolicyPatch{Site: ptr("onsite")}); err == nil {
		t.Fatal("policy stored for a drive that does not exist")
	}
}

func TestVerifyCadence(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	for _, test := range []struct {
		policy catalog.DrivePolicy
		days   int
		source string
	}{
		{catalog.DrivePolicy{}, 365, catalog.CadenceDefault},
		{catalog.DrivePolicy{PurchasedOn: "2022-01-01"}, 365, catalog.CadenceDefault},
		{catalog.DrivePolicy{PurchasedOn: "2021-12-01"}, 365, catalog.CadenceDefault}, // exactly 5 years: not more
		{catalog.DrivePolicy{PurchasedOn: "2021-11-30"}, 180, catalog.CadenceAged},
		{catalog.DrivePolicy{PurchasedOn: "2010-01-01", VerifyEveryDays: ptr(400)}, 400, catalog.CadenceDrive},
		{catalog.DrivePolicy{PurchasedOn: "2001/01/05"}, 180, catalog.CadenceBadDate}, // unreadable: treated as old
	} {
		days, source := catalog.VerifyCadence(test.policy, false, now)
		if days != test.days || source != test.source {
			t.Errorf("%#v: got %d %s, want %d %s", test.policy, days, source, test.days, test.source)
		}
	}
	// SMART warnings shorten the cadence, even over a longer per-drive setting.
	for policy, want := range map[*catalog.DrivePolicy]int{{}: 180, {VerifyEveryDays: ptr(400)}: 180, {VerifyEveryDays: ptr(30)}: 30} {
		if days, _ := catalog.VerifyCadence(*policy, true, now); days != want {
			t.Errorf("SMART warnings, %#v: %d days, want %d", *policy, days, want)
		}
	}
}

func TestDueDrives(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := openCatalog(t, filepath.Join(t.TempDir(), "catalog.db"))
	now := time.Now()
	drives := map[string]catalog.Drive{}
	snapshots := map[string]int64{}
	for _, name := range []string{"Never", "Fresh", "Old", "Aged", "Soon", "Cut", "Broken", "Damaged", "Retired", "Fixed", "Future"} {
		drive, err := db.CreateDrive(ctx, catalog.NewDrive{Name: name})
		if err != nil {
			t.Fatal(err)
		}
		drives[name] = drive
		snapshots[name] = writeSnapshot(t, db, drive.ID, []catalog.Entry{{Path: "a", Name: "a", Kind: "file", Hash: "sha256:aa"}}).ID
	}
	days := func(n int) time.Time { return now.AddDate(0, 0, -n) }
	run := func(name, status string, at time.Time, problems ...catalog.VerifyResult) {
		finishRun(t, db, drives[name].ID, snapshots[name], status, at, problems...)
	}
	corrupt := catalog.VerifyResult{Path: "a", Outcome: "corrupt", ExpectedHash: "sha256:aa"}
	run("Fresh", "complete", days(10))
	run("Old", "complete", days(400))
	run("Aged", "complete", days(200)) // fine at 365 days, overdue at 180
	if _, err := db.SetDrivePolicy(ctx, drives["Aged"].ID, catalog.PolicyPatch{PurchasedOn: ptr(now.AddDate(-6, 0, 0).Format(time.DateOnly))}); err != nil {
		t.Fatal(err)
	}
	run("Soon", "complete", days(350))
	run("Cut", "complete", days(20))
	run("Cut", "interrupted", days(1))
	run("Broken", "complete", days(20))
	run("Broken", "failed", days(1))
	run("Damaged", "complete", days(5), corrupt)
	run("Retired", "complete", days(900))
	if _, err := db.SetDrivePolicy(ctx, drives["Retired"].ID, catalog.PolicyPatch{Retired: ptr(true)}); err != nil {
		t.Fatal(err)
	}
	run("Fixed", "complete", days(30), corrupt)
	run("Fixed", "complete", days(3))                // the latest complete run is clean
	run("Future", "complete", now.AddDate(10, 0, 0)) // clock was ahead: never hides the drive

	due, err := db.DueDrives(ctx, now, 30)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string][]string{}
	var order []string
	for _, item := range due {
		got[item.Drive.Name] = item.Reasons
		order = append(order, item.Drive.Name)
	}
	want := map[string][]string{
		"Never":   {catalog.DueNeverVerified},
		"Old":     {catalog.DueOverdue},
		"Aged":    {catalog.DueOverdue},
		"Soon":    {catalog.DueSoon},
		"Cut":     {catalog.DueUnfinished},
		"Broken":  {catalog.DueFailed},
		"Damaged": {catalog.DueProblems},
		"Future":  {catalog.DueClockSkew},
	}
	if len(got) != len(want) {
		t.Fatalf("due drives %v, want %v", got, want)
	}
	for name, reasons := range want {
		if !slices.Equal(got[name], reasons) {
			t.Errorf("%s: reasons %v, want %v", name, got[name], reasons)
		}
	}
	// Untrusted dates first (by name), then by due date: Old (35 days ago) before Aged (20 days ago).
	if !slices.Equal(order[:5], []string{"Future", "Never", "Old", "Aged", "Soon"}) {
		t.Fatalf("order %v", order)
	}
	// Without a window, "Soon" is not due yet.
	due, err = db.DueDrives(ctx, now, 0)
	if err != nil || slices.ContainsFunc(due, func(item catalog.DriveDue) bool { return item.Drive.Name == "Soon" }) {
		t.Fatalf("due without window: %v, %v", due, err)
	}
	schedule, err := db.DriveSchedule(ctx, drives["Aged"].ID, now)
	if err != nil || schedule.CadenceDays != 180 || schedule.CadenceSource != catalog.CadenceAged || schedule.DueAt.IsZero() {
		t.Fatalf("aged schedule: %#v, %v", schedule, err)
	}
	if schedule, err := db.DriveSchedule(ctx, drives["Retired"].ID, now); err != nil || len(schedule.Reasons) != 0 || !schedule.Policy.Retired() {
		t.Fatalf("retired schedule: %#v, %v", schedule, err)
	}
}

func TestSmartWarningsShortenTheCadenceAndRetireIsAnEvent(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := openCatalog(t, filepath.Join(t.TempDir(), "catalog.db"))
	drive, err := db.CreateDrive(ctx, catalog.NewDrive{Name: "Worn"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := addFixture(t, db, drive.ID, "healthy.json"); err != nil {
		t.Fatal(err)
	}
	if schedule, err := db.DriveSchedule(ctx, drive.ID, time.Now()); err != nil || schedule.CadenceSource != catalog.CadenceDefault {
		t.Fatalf("healthy: %+v, %v", schedule, err)
	}
	if _, err := addFixture(t, db, drive.ID, "failing.json"); err != nil {
		t.Fatal(err)
	}
	if schedule, err := db.DriveSchedule(ctx, drive.ID, time.Now()); err != nil || schedule.CadenceDays != 180 || schedule.CadenceSource != catalog.CadenceSmart {
		t.Fatalf("failing SMART: %+v, %v", schedule, err)
	}

	for _, retired := range []bool{true, true, false} { // retiring twice records one event
		if _, err := db.SetDrivePolicy(ctx, drive.ID, catalog.PolicyPatch{Retired: ptr(retired)}); err != nil {
			t.Fatal(err)
		}
	}
	events, err := db.DriveEvents(ctx, drive.ID, 10)
	if err != nil {
		t.Fatal(err)
	}
	var kinds []string
	for _, event := range events {
		if event.Kind != catalog.EventSmart {
			kinds = append(kinds, event.Kind)
		}
	}
	if !slices.Equal(kinds, []string{catalog.EventNote, catalog.EventRetired}) {
		t.Fatalf("events: %v", kinds)
	}
}
