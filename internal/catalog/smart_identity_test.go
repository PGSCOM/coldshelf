package catalog_test

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/CAOShurong/coldshelf/internal/catalog"
	"github.com/CAOShurong/coldshelf/internal/device"
	"github.com/CAOShurong/coldshelf/internal/smart"
)

func TestCheckSmartIdentity(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db, drives := identityDrives(t, "A", "B", "Bridged", "Fresh")
	a, b, bridged, fresh := drives[0], drives[1], drives[2], drives[3]
	record(t, db, a.ID, device.Identity{Kind: device.DiskSerial, Value: "ata-WDC_WUH721818ALE6L4_3GHAAAAA"},
		device.Identity{Kind: device.WWN, Value: "0x5000cca111111111"})
	record(t, db, b.ID, device.Identity{Kind: device.DiskSerial, Value: "ata-WDC_WUH721818ALE6L4_3GHXXXXX"},
		device.Identity{Kind: device.WWN, Value: "naa.5000cca999c592d2"})
	// usb- ids carry the bridge's serial, never compared.
	record(t, db, bridged.ID, device.Identity{Kind: device.DiskSerial, Value: "usb-JMicron_Tech_3GHXXXXX-0:0"})

	check := func(driveID string, report smart.Report) catalog.SmartIdentityCheck {
		t.Helper()
		got, err := db.CheckSmartIdentity(ctx, driveID, report)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	sdb := smart.Report{Serial: "3GHXXXXX", WWN: "0x5000cca999c592d2", Device: "/dev/sdb"}
	if got := check(b.ID, sdb); got.Verdict != catalog.SmartIdentityMatch {
		t.Fatalf("own disk: %#v", got)
	}
	// sdb is B's disk: storing it on A is refused, naming B.
	got := check(a.ID, sdb)
	if got.Verdict != catalog.SmartIdentityOtherDrive || len(got.OtherDrives) != 1 || got.OtherDrives[0].Name != "B" {
		t.Fatalf("other drive: %#v", got)
	}
	if err := got.Err("A", "/dev/sdb"); err == nil || !strings.Contains(err.Error(), `"B"`) {
		t.Fatalf("refusal: %v", err)
	}
	// Serial alone (no WWN), and a bare sysfs serial / NVMe by-id suffix.
	if got := check(a.ID, smart.Report{Serial: "3GHXXXXX"}); got.Verdict != catalog.SmartIdentityOtherDrive {
		t.Fatalf("serial only: %#v", got)
	}
	record(t, db, fresh.ID, device.Identity{Kind: device.DiskSerial, Value: "nvme-Samsung_SSD_970_EVO_Plus_2TB_S4J4NX0R123456_1"})
	if got := check(fresh.ID, smart.Report{Serial: "S4J4NX0R123456"}); got.Verdict != catalog.SmartIdentityMatch {
		t.Fatalf("nvme by-id suffix: %#v", got)
	}
	if got := check(fresh.ID, smart.Report{Serial: "S4J4NX0R12345"}); got.Verdict != catalog.SmartIdentityMismatch {
		t.Fatalf("serial prefix must not match: %#v", got)
	}
	// A disk recorded nowhere: A has disk identities, so it warns.
	if got := check(a.ID, smart.Report{Serial: "OTHER"}); got.Verdict != catalog.SmartIdentityMismatch || got.Reason == "" {
		t.Fatalf("mismatch: %#v", got)
	}
	// Only usb- ids recorded: nothing to compare with.
	if got := check(bridged.ID, sdb); got.Verdict != catalog.SmartIdentityOtherDrive {
		t.Fatalf("bridged drive reading B's disk: %#v", got)
	}
	if got := check(bridged.ID, smart.Report{Serial: "ELSEWHERE"}); got.Verdict != catalog.SmartIdentityUnknown {
		t.Fatalf("bridged unknown: %#v", got)
	}
	// Without disk identities, the previous SMART report's serial decides.
	if _, err := db.AddSmartReport(ctx, bridged.ID, smart.Report{Serial: "ELSEWHERE"}, []byte(`{"serial_number":"ELSEWHERE"}`)); err != nil {
		t.Fatal(err)
	}
	if got := check(bridged.ID, smart.Report{Serial: "ELSEWHERE"}); got.Verdict != catalog.SmartIdentityUnknown {
		t.Fatalf("same serial as before: %#v", got)
	}
	if got := check(bridged.ID, smart.Report{Serial: "CHANGED"}); got.Verdict != catalog.SmartIdentityMismatch || !strings.Contains(got.Reason, "ELSEWHERE") {
		t.Fatalf("serial changed: %#v", got)
	}
	if got := check(a.ID, smart.Report{}); got.Verdict != catalog.SmartIdentityUnknown {
		t.Fatalf("no serial: %#v", got)
	}
}

func TestVerifyEventsForAbandonedAndRolledBackRuns(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "catalog.db")
	db := openCatalog(t, path)
	drive, err := db.CreateDrive(ctx, catalog.NewDrive{Name: "Archive 03"})
	if err != nil {
		t.Fatal(err)
	}
	writer, err := db.StartSnapshot(ctx, drive.ID, "/mnt/a3", "full")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := writer.Complete(); err != nil {
		t.Fatal(err)
	}
	countVerified := func() int {
		t.Helper()
		events, err := db.DriveEvents(ctx, drive.ID, 100)
		if err != nil {
			t.Fatal(err)
		}
		n := 0
		for _, event := range events {
			if event.Kind == catalog.EventVerified {
				n++
			}
		}
		return n
	}
	run, err := db.StartVerifyRun(ctx, drive.ID, writer.ID(), "/mnt/a3")
	if err != nil {
		t.Fatal(err)
	}
	// A terminal save whose results fail to insert rolls back: no event.
	done := run
	done.Status, done.UpdatedAt, done.CompletedAt = "complete", run.UpdatedAt, time.Now()
	if err := db.SaveVerifyProgress(ctx, run.UpdatedAt, done, []catalog.VerifyResult{{Path: "x", Outcome: "exploded"}}); err == nil {
		t.Fatal("an invalid outcome was stored")
	}
	if n := countVerified(); n != 0 {
		t.Fatalf("%d verified events after a rolled-back save", n)
	}
	// The process dies: the next start marks the run abandoned and records it.
	if _, err := openRaw(t, path).Exec(`UPDATE verify_runs SET updated_at=updated_at-3600 WHERE id=?`, run.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.StartVerifyRun(ctx, drive.ID, writer.ID(), "/mnt/a3"); err != nil {
		t.Fatal(err)
	}
	events, err := db.DriveEvents(ctx, drive.ID, 1)
	if err != nil || len(events) != 1 || events[0].Kind != catalog.EventVerified ||
		!strings.HasPrefix(events[0].Summary, "Verification 1 interrupted: abandoned") || !strings.Contains(string(events[0].Detail), `"run_id":1`) {
		t.Fatalf("abandoned run event: %#v, %v", events, err)
	}
	if n := countVerified(); n != 1 {
		t.Fatalf("%d verified events, want 1", n)
	}
}
