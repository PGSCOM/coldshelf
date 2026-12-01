package main

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/CAOShurong/coldshelf/internal/catalog"
	"github.com/CAOShurong/coldshelf/internal/verify"
)

func TestMaxRateAndVerifyLockFromTheCLI(t *testing.T) {
	t.Parallel()
	dbPath := filepath.Join(t.TempDir(), "catalog.db")
	root := filepath.Join(t.TempDir(), "drive")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "a.txt"), []byte("alpha"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := run([]string{"scan", root, "--name", "Rated", "--hash", "full", "--max-rate", "fast", "--db", dbPath}, io.Discard, io.Discard); err == nil || !strings.Contains(err.Error(), "invalid rate") {
		t.Fatalf("invalid --max-rate: %v", err)
	}
	if err := run([]string{"scan", root, "--name", "Rated", "--hash", "full", "--max-rate", "1G", "--json", "--db", dbPath}, io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
	if err := run([]string{"verify", "Rated", "--path", root, "--max-rate", "50MiB/s", "--db", dbPath}, io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}

	// Another process holds a live run of the drive: a second verify, new or
	// resumed, is refused with exit status 1 and changes nothing.
	other, err := catalog.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	ctx := context.Background()
	drive, err := other.ResolveDrive(ctx, "Rated")
	if err != nil {
		t.Fatal(err)
	}
	held, err := other.StartVerifyRun(ctx, drive.ID, *drive.LatestSnapshotID, root)
	if err != nil {
		t.Fatal(err)
	}
	for _, extra := range [][]string{nil, {"--resume"}} {
		args := append([]string{"verify", "Rated", "--path", root, "--db", dbPath}, extra...)
		err := run(args, io.Discard, io.Discard)
		if !errors.Is(err, catalog.ErrVerifyBusy) || exitCode(err) != 1 {
			t.Fatalf("%v over a live run: exit %d, %v", extra, exitCode(err), err)
		}
	}
	if current, err := other.GetVerifyRun(ctx, held.ID); err != nil || current.Status != "running" || current.FilesOK != 0 {
		t.Fatalf("held run changed: %#v, %v", current, err)
	}
}

func TestVerifyProgressLine(t *testing.T) {
	t.Parallel()
	if got := verifyProgressLine(verify.Progress{Files: 2, Bytes: 2000}); got != "Checked 2 files · read 2.00 KB" {
		t.Fatalf("without totals: %q", got)
	}
	got := verifyProgressLine(verify.Progress{Files: 2, Bytes: 2000, PriorFiles: 3, PriorBytes: 1000, TotalFiles: 10, TotalBytes: 9000})
	if got != "Checked 5 of 10 files · read 3.00 KB of 9.00 KB" {
		t.Fatalf("resumed with totals: %q", got)
	}
}
