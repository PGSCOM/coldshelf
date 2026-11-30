package scanner_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/CAOShurong/coldshelf/internal/scanner"
)

func skipWithoutPermissionChecks(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs POSIX permissions enforced for the current user")
	}
}

func TestUnreadableFileIsStoredAsHashErrorAndStaysUnhashed(t *testing.T) {
	t.Parallel()
	skipWithoutPermissionChecks(t)
	ctx := context.Background()
	root := makeDriveTree(t)
	if err := os.Chmod(filepath.Join(root, "d1", "file-07.txt"), 0); err != nil {
		t.Fatal(err)
	}
	c, drive := openTestCatalog(t, root)
	snapshot, _, err := scanIntoCatalog(t, c, drive.ID, root, scanner.HashFull, nil)
	if err != nil || snapshot.Status != "complete" {
		t.Fatalf("scan must complete: %v, %#v", err, snapshot)
	}
	report, err := c.SnapshotErrors(ctx, snapshot.ID, 10)
	if err != nil {
		t.Fatal(err)
	}
	if report.ErrorCount != 1 || report.Stored != 1 {
		t.Fatalf("unexpected report %#v", report)
	}
	if got := report.Errors[0]; got.Path != "d1/file-07.txt" || got.Op != "hash" || got.Message == "" {
		t.Fatalf("scan error = %#v, want d1/file-07.txt hash", got)
	}
	entries, err := c.ListEntries(ctx, snapshot.ID, "d1", 100, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if entry.Name == "file-07.txt" && entry.Hash != "" {
			t.Fatalf("unreadable file got a hash: %#v", entry)
		}
		if entry.Name == "file-08.txt" && entry.Hash == "" {
			t.Fatalf("readable neighbour lost its hash: %#v", entry)
		}
	}
}

func TestUnreadableDirectoryIsStoredAsWalkError(t *testing.T) {
	t.Parallel()
	skipWithoutPermissionChecks(t)
	ctx := context.Background()
	root := makeDriveTree(t)
	locked := filepath.Join(root, "d1")
	if err := os.Chmod(locked, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(locked, 0o755) })
	c, drive := openTestCatalog(t, root)
	snapshot, _, err := scanIntoCatalog(t, c, drive.ID, root, scanner.HashNone, nil)
	if err != nil || snapshot.Status != "complete" {
		t.Fatalf("scan must complete: %v, %#v", err, snapshot)
	}
	report, err := c.SnapshotErrors(ctx, snapshot.ID, 10)
	if err != nil {
		t.Fatal(err)
	}
	if report.Stored != 1 || report.Errors[0].Path != "d1" || report.Errors[0].Op != "walk" {
		t.Fatalf("unexpected report %#v", report)
	}
}

func TestUnreadableRootFailsScanAndKeepsRootWalkError(t *testing.T) {
	t.Parallel()
	skipWithoutPermissionChecks(t)
	ctx := context.Background()
	root := makeDriveTree(t)
	if err := os.Chmod(root, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(root, 0o755) })
	c, drive := openTestCatalog(t, root)
	snapshot, _, err := scanIntoCatalog(t, c, drive.ID, root, scanner.HashNone, nil)
	if !errors.Is(err, scanner.ErrRootUnavailable) || snapshot.Status != "failed" {
		t.Fatalf("want failed snapshot with ErrRootUnavailable, got %v, %#v", err, snapshot)
	}
	report, err := c.SnapshotErrors(ctx, snapshot.ID, 10)
	if err != nil {
		t.Fatal(err)
	}
	if report.Stored != 1 || report.Errors[0].Path != "" || report.Errors[0].Op != "walk" {
		t.Fatalf("root listing error not kept: %#v", report)
	}
}

func TestRootRemovedMidScanKeepsItsErrors(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := makeDriveTree(t)
	c, drive := openTestCatalog(t, root)
	snapshot, _, err := scanIntoCatalog(t, c, drive.ID, root, scanner.HashNone, func(n int) {
		if n == 20 {
			if err := os.Rename(root, root+"-unplugged"); err != nil {
				t.Error(err)
			}
		}
	})
	if !errors.Is(err, scanner.ErrRootUnavailable) || snapshot.Status != "failed" {
		t.Fatalf("want failed snapshot with ErrRootUnavailable, got %v, %#v", err, snapshot)
	}
	report, err := c.SnapshotErrors(ctx, snapshot.ID, 10)
	if err != nil {
		t.Fatal(err)
	}
	if report.Status != "failed" || report.ErrorCount == 0 || report.Stored != report.ErrorCount {
		t.Fatalf("failed scan must keep its errors: %#v", report)
	}
	for _, item := range report.Errors {
		if item.Op != "stat" && item.Op != "walk" {
			t.Fatalf("unexpected operation for a vanished root: %#v", item)
		}
	}
}
