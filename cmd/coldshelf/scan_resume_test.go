package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/CAOShurong/coldshelf/internal/catalog"
)

func TestScanResumeFromTheCLI(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "catalog.db")
	root := filepath.Join(t.TempDir(), "drive")
	if err := os.MkdirAll(filepath.Join(root, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"a.txt", "sub/b.txt", "sub/c.txt"} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(name), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := run([]string{"scan", root, "--resume", "--db", dbPath}, io.Discard, io.Discard); err == nil || !strings.Contains(err.Error(), "--resume needs --drive") {
		t.Fatalf("resume without --drive: %v", err)
	}
	if err := run([]string{"scan", root, "--name", "Box", "--db", dbPath}, io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
	c, err := catalog.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	drive, err := c.ResolveDrive(ctx, "Box")
	if err != nil {
		t.Fatal(err)
	}
	// A scan stopped after storing one file, as Ctrl-C leaves it.
	writer, err := c.StartScan(ctx, drive.ID, root, catalog.ScanOptions{HashMode: "full", Exclude: []string{"*.tmp"}, BatchRows: 1})
	if err != nil {
		t.Fatal(err)
	}
	if err := writer.Add(catalog.Entry{Path: "a.txt", Name: "a.txt", Kind: "file", Size: 5, Hash: "sha256:stored"}); err != nil {
		t.Fatal(err)
	}
	if err := writer.Interrupt(errors.New("interrupt")); err != nil {
		t.Fatal(err)
	}
	if err := run([]string{"scan", root, "--drive", "Box", "--resume", "--hash", "quick", "--exclude", "*.tmp", "--db", dbPath}, io.Discard, io.Discard); err == nil || !strings.Contains(err.Error(), "different options") {
		t.Fatalf("resume with another hash mode: %v", err)
	}
	var stdout, stderr bytes.Buffer
	if err := run([]string{"scan", root, "--drive", "Box", "--resume", "--hash", "full", "--exclude", "*.tmp", "--db", dbPath}, &stdout, &stderr); err != nil {
		t.Fatalf("resume: %v\n%s", err, stderr.String())
	}
	if !strings.Contains(stderr.String(), "Resuming snapshot") || !strings.Contains(stdout.String(), "Files:      3") {
		t.Fatalf("resume output:\n%s\n%s", stdout.String(), stderr.String())
	}
	snapshot, err := c.GetSnapshot(ctx, writer.ID())
	if err != nil || snapshot.Status != "complete" || snapshot.FileCount != 3 {
		t.Fatalf("resumed snapshot: %#v, %v", snapshot, err)
	}
	// The stored file was not read again: its hash is the stored one.
	hits, err := c.Search(ctx, "a.txt", drive.ID, 10)
	if err != nil || len(hits) != 1 || hits[0].Hash != "sha256:stored" {
		t.Fatalf("stored entry re-read: %#v, %v", hits, err)
	}

	// A live verification of the drive refuses a scan.
	drive, _ = c.ResolveDrive(ctx, "Box")
	if _, err := c.StartVerifyRun(ctx, drive.ID, *drive.LatestSnapshotID, root); err != nil {
		t.Fatal(err)
	}
	if err := run([]string{"scan", root, "--drive", "Box", "--db", dbPath}, io.Discard, io.Discard); !errors.Is(err, catalog.ErrScanBusy) {
		t.Fatalf("scan during a verification: %v", err)
	}
}
