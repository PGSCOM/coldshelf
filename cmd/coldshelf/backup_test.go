package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/CAOShurong/coldshelf/internal/catalog"
)

func TestParseBackupOptionsRequiresOut(t *testing.T) {
	t.Parallel()
	if _, err := parseBackupOptions([]string{"--json"}, io.Discard); err == nil || !strings.Contains(err.Error(), "--out") {
		t.Fatalf("missing --out accepted: %v", err)
	}
	options, err := parseBackupOptions([]string{"--db", "c.db", "--out", "b.db", "--json"}, io.Discard)
	if err != nil || options.dbPath != "c.db" || options.outPath != "b.db" || !options.jsonOutput {
		t.Fatalf("got %+v, %v", options, err)
	}
}

func TestBackupCommandJSONReportsFileHash(t *testing.T) {
	t.Parallel()
	dbPath := filepath.Join(t.TempDir(), "catalog.db")
	db, err := catalog.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	drive, err := db.CreateDrive(context.Background(), catalog.NewDrive{Name: "Archive"})
	if err != nil {
		t.Fatal(err)
	}
	// A scan holds its write transaction in another handle during the backup.
	writer, err := db.StartSnapshot(context.Background(), drive.ID, "/mnt", "full")
	if err != nil {
		t.Fatal(err)
	}
	if err := writer.Add(catalog.Entry{Path: "a.txt", Name: "a.txt", Kind: "file", Size: 1}); err != nil {
		t.Fatal(err)
	}

	out := filepath.Join(t.TempDir(), "backup.db")
	var stdout bytes.Buffer
	if err := run([]string{"backup", "--db", dbPath, "--out", out, "--json"}, &stdout, io.Discard); err != nil {
		t.Fatal(err)
	}
	if _, err := writer.Complete(); err != nil {
		t.Fatal(err)
	}
	var result catalog.BackupResult
	if err := json.Unmarshal(stdout.Bytes(), &result); err != nil {
		t.Fatalf("invalid JSON %q: %v", stdout.String(), err)
	}
	data, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(data)
	if result.SHA256 != hex.EncodeToString(sum[:]) || result.SizeBytes != int64(len(data)) || result.Path != out || result.Drives != 1 || result.Entries != 0 {
		t.Fatalf("result does not describe the file on disk: %+v", result)
	}
	if err := run([]string{"backup", "--db", dbPath, "--out", out}, io.Discard, io.Discard); err == nil {
		t.Fatal("second backup to the same file was accepted")
	}
}

func TestBackupCommandRefusesMissingCatalog(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "typo.db")
	out := filepath.Join(dir, "backup.db")
	err := run([]string{"backup", "--db", dbPath, "--out", out}, io.Discard, io.Discard)
	if err == nil || !strings.Contains(err.Error(), dbPath) {
		t.Fatalf("missing catalog accepted or unnamed: %v", err)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Fatalf("files created for a missing catalog: %v", entries)
	}
}
