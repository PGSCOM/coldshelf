package catalog_test

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/CAOShurong/coldshelf/internal/device"
)

func TestOpenMigratesPreservationVersionTenCatalogToCapacity(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "preservation-v10.db")
	createSchemaFixture(t, path, "preservation-v10.sql")

	db := openCatalog(t, path)
	if got := metadataValue(t, path, "preservation_schema_version"); got != "11" {
		t.Fatalf("preservation_schema_version = %q, want 11", got)
	}
	if got := metadataValue(t, path, "schema_version"); got != "2" {
		t.Fatalf("schema_version = %q, want upstream 2 untouched", got)
	}
	var kept int
	if err := openRaw(t, path).QueryRow(`SELECT (SELECT COUNT(*) FROM archive_members) + (SELECT COUNT(*) FROM scan_errors WHERE op='archive')`).Scan(&kept); err != nil || kept != 2 {
		t.Fatalf("v10 rows lost: %d, %v", kept, err)
	}
	if got, err := db.DriveCapacities(ctx); err != nil || len(got) != 0 {
		t.Fatalf("capacities after migration = %#v, %v; want none (unknown)", got, err)
	}
	drive, err := db.ResolveDrive(ctx, "Upstream")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.RecordCapacity(ctx, drive.ID, device.Space{Total: 4_000_000, Free: 1_000_000}); err != nil {
		t.Fatal(err)
	}
	if err := db.RecordCapacity(ctx, drive.ID, device.Space{Total: 4_000_000, Free: 900_000}); err != nil {
		t.Fatal(err)
	}
	got, err := db.DriveCapacities(ctx)
	if err != nil || len(got) != 1 || got[0].DriveID != drive.ID || got[0].TotalBytes != 4_000_000 || got[0].FreeBytes != 900_000 || got[0].ObservedAt.IsZero() {
		t.Fatalf("capacities = %#v, %v; want the latest reading only", got, err)
	}
	assertCatalogIntegrity(t, path)
}

func TestRecordCapacityIgnoresImpossibleReadings(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "preservation-v10.db")
	createSchemaFixture(t, path, "preservation-v10.sql")
	db := openCatalog(t, path)
	drive, err := db.ResolveDrive(ctx, "Upstream")
	if err != nil {
		t.Fatal(err)
	}
	for _, space := range []device.Space{{}, {Total: 10, Free: 11}, {Total: 1 << 63, Free: 0}} {
		if err := db.RecordCapacity(ctx, drive.ID, space); err != nil {
			t.Fatalf("RecordCapacity(%+v) = %v", space, err)
		}
	}
	if got, err := db.DriveCapacities(ctx); err != nil || len(got) != 0 {
		t.Fatalf("capacities = %#v, %v; want impossible readings ignored", got, err)
	}
}
