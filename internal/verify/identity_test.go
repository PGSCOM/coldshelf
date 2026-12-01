package verify_test

import (
	"context"
	"errors"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/CAOShurong/coldshelf/internal/catalog"
	"github.com/CAOShurong/coldshelf/internal/device"
	"github.com/CAOShurong/coldshelf/internal/verify"
)

func identifyAs(ids ...device.Identity) func(string) ([]device.Identity, error) {
	return func(string) ([]device.Identity, error) { return ids, nil }
}

var (
	archiveUUID = device.Identity{Kind: device.FSUUID, Value: "uuid-archive"}
	otherUUID   = device.Identity{Kind: device.FSUUID, Value: "uuid-other"}
)

func (f *fixture) runs(t *testing.T) []catalog.VerifyRun {
	t.Helper()
	runs, err := f.c.ListVerifyRuns(context.Background(), f.drive.ID, 10)
	if err != nil {
		t.Fatal(err)
	}
	return runs
}

func TestVerifyRecordsIdentityAndRefusesAMismatchUnlessForced(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFixture(t)
	if _, err := f.verify(t, verify.Options{Identify: identifyAs(archiveUUID)}); err != nil {
		t.Fatal(err)
	}
	if stored, err := f.c.DriveIdentities(ctx, f.drive.ID); err != nil || len(stored) != 1 || stored[0].Identity != archiveUUID {
		t.Fatalf("identity not recorded after a complete verify: %#v, %v", stored, err)
	}
	// Same files, different filesystem: refused before anything is read.
	before := treeState(t, f.root)
	if _, err := f.verify(t, verify.Options{Identify: identifyAs(otherUUID)}); !errors.Is(err, verify.ErrRefused) || !errors.Is(err, catalog.ErrIdentityRefused) {
		t.Fatalf("mismatch: %v", err)
	}
	if runs := f.runs(t); len(runs) != 1 {
		t.Fatalf("a refused verify created a run: %#v", runs)
	}
	if run, err := f.verify(t, verify.Options{Identify: identifyAs(otherUUID), ForceIdentity: true}); err != nil || run.Status != "complete" {
		t.Fatalf("forced verify: %#v, %v", run, err)
	}
	// A forced run never teaches the drive the other mount's identity.
	if stored, err := f.c.DriveIdentities(ctx, f.drive.ID); err != nil || len(stored) != 1 {
		t.Fatalf("a forced verify recorded identities: %#v, %v", stored, err)
	}
	if after := treeState(t, f.root); !reflect.DeepEqual(after, before) {
		t.Fatal("verify changed the source tree")
	}
}

func TestVerifyRefusesAnotherDrivesIdentity(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFixture(t)
	other, err := f.c.CreateDrive(ctx, catalog.NewDrive{Name: "Other"})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.c.RecordIdentities(ctx, other.ID, []device.Identity{otherUUID}); err != nil {
		t.Fatal(err)
	}
	// Archive has no identity yet, but the mount is known to be "Other".
	_, err = f.verify(t, verify.Options{Identify: identifyAs(otherUUID)})
	if !errors.Is(err, catalog.ErrIdentityRefused) || !errors.Is(err, verify.ErrRefused) {
		t.Fatalf("other drive's mount: %v", err)
	}
	if runs := f.runs(t); len(runs) != 0 {
		t.Fatalf("refusal created runs: %#v", runs)
	}
}

func TestIdentityMatchNeverSkipsTheTopLevelCheck(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFixtureWith(t, "f1.txt", "f2.txt", "f3.txt")
	if err := f.c.RecordIdentities(ctx, f.drive.ID, []device.Identity{archiveUUID}); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"f1.txt", "f2.txt", "f3.txt"} {
		if err := os.Remove(f.path(name)); err != nil {
			t.Fatal(err)
		}
	}
	// Defense in depth: a match adds confidence, it never replaces the
	// content check (a bind mount or a clone can carry the right UUID).
	for _, ids := range [][]device.Identity{nil, {archiveUUID}} {
		_, err := f.verify(t, verify.Options{Identify: identifyAs(ids...)})
		if !errors.Is(err, verify.ErrRefused) || !strings.Contains(err.Error(), "does not look like drive") {
			t.Fatalf("identity %v skipped the top-level check: %v", ids, err)
		}
	}
	// A forced mismatch still keeps the top-level check.
	if _, err := f.verify(t, verify.Options{Identify: identifyAs(otherUUID), ForceIdentity: true}); !errors.Is(err, verify.ErrRefused) || errors.Is(err, catalog.ErrIdentityRefused) {
		t.Fatalf("forced mismatch: %v", err)
	}
}

func TestUnreadableIdentityFallsBackToTheTopLevelCheck(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	failing := func(string) ([]device.Identity, error) { return nil, errors.New("no /proc") }
	if run, err := f.verify(t, verify.Options{Identify: failing}); err != nil || run.Status != "complete" {
		t.Fatalf("verify with unreadable identity: %#v, %v", run, err)
	}
	if _, err := f.verify(t, verify.Options{Identify: failing, Mount: t.TempDir()}); !errors.Is(err, verify.ErrRefused) {
		t.Fatalf("wrong mount with unreadable identity: %v", err)
	}
}

func TestVerifyRefusesACloneOnAnotherDisk(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFixture(t)
	original := device.Identity{Kind: device.WWN, Value: "0xoriginal"}
	if err := f.c.RecordIdentities(ctx, f.drive.ID, []device.Identity{archiveUUID, original}); err != nil {
		t.Fatal(err)
	}
	// dd clone: same filesystem UUID and files, different disk.
	clone := identifyAs(archiveUUID, device.Identity{Kind: device.WWN, Value: "0xclone"})
	if _, err := f.verify(t, verify.Options{Identify: clone}); !errors.Is(err, catalog.ErrIdentityRefused) {
		t.Fatalf("clone on another disk: %v", err)
	}
	if runs := f.runs(t); len(runs) != 0 {
		t.Fatalf("refusal created runs: %#v", runs)
	}
	if _, err := f.verify(t, verify.Options{Identify: identifyAs(archiveUUID, original)}); err != nil {
		t.Fatalf("original disk: %v", err)
	}
}
