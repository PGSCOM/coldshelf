package scanner_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/CAOShurong/coldshelf/internal/catalog"
	"github.com/CAOShurong/coldshelf/internal/scanner"
)

// makeDriveTree builds 3 directories × 50 files under base/drive. The last
// file walked, d2/zz-needle.txt, is the only one named "needle".
func makeDriveTree(t *testing.T) string {
	t.Helper()
	root := filepath.Join(t.TempDir(), "drive")
	for d := 0; d < 3; d++ {
		dir := filepath.Join(root, fmt.Sprintf("d%d", d))
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		for f := 0; f < 50; f++ {
			name := fmt.Sprintf("file-%02d.txt", f)
			if d == 2 && f == 49 {
				name = "zz-needle.txt"
			}
			if err := os.WriteFile(filepath.Join(dir, name), []byte(name), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	return root
}

// scanIntoCatalog mirrors the CLI flow: Fail the snapshot when Scan returns an
// error, Complete it otherwise. afterYield runs after each stored entry.
func scanIntoCatalog(t *testing.T, c *catalog.Catalog, driveID, root string, mode scanner.HashMode, afterYield func(n int)) (catalog.Snapshot, scanner.Result, error) {
	t.Helper()
	ctx := context.Background()
	writer, err := c.StartSnapshot(ctx, driveID, root, string(mode))
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	result, scanErr := scanner.Scan(ctx, root, scanner.Options{HashMode: mode},
		func(entry catalog.Entry) error {
			if err := writer.Add(entry); err != nil {
				return err
			}
			n++
			if afterYield != nil {
				afterYield(n)
			}
			return nil
		}, nil,
		func(string, error) { writer.AddError() })
	if scanErr != nil {
		if err := writer.Fail(scanErr); err != nil {
			t.Fatal(err)
		}
	} else if _, err := writer.Complete(); err != nil {
		t.Fatal(err)
	}
	snapshot, err := c.GetSnapshot(ctx, writer.ID())
	if err != nil {
		t.Fatal(err)
	}
	return snapshot, result, scanErr
}

func openTestCatalog(t *testing.T, root string) (*catalog.Catalog, catalog.Drive) {
	t.Helper()
	c, err := catalog.Open(filepath.Join(t.TempDir(), "catalog.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	drive, err := c.CreateDrive(context.Background(), catalog.NewDrive{Name: "archive", SourcePath: root})
	if err != nil {
		t.Fatal(err)
	}
	return c, drive
}

func TestScanFailsWhenRootDisappearsAndKeepsLatestSnapshot(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := makeDriveTree(t)
	c, drive := openTestCatalog(t, root)

	first, _, err := scanIntoCatalog(t, c, drive.ID, root, scanner.HashNone, nil)
	if err != nil || first.Status != "complete" || first.FileCount != 150 {
		t.Fatalf("baseline scan: err=%v snapshot=%#v", err, first)
	}

	second, _, err := scanIntoCatalog(t, c, drive.ID, root, scanner.HashNone, func(n int) {
		if n == 20 {
			if err := os.Rename(root, root+"-unplugged"); err != nil {
				t.Error(err)
			}
		}
	})
	if !errors.Is(err, scanner.ErrRootUnavailable) {
		t.Fatalf("expected ErrRootUnavailable, got %v", err)
	}
	if second.Status != "failed" {
		t.Fatalf("partial snapshot must fail, got %#v", second)
	}

	drive, err = c.GetDrive(ctx, drive.ID)
	if err != nil {
		t.Fatal(err)
	}
	if drive.LatestSnapshotID == nil || *drive.LatestSnapshotID != first.ID || drive.FileCount != 150 {
		t.Fatalf("latest snapshot must stay %d with 150 files, got %v / %d", first.ID, drive.LatestSnapshotID, drive.FileCount)
	}
	hits, err := c.Search(ctx, "needle", "", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 1 || hits[0].SnapshotID != first.ID {
		t.Fatalf("search must still find the file from snapshot %d, got %#v", first.ID, hits)
	}
}

func TestScanFailsWhenRootIsReplaced(t *testing.T) {
	t.Parallel()
	root := makeDriveTree(t)
	n := 0
	_, err := scanner.Scan(context.Background(), root, scanner.Options{}, func(catalog.Entry) error {
		n++
		if n == 20 {
			if err := os.Rename(root, root+"-unplugged"); err != nil {
				return err
			}
			if err := os.Mkdir(root, 0o755); err != nil {
				return err
			}
		}
		return nil
	}, nil, nil)
	if !errors.Is(err, scanner.ErrRootUnavailable) {
		t.Fatalf("expected ErrRootUnavailable, got %v", err)
	}
}

func TestScanFailsWhenRootDisappearsAfterLastEntry(t *testing.T) {
	t.Parallel()
	root := filepath.Join(t.TempDir(), "drive")
	if err := os.Mkdir(root, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "only.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := scanner.Scan(context.Background(), root, scanner.Options{}, func(catalog.Entry) error {
		return os.Rename(root, root+"-unplugged")
	}, nil, nil)
	if !errors.Is(err, scanner.ErrRootUnavailable) {
		t.Fatalf("expected ErrRootUnavailable, got %v", err)
	}
}

func TestScanCompletesWithIsolatedErrorUnderIntactRoot(t *testing.T) {
	t.Parallel()
	skipWithoutPermissions(t)
	root := makeDriveTree(t)
	if err := os.Chmod(filepath.Join(root, "d1", "file-07.txt"), 0); err != nil {
		t.Fatal(err)
	}
	c, drive := openTestCatalog(t, root)
	snapshot, result, err := scanIntoCatalog(t, c, drive.ID, root, scanner.HashFull, nil)
	if err != nil {
		t.Fatalf("an unreadable file must not abort the scan: %v", err)
	}
	if result.Errors != 1 || snapshot.Status != "complete" || snapshot.ErrorCount != 1 || snapshot.FileCount != 150 {
		t.Fatalf("unexpected result %#v snapshot %#v", result, snapshot)
	}
}

func skipWithoutPermissions(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs POSIX permissions enforced for the current user")
	}
}

// chmodRestored changes a path's mode and restores 0o755 before cleanup.
func chmodRestored(t *testing.T, path string, mode os.FileMode) {
	t.Helper()
	if err := os.Chmod(path, mode); err != nil {
		t.Error(err)
	}
	t.Cleanup(func() { os.Chmod(path, 0o755) })
}

func TestScanFailsWhenRootCannotBeListed(t *testing.T) {
	t.Parallel()
	skipWithoutPermissions(t)
	ctx := context.Background()
	root := makeDriveTree(t)
	c, drive := openTestCatalog(t, root)
	first, _, err := scanIntoCatalog(t, c, drive.ID, root, scanner.HashNone, nil)
	if err != nil || first.Status != "complete" {
		t.Fatalf("baseline scan: err=%v snapshot=%#v", err, first)
	}

	chmodRestored(t, root, 0o311)
	second, _, err := scanIntoCatalog(t, c, drive.ID, root, scanner.HashNone, nil)
	if !errors.Is(err, scanner.ErrRootUnavailable) || second.Status != "failed" {
		t.Fatalf("an unlistable root must fail the scan: err=%v snapshot=%#v", err, second)
	}
	drive, err = c.GetDrive(ctx, drive.ID)
	if err != nil {
		t.Fatal(err)
	}
	if drive.LatestSnapshotID == nil || *drive.LatestSnapshotID != first.ID || drive.FileCount != 150 {
		t.Fatalf("latest snapshot must stay %d with 150 files, got %v / %d", first.ID, drive.LatestSnapshotID, drive.FileCount)
	}
}

// A stale mount point can keep answering Stat with the same identity while
// reads fail, so the root check must do real I/O to notice.
func TestScanFailsWhenRootStopsBeingReadable(t *testing.T) {
	t.Parallel()
	skipWithoutPermissions(t)
	root := makeDriveTree(t)
	n := 0
	_, err := scanner.Scan(context.Background(), root, scanner.Options{}, func(catalog.Entry) error {
		n++
		if n == 20 {
			chmodRestored(t, filepath.Join(root, "d1"), 0)
			chmodRestored(t, root, 0o311)
		}
		return nil
	}, nil, nil)
	if !errors.Is(err, scanner.ErrRootUnavailable) {
		t.Fatalf("expected ErrRootUnavailable, got %v", err)
	}
}
