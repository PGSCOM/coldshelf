package catalog_test

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/CAOShurong/coldshelf/internal/catalog"
	"github.com/CAOShurong/coldshelf/internal/device"
)

func TestOpenMigratesPreservationVersionTwoCatalog(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "preservation-v2.db")
	createSchemaFixture(t, path, "preservation-v2.sql")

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
	if report, err := db.SnapshotErrors(ctx, 1, 10); err != nil || report.Stored != 1 {
		t.Fatalf("v2 scan errors lost: %#v, %v", report, err)
	}
	if runs, err := db.ListVerifyRuns(ctx, drive.ID, 10); err != nil || len(runs) != 1 || runs[0].Status != "complete" || runs[0].FilesOK != 1 {
		t.Fatalf("v2 verify runs lost: %#v, %v", runs, err)
	}
	if stored, err := db.DriveIdentities(ctx, drive.ID); err != nil || len(stored) != 0 {
		t.Fatalf("identities of a migrated drive: %#v, %v", stored, err)
	}
	if err := db.RecordIdentities(ctx, drive.ID, []device.Identity{{Kind: device.FSUUID, Value: "u1"}}); err != nil {
		t.Fatalf("device_identities unusable after migration: %v", err)
	}
	raw := openRaw(t, path)
	if _, err := raw.Exec(`INSERT INTO drive_policies(drive_id, verify_every_days, purchased_on) VALUES(?, 180, '2019-04-01')`, drive.ID); err != nil {
		t.Fatalf("drive_policies unusable after migration: %v", err)
	}
	var site, media string
	if err := raw.QueryRow(`SELECT site, media_type FROM drive_policies WHERE drive_id=?`, drive.ID).Scan(&site, &media); err != nil || site != "onsite" || media != "hdd" {
		t.Fatalf("drive_policies defaults: %q %q %v", site, media, err)
	}
	if _, err := raw.Exec(`INSERT INTO device_identities(drive_id, kind, value, first_seen, last_seen) VALUES(?, 'mac', 'x', 1, 1)`, drive.ID); err == nil {
		t.Fatal("an unknown identity kind was accepted")
	}
	assertCatalogIntegrity(t, path)
}

func TestDeletingADriveDropsItsIdentitiesAndPolicy(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "catalog.db")
	db := openCatalog(t, path)
	drive, err := db.CreateDrive(ctx, catalog.NewDrive{Name: "Gone"})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.RecordIdentities(ctx, drive.ID, []device.Identity{{Kind: device.WWN, Value: "0x1"}}); err != nil {
		t.Fatal(err)
	}
	raw := openRaw(t, path)
	if _, err := raw.Exec(`INSERT INTO drive_policies(drive_id) VALUES(?)`, drive.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(`PRAGMA foreign_keys=ON; DELETE FROM drives WHERE id=?`, drive.ID); err != nil {
		t.Fatal(err)
	}
	var left int
	if err := raw.QueryRow(`SELECT (SELECT COUNT(*) FROM device_identities) + (SELECT COUNT(*) FROM drive_policies)`).Scan(&left); err != nil || left != 0 {
		t.Fatalf("rows left after deleting the drive: %d, %v", left, err)
	}
}

func identityDrives(t *testing.T, names ...string) (*catalog.Catalog, []catalog.Drive) {
	t.Helper()
	db := openCatalog(t, filepath.Join(t.TempDir(), "catalog.db"))
	var drives []catalog.Drive
	for _, name := range names {
		drive, err := db.CreateDrive(context.Background(), catalog.NewDrive{Name: name})
		if err != nil {
			t.Fatal(err)
		}
		drives = append(drives, drive)
	}
	return db, drives
}

func record(t *testing.T, db *catalog.Catalog, driveID string, ids ...device.Identity) {
	t.Helper()
	if err := db.RecordIdentities(context.Background(), driveID, ids); err != nil {
		t.Fatal(err)
	}
}

func checkVerdict(t *testing.T, db *catalog.Catalog, driveID string, current []device.Identity, want string) catalog.IdentityCheck {
	t.Helper()
	check, err := db.CheckIdentity(context.Background(), driveID, current)
	if err != nil {
		t.Fatal(err)
	}
	if check.Verdict != want {
		t.Fatalf("verdict = %q, want %q (%#v)", check.Verdict, want, check)
	}
	return check
}

var (
	wwnA   = device.Identity{Kind: device.WWN, Value: "0xa"}
	wwnB   = device.Identity{Kind: device.WWN, Value: "0xb"}
	uuidA  = device.Identity{Kind: device.FSUUID, Value: "uuid-a"}
	uuidB  = device.Identity{Kind: device.FSUUID, Value: "uuid-b"}
	labelX = device.Identity{Kind: device.FSLabel, Value: "BACKUP"}
)

func TestCheckIdentityVerdicts(t *testing.T) {
	t.Parallel()
	db, drives := identityDrives(t, "A", "B")
	a, b := drives[0].ID, drives[1].ID
	record(t, db, a, wwnA, uuidA, labelX)
	record(t, db, b, wwnB, uuidB, labelX)

	checkVerdict(t, db, a, []device.Identity{wwnA, uuidA}, catalog.IdentityMatch)
	// No disk identity visible (a USB bridge hiding it): the volume decides.
	checkVerdict(t, db, a, []device.Identity{uuidA}, catalog.IdentityMatch)
	// A dd clone of A: A's UUID on another disk. The disk contradicts.
	clone := checkVerdict(t, db, a, []device.Identity{{Kind: device.WWN, Value: "0xclone"}, uuidA}, catalog.IdentityMismatch)
	if clone.DiskMismatch != device.WWN {
		t.Fatalf("clone check: %#v", clone)
	}
	if err := clone.Err("A", "/mnt/x"); !errors.Is(err, catalog.ErrIdentityRefused) || !strings.Contains(err.Error(), "clone") || !strings.Contains(err.Error(), `"force_identity": true (API)`) {
		t.Fatalf("clone refusal: %v", err)
	}
	// Disk identities alone never match: only a contradiction counts.
	checkVerdict(t, db, a, []device.Identity{wwnA}, catalog.IdentityUnknown)
	checkVerdict(t, db, a, []device.Identity{{Kind: device.WWN, Value: "0xclone"}}, catalog.IdentityMismatch)
	// A disk kind A never recorded cannot contradict.
	checkVerdict(t, db, a, []device.Identity{{Kind: device.DiskSerial, Value: "usb-X"}, uuidA}, catalog.IdentityMatch)
	// B mounted where A was expected.
	other := checkVerdict(t, db, a, []device.Identity{wwnB, uuidB}, catalog.IdentityOtherDrive)
	if len(other.OtherDrives) != 1 || other.OtherDrives[0].ID != b {
		t.Fatalf("other drives: %#v", other.OtherDrives)
	}
	if err := other.Err("A", "/mnt/x"); !errors.Is(err, catalog.ErrIdentityRefused) {
		t.Fatalf("other drive was not refused: %v", err)
	}
	// An unknown filesystem: comparable kind, no match.
	mismatch := checkVerdict(t, db, a, []device.Identity{{Kind: device.FSUUID, Value: "uuid-z"}}, catalog.IdentityMismatch)
	if err := mismatch.Err("A", "/mnt/x"); !errors.Is(err, catalog.ErrIdentityRefused) {
		t.Fatalf("mismatch was not refused: %v", err)
	}
	// Nothing comparable (a label is only a hint; a kind A never recorded).
	checkVerdict(t, db, a, []device.Identity{labelX}, catalog.IdentityUnknown)
	checkVerdict(t, db, a, []device.Identity{{Kind: device.VolumeSerial, Value: "1234-ABCD"}}, catalog.IdentityUnknown)
	checkVerdict(t, db, a, nil, catalog.IdentityUnknown)
	if err := (catalog.IdentityCheck{Verdict: catalog.IdentityUnknown}).Err("A", "/mnt/x"); err != nil {
		t.Fatalf("unknown identity refused: %v", err)
	}
	// A drive with no identities recorded yet.
	db2, fresh := identityDrives(t, "Fresh")
	checkVerdict(t, db2, fresh[0].ID, []device.Identity{wwnA, uuidA}, catalog.IdentityUnknown)
}

func TestCheckIdentityNewDrive(t *testing.T) {
	t.Parallel()
	db, drives := identityDrives(t, "A")
	record(t, db, drives[0].ID, wwnA, uuidA)
	// Scanning A again as a new drive.
	if check := checkVerdict(t, db, "", []device.Identity{wwnA, uuidA}, catalog.IdentityOtherDrive); check.Err("", "/mnt/a") == nil {
		t.Fatal("a known mount scanned as a new drive was not refused")
	}
	// Another partition (or a reformat) of A's disk is a new volume.
	checkVerdict(t, db, "", []device.Identity{wwnA, uuidB}, catalog.IdentityUnknown)
	// Disk identities never point at another drive: it may be a partition.
	checkVerdict(t, db, "", []device.Identity{wwnA}, catalog.IdentityUnknown)
	checkVerdict(t, db, "", []device.Identity{wwnB, uuidB}, catalog.IdentityUnknown)
}

func TestCheckIdentityPartitionsOfOneDisk(t *testing.T) {
	t.Parallel()
	db, drives := identityDrives(t, "P1", "P2")
	p1, p2 := drives[0].ID, drives[1].ID
	record(t, db, p1, wwnA, uuidA)
	record(t, db, p2, wwnA, uuidB)
	// The shared disk never makes P2's partition look like P1.
	checkVerdict(t, db, p1, []device.Identity{wwnA, uuidB}, catalog.IdentityOtherDrive)
	checkVerdict(t, db, p1, []device.Identity{wwnA, uuidA}, catalog.IdentityMatch)
	// Without volume identities a partition of the same disk is unknown.
	checkVerdict(t, db, p1, []device.Identity{wwnA}, catalog.IdentityUnknown)
	// Sharing a disk is not a conflict.
	stored, err := db.DriveIdentities(context.Background(), p1)
	if err != nil || len(stored) != 2 || stored[0].Kind != device.WWN || len(stored[0].SharedWith) != 1 || stored[0].Conflict || stored[1].Conflict {
		t.Fatalf("partitions of one disk: %#v, %v", stored, err)
	}
}

func TestCloneConflictIsReportedAndNeverDecides(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db, drives := identityDrives(t, "Original", "Clone")
	original, clone := drives[0].ID, drives[1].ID
	// A dd clone: same filesystem and partition UUIDs, different disks.
	part := device.Identity{Kind: device.PartUUID, Value: "p-1"}
	record(t, db, original, wwnA, uuidA, part)
	record(t, db, clone, wwnB, uuidA, part)

	stored, err := db.DriveIdentities(ctx, original)
	if err != nil {
		t.Fatal(err)
	}
	var conflicts []string
	for _, item := range stored {
		if item.Conflict {
			if item.SharedWith[0].ID != clone || item.SharedWith[0].Name != "Clone" {
				t.Fatalf("shared with: %#v", item.SharedWith)
			}
			conflicts = append(conflicts, item.Kind)
		}
	}
	if !slices.Equal(conflicts, []string{device.FSUUID, device.PartUUID}) || stored[0].Kind != device.WWN || !stored[0].Strong {
		t.Fatalf("stored identities: %#v", stored)
	}
	// The shared UUIDs are ignored; the disk can only refuse the copy.
	check := checkVerdict(t, db, original, []device.Identity{wwnA, uuidA, part}, catalog.IdentityUnknown)
	if len(check.Ignored) != 2 {
		t.Fatalf("ignored: %#v", check.Ignored)
	}
	checkVerdict(t, db, original, []device.Identity{wwnB, uuidA, part}, catalog.IdentityMismatch)
	// Only the shared UUIDs visible (no disk identity): unknown, never a match.
	checkVerdict(t, db, original, []device.Identity{uuidA, part}, catalog.IdentityUnknown)
	// A third copy scanned as new must be refused: it looks like both.
	other := checkVerdict(t, db, "", []device.Identity{uuidA}, catalog.IdentityOtherDrive)
	if len(other.OtherDrives) != 2 {
		t.Fatalf("other drives: %#v", other.OtherDrives)
	}
}

func TestRecordIdentitiesKeepsFirstSeen(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "catalog.db")
	db := openCatalog(t, path)
	drive, err := db.CreateDrive(ctx, catalog.NewDrive{Name: "Seen"})
	if err != nil {
		t.Fatal(err)
	}
	record(t, db, drive.ID, uuidA)
	if _, err := openRaw(t, path).Exec(`UPDATE device_identities SET first_seen=100, last_seen=100`); err != nil {
		t.Fatal(err)
	}
	record(t, db, drive.ID, uuidA, uuidA)
	stored, err := db.DriveIdentities(ctx, drive.ID)
	if err != nil || len(stored) != 1 || stored[0].FirstSeen.Unix() != 100 || stored[0].LastSeen.Unix() <= 100 {
		t.Fatalf("stored: %#v, %v", stored, err)
	}
}
