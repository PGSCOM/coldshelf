package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/CAOShurong/coldshelf/internal/catalog"
)

// seedErrorCatalog stores a complete snapshot with one error, then a newer
// failed snapshot with two, and returns their IDs.
func seedErrorCatalog(t *testing.T, dbPath string) (int64, int64) {
	t.Helper()
	ctx := context.Background()
	c, err := catalog.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	drive, err := c.CreateDrive(ctx, catalog.NewDrive{Name: "Archive 03"})
	if err != nil {
		t.Fatal(err)
	}
	complete, err := c.StartSnapshot(ctx, drive.ID, "/mnt/a3", "full")
	if err != nil {
		t.Fatal(err)
	}
	complete.AddError("Photos/locked.jpg", "hash", errors.New("open for hashing: permission denied"))
	if _, err := complete.Complete(); err != nil {
		t.Fatal(err)
	}
	failed, err := c.StartSnapshot(ctx, drive.ID, "/mnt/a3", "full")
	if err != nil {
		t.Fatal(err)
	}
	failed.AddError("Video", "walk", errors.New("readdirent: input/output error"))
	failed.AddError("Video/b.mov", "stat", errors.New("lstat: no such device"))
	if err := failed.Fail(errors.New("scan root is no longer available")); err != nil {
		t.Fatal(err)
	}
	return complete.ID(), failed.ID()
}

func TestErrorsCommandDefaultsToMostRecentSnapshotOfAnyStatus(t *testing.T) {
	t.Parallel()
	dbPath := filepath.Join(t.TempDir(), "catalog.db")
	_, failedID := seedErrorCatalog(t, dbPath)
	var stdout bytes.Buffer
	if err := run([]string{"errors", "Archive 03", "--db", dbPath}, &stdout, io.Discard); err != nil {
		t.Fatal(err)
	}
	out := stdout.String()
	for _, want := range []string{"snapshot " + itoa(failedID), "failed: scan root is no longer available", "2 counted, 2 stored", `walk  "Video"`, `stat  "Video/b.mov"`} {
		if !strings.Contains(out, want) {
			t.Fatalf("output lacks %q:\n%s", want, out)
		}
	}
}

func TestErrorsCommandJSONForChosenSnapshotAndLimit(t *testing.T) {
	t.Parallel()
	dbPath := filepath.Join(t.TempDir(), "catalog.db")
	completeID, failedID := seedErrorCatalog(t, dbPath)
	var stdout bytes.Buffer
	if err := run([]string{"errors", "--json", "Archive 03", "--snapshot", itoa(completeID), "--db", dbPath}, &stdout, io.Discard); err != nil {
		t.Fatal(err)
	}
	var report catalog.SnapshotErrors
	if err := json.Unmarshal(stdout.Bytes(), &report); err != nil {
		t.Fatal(err)
	}
	if report.SnapshotID != completeID || report.Status != "complete" || report.Stored != 1 || report.Errors[0].Path != "Photos/locked.jpg" || report.Errors[0].Op != "hash" {
		t.Fatalf("unexpected JSON report: %#v", report)
	}

	stdout.Reset()
	if err := run([]string{"errors", "Archive 03", "--snapshot", itoa(failedID), "--limit", "1", "--db", dbPath}, &stdout, io.Discard); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stdout.String(), "Showing 1 of 2 stored errors") {
		t.Fatalf("limit hint missing:\n%s", stdout.String())
	}
}

func TestErrorsCommandRejectsForeignSnapshotAndMissingDrive(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "catalog.db")
	completeID, _ := seedErrorCatalog(t, dbPath)
	c, err := catalog.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.CreateDrive(ctx, catalog.NewDrive{Name: "Other"}); err != nil {
		t.Fatal(err)
	}
	c.Close()
	if err := run([]string{"errors", "Other", "--snapshot", itoa(completeID), "--db", dbPath}, io.Discard, io.Discard); err == nil || !strings.Contains(err.Error(), "does not belong") {
		t.Fatalf("foreign snapshot: %v", err)
	}
	if err := run([]string{"errors", "Other", "--db", dbPath}, io.Discard, io.Discard); err == nil || !strings.Contains(err.Error(), "no snapshots") {
		t.Fatalf("drive without snapshots: %v", err)
	}
	if err := run([]string{"errors", "--db", dbPath}, io.Discard, io.Discard); err == nil || !strings.Contains(err.Error(), "usage") {
		t.Fatalf("missing drive argument: %v", err)
	}
}

func TestErrorsCommandExplainsImportedAndCleanSnapshots(t *testing.T) {
	t.Parallel()
	source := filepath.Join(t.TempDir(), "source.db")
	seedErrorCatalog(t, source)
	target := filepath.Join(t.TempDir(), "target.db")
	if err := run([]string{"import-catalog", source, "--db", target}, io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
	var stdout bytes.Buffer
	if err := run([]string{"errors", "Archive 03", "--db", target}, &stdout, io.Discard); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stdout.String(), "1 error(s) have no stored path: the snapshot was imported from another catalog") {
		t.Fatalf("imported snapshot explanation:\n%s", stdout.String())
	}

	c, err := catalog.Open(target)
	if err != nil {
		t.Fatal(err)
	}
	drive, err := c.CreateDrive(context.Background(), catalog.NewDrive{Name: "Clean"})
	if err != nil {
		t.Fatal(err)
	}
	writer, err := c.StartSnapshot(context.Background(), drive.ID, "/mnt/clean", "none")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := writer.Complete(); err != nil {
		t.Fatal(err)
	}
	c.Close()
	stdout.Reset()
	if err := run([]string{"errors", "Clean", "--db", target}, &stdout, io.Discard); err != nil {
		t.Fatal(err)
	}
	if out := stdout.String(); !strings.Contains(out, "No read errors recorded.") || strings.Contains(out, "stored path") {
		t.Fatalf("clean snapshot output:\n%s", out)
	}
}

func itoa(value int64) string { return strconv.FormatInt(value, 10) }
