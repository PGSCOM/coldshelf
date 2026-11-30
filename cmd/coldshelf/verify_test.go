package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/CAOShurong/coldshelf/internal/catalog"
	"github.com/CAOShurong/coldshelf/internal/scanner"
)

func TestVerifyCommandExitCodes(t *testing.T) {
	t.Parallel()
	dbPath := filepath.Join(t.TempDir(), "catalog.db")
	root := filepath.Join(t.TempDir(), "drive")
	if err := os.MkdirAll(filepath.Join(root, "docs"), 0o755); err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{"docs/a.txt": "alpha", "docs/b.txt": "bravo", "top.txt": "top"} {
		if err := os.WriteFile(filepath.Join(root, filepath.FromSlash(name)), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := run([]string{"scan", root, "--name", "Cold 1", "--hash", "full", "--json", "--db", dbPath}, io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}

	var stdout bytes.Buffer
	err := run([]string{"verify", "Cold 1", "--path", root, "--db", dbPath}, &stdout, io.Discard)
	if exitCode(err) != 0 || !strings.Contains(stdout.String(), "· complete") || !strings.Contains(stdout.String(), "OK:          3") {
		t.Fatalf("clean verify: exit %d (%v)\n%s", exitCode(err), err, stdout.String())
	}

	path := filepath.Join(root, "docs", "b.txt")
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("BRAVO"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	stdout.Reset()
	err = run([]string{"verify", "--json", "Cold 1", "--path", root, "--db", dbPath}, &stdout, io.Discard)
	if exitCode(err) != 2 {
		t.Fatalf("corrupt file: exit %d (%v)", exitCode(err), err)
	}
	var report struct {
		Run struct {
			Status       string `json:"status"`
			FilesCorrupt int64  `json:"files_corrupt"`
		} `json:"run"`
		TotalResults int64 `json:"total_results"`
		Results      []struct {
			Path, Outcome string
		} `json:"results"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &report); err != nil {
		t.Fatal(err)
	}
	if report.Run.Status != "complete" || report.Run.FilesCorrupt != 1 || report.TotalResults != 1 || report.Results[0].Path != "docs/b.txt" || report.Results[0].Outcome != "corrupt" {
		t.Fatalf("unexpected JSON: %+v", report)
	}

	if err := run([]string{"verify", "Cold 1", "--path", t.TempDir(), "--db", dbPath}, io.Discard, io.Discard); exitCode(err) != 1 || !strings.Contains(err.Error(), "does not look like") {
		t.Fatalf("wrong mount: exit %d (%v)", exitCode(err), err)
	}
	if err := run([]string{"verify", "Cold 1", "--path", root, "--resume", "--db", dbPath}, io.Discard, io.Discard); exitCode(err) != 1 {
		t.Fatalf("nothing to resume: exit %d (%v)", exitCode(err), err)
	}
	if err := run([]string{"verify", "Cold 1", "--db", dbPath}, io.Discard, io.Discard); exitCode(err) != 1 || !strings.Contains(err.Error(), "usage") {
		t.Fatalf("missing --path: exit %d (%v)", exitCode(err), err)
	}
}

func TestVerifyRefusesAHashStrippedImport(t *testing.T) {
	t.Parallel()
	source := filepath.Join(t.TempDir(), "source.db")
	root := filepath.Join(t.TempDir(), "drive")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "top.txt"), []byte("top"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := run([]string{"scan", root, "--name", "Round trip", "--hash", "full", "--json", "--db", source}, io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
	// Without --trust-full-hashes, import strips every sha256: value.
	target := filepath.Join(t.TempDir(), "target.db")
	if err := run([]string{"import-catalog", source, "--db", target}, io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
	err := run([]string{"verify", "Round trip", "--path", root, "--db", target}, io.Discard, io.Discard)
	if exitCode(err) != 1 || !strings.Contains(err.Error(), "no full SHA-256 hashes") {
		t.Fatalf("hash-stripped reference: exit %d (%v)", exitCode(err), err)
	}
}

func TestVerifyExitsTwoForUnhashedFilesUnlessAllowed(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "catalog.db")
	root := filepath.Join(t.TempDir(), "drive")
	if err := os.MkdirAll(filepath.Join(root, "docs"), 0o755); err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{"top.txt": "top", "docs/a.txt": "alpha"} {
		if err := os.WriteFile(filepath.Join(root, filepath.FromSlash(name)), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	c, err := catalog.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	drive, err := c.CreateDrive(ctx, catalog.NewDrive{Name: "Mixed"})
	if err != nil {
		t.Fatal(err)
	}
	writer, err := c.StartSnapshot(ctx, drive.ID, root, "full")
	if err != nil {
		t.Fatal(err)
	}
	topHash, _, err := scanner.FullHash(ctx, strings.NewReader("top"))
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range []catalog.Entry{
		{Path: "docs", Name: "docs", Kind: "directory"},
		{Path: "docs/a.txt", ParentPath: "docs", Name: "a.txt", Kind: "file", Size: 5}, // a failed hash: unhashed
		{Path: "top.txt", Name: "top.txt", Kind: "file", Size: 3, Hash: topHash},
	} {
		if err := writer.Add(entry); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := writer.Complete(); err != nil {
		t.Fatal(err)
	}
	c.Close()

	var stdout bytes.Buffer
	err = run([]string{"verify", "Mixed", "--path", root, "--db", dbPath}, &stdout, io.Discard)
	if exitCode(err) != 2 || !strings.Contains(err.Error(), "1 file(s) have no full hash") || !strings.Contains(stdout.String(), "exit status 2 unless --allow-unhashed") {
		t.Fatalf("unhashed file: exit %d (%v)\n%s", exitCode(err), err, stdout.String())
	}
	if err := run([]string{"verify", "Mixed", "--path", root, "--allow-unhashed", "--db", dbPath}, io.Discard, io.Discard); exitCode(err) != 0 {
		t.Fatalf("--allow-unhashed: exit %d (%v)", exitCode(err), err)
	}
}

func TestExitCodeWrapsProblems(t *testing.T) {
	t.Parallel()
	if got := exitCode(errors.Join(errors.New("context"), problemsFoundError{"3 problems"})); got != 2 {
		t.Fatalf("wrapped problems exit %d", got)
	}
	if got := exitCode(errors.New("failed")); got != 1 {
		t.Fatalf("failure exit %d", got)
	}
}
