package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/CAOShurong/coldshelf/internal/catalog"
)

func sha(content string) string {
	sum := sha256.Sum256([]byte(content))
	return hex.EncodeToString(sum[:])
}

func TestParseManifestOptions(t *testing.T) {
	t.Parallel()
	options, err := parseManifestOptions([]string{"Cold", "--allow-unhashed", "--snapshot", "4", "--out", "m.sha256", "--db", "c.db"}, io.Discard)
	if err != nil || options.drive != "Cold" || options.snapshotID != 4 || options.outPath != "m.sha256" || !options.allowUnhashed || options.dbPath != "c.db" {
		t.Fatalf("got %+v, %v", options, err)
	}
	for _, args := range [][]string{{}, {"a", "b"}, {"a", "--snapshot", "-1"}} {
		if _, err := parseManifestOptions(args, io.Discard); err == nil {
			t.Fatalf("%q accepted", args)
		}
	}
}

func TestManifestLineEscapesLikeCoreutils(t *testing.T) {
	t.Parallel()
	digest := strings.Repeat("a", 64)
	for path, want := range map[string]string{
		"dir/plain name.txt": digest + "  dir/plain name.txt\n",
		`back\slash`:         `\` + digest + `  back\\slash` + "\n",
		"new\nline":          `\` + digest + `  new\nline` + "\n",
		"tab\tmid\rcr":       `\` + digest + "  tab\tmid\\rcr\n",
		"Icon\r":             `\` + digest + `  Icon\r` + "\n",
	} {
		if got := catalog.ManifestLine(digest, path); got != want {
			t.Errorf("%q: got %q, want %q", path, got, want)
		}
	}
}

// seedManifestCatalog writes a complete snapshot with hashed, unhashed (hash
// error recorded) and quick-hashed files, a special file (no hash and no hash
// error), a directory and a symlink, plus a later failed scan.
func seedManifestCatalog(t *testing.T) (dbPath string, snapshotID, failedID int64) {
	t.Helper()
	ctx := context.Background()
	dbPath = filepath.Join(t.TempDir(), "catalog.db")
	c, err := catalog.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	drive, err := c.CreateDrive(ctx, catalog.NewDrive{Name: "Cold"})
	if err != nil {
		t.Fatal(err)
	}
	writer, err := c.StartSnapshot(ctx, drive.ID, "/mnt/cold", "full")
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range []catalog.Entry{
		{Path: "b", Name: "b", Kind: "directory"},
		{Path: "b/x.txt", ParentPath: "b", Name: "x.txt", Kind: "file", Size: 1, Hash: "sha256:" + sha("x")},
		{Path: "b-c.txt", Name: "b-c.txt", Kind: "file", Size: 2, Hash: "sha256:" + strings.ToUpper(sha("bc"))},
		{Path: "B.txt", Name: "B.txt", Kind: "file", Size: 1, Hash: "sha256:" + sha("B")},
		{Path: `odd\name`, Name: `odd\name`, Kind: "file", Size: 1, Hash: "sha256:" + sha("o")},
		{Path: "unhashed.bin", Name: "unhashed.bin", Kind: "file", Size: 9},
		{Path: "quick.bin", Name: "quick.bin", Kind: "file", Size: 9, Hash: "quick:deadbeef"},
		{Path: "link", Name: "link", Kind: "symlink", Hash: "sha256:" + sha("not a file")},
		{Path: "fifo", Name: "fifo", Kind: "file"},
	} {
		if err := writer.Add(entry); err != nil {
			t.Fatal(err)
		}
	}
	writer.AddError("unhashed.bin", "hash", errors.New("input/output error"))
	snapshot, err := writer.Complete()
	if err != nil {
		t.Fatal(err)
	}
	failed, err := c.StartSnapshot(ctx, drive.ID, "/mnt/cold", "full")
	if err != nil {
		t.Fatal(err)
	}
	if err := failed.Fail(errors.New("unplugged")); err != nil {
		t.Fatal(err)
	}
	return dbPath, snapshot.ID, failed.ID()
}

func TestManifestCommand(t *testing.T) {
	t.Parallel()
	dbPath, snapshotID, failedID := seedManifestCatalog(t)
	want := sha("B") + "  B.txt\n" + // BINARY order: uppercase first, "b-c" before "b/x"
		sha("bc") + "  b-c.txt\n" +
		sha("x") + "  b/x.txt\n" +
		`\` + sha("o") + `  odd\\name` + "\n"

	var stdout, stderr bytes.Buffer
	err := run([]string{"manifest", "Cold", "--db", dbPath}, &stdout, &stderr)
	if exitCode(err) != 2 || !strings.Contains(err.Error(), "2 file(s) have no full hash") {
		t.Fatalf("unhashed files: exit %d (%v)", exitCode(err), err)
	}
	if stdout.String() != want {
		t.Fatalf("manifest:\n%s\nwant:\n%s", stdout.String(), want)
	}
	if !strings.Contains(stderr.String(), `"unhashed.bin"`) || !strings.Contains(stderr.String(), `"quick.bin"`) || !strings.Contains(stderr.String(), "4 file(s)") ||
		!strings.Contains(stderr.String(), "1 special file(s)") || !strings.Contains(stderr.String(), `"fifo"`) {
		t.Fatalf("stderr summary: %s", stderr.String())
	}

	stdout.Reset()
	if err := run([]string{"manifest", "Cold", "--allow-unhashed", "--snapshot", itoa(snapshotID), "--db", dbPath}, &stdout, io.Discard); err != nil || stdout.String() != want {
		t.Fatalf("--allow-unhashed: %v\n%s", err, stdout.String())
	}

	// Unhashed files without --allow-unhashed: --out publishes nothing.
	out := filepath.Join(t.TempDir(), "cold.sha256")
	err = run([]string{"manifest", "Cold", "--out", out, "--db", dbPath}, io.Discard, io.Discard)
	if exitCode(err) != 2 {
		t.Fatalf("--out with unhashed files: exit %d (%v)", exitCode(err), err)
	}
	assertNoPartialFiles(t, filepath.Dir(out), 0)

	// --out writes a new file and never replaces one.
	if err := run([]string{"manifest", "Cold", "--allow-unhashed", "--out", out, "--db", dbPath}, io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(out); err != nil || string(data) != want {
		t.Fatalf("--out file: %q, %v", data, err)
	}
	if err := os.WriteFile(out, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	err = run([]string{"manifest", "Cold", "--allow-unhashed", "--out", out, "--db", dbPath}, io.Discard, io.Discard)
	if data, _ := os.ReadFile(out); err == nil || !strings.Contains(err.Error(), "already exists") || string(data) != "keep" {
		t.Fatalf("existing --out replaced: %v, %q", err, data)
	}
	assertNoPartialFiles(t, filepath.Dir(out), 1)

	// A failed scan is never written as a manifest.
	err = run([]string{"manifest", "Cold", "--snapshot", itoa(failedID), "--db", dbPath}, io.Discard, io.Discard)
	if exitCode(err) != 1 || !strings.Contains(err.Error(), "not complete") {
		t.Fatalf("failed snapshot: exit %d (%v)", exitCode(err), err)
	}
	if err := run([]string{"manifest", "Nope", "--db", dbPath}, io.Discard, io.Discard); exitCode(err) != 1 {
		t.Fatalf("unknown drive: %v", err)
	}
	if err := run([]string{"manifest", "Cold", "--db", filepath.Join(t.TempDir(), "typo.db")}, io.Discard, io.Discard); exitCode(err) != 1 {
		t.Fatalf("missing catalog: %v", err)
	}
}

func TestManifestWithNoHashedFilesFailsAndPublishesNothing(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "catalog.db")
	c, err := catalog.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	drive, err := c.CreateDrive(ctx, catalog.NewDrive{Name: "Quick"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = c.CreateDrive(ctx, catalog.NewDrive{Name: "Other"})
	if err != nil {
		t.Fatal(err)
	}
	writer, err := c.StartSnapshot(ctx, drive.ID, "/mnt/q", "quick")
	if err != nil {
		t.Fatal(err)
	}
	if err := writer.Add(catalog.Entry{Path: "a", Name: "a", Kind: "file", Size: 1, Hash: "quick:1"}); err != nil {
		t.Fatal(err)
	}
	snapshot, err := writer.Complete()
	if err != nil {
		t.Fatal(err)
	}
	c.Close()

	dir := t.TempDir()
	out := filepath.Join(dir, "quick.sha256")
	err = run([]string{"manifest", "Quick", "--allow-unhashed", "--out", out, "--db", dbPath}, io.Discard, io.Discard)
	if exitCode(err) != 1 || !strings.Contains(err.Error(), "no files with a full SHA-256") {
		t.Fatalf("nothing hashed: exit %d (%v)", exitCode(err), err)
	}
	assertNoPartialFiles(t, dir, 0)
	if err := run([]string{"manifest", "Other", "--db", dbPath}, io.Discard, io.Discard); err == nil || !strings.Contains(err.Error(), "no complete snapshot") {
		t.Fatalf("never scanned: %v", err)
	}
	err = run([]string{"manifest", "Other", "--snapshot", itoa(snapshot.ID), "--db", dbPath}, io.Discard, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "does not belong") {
		t.Fatalf("other drive's snapshot: %v", err)
	}
}

// When some scan errors were not stored, a file without a hash may have failed
// hashing, so it counts as unhashed, never as a special file.
func TestManifestSpecialFilesNeedEveryScanErrorStored(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "catalog.db")
	c, err := catalog.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	drive, err := c.CreateDrive(ctx, catalog.NewDrive{Name: "Noisy"})
	if err != nil {
		t.Fatal(err)
	}
	writer, err := c.StartSnapshot(ctx, drive.ID, "/mnt/n", "full")
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range []catalog.Entry{
		{Path: "a", Name: "a", Kind: "file", Size: 1, Hash: "sha256:" + sha("a")},
		{Path: "x", Name: "x", Kind: "file", Size: 1},
	} {
		if err := writer.Add(entry); err != nil {
			t.Fatal(err)
		}
	}
	for i := range catalog.MaxStoredScanErrors + 1 {
		writer.AddError("dir/"+strconv.Itoa(i), "walk", errors.New("denied"))
	}
	if _, err := writer.Complete(); err != nil {
		t.Fatal(err)
	}
	c.Close()
	var stderr bytes.Buffer
	err = run([]string{"manifest", "Noisy", "--db", dbPath}, io.Discard, &stderr)
	if exitCode(err) != 2 || strings.Contains(stderr.String(), "special") {
		t.Fatalf("exit %d (%v)\n%s", exitCode(err), err, stderr.String())
	}
}

func assertNoPartialFiles(t *testing.T, dir string, want int) {
	t.Helper()
	names, err := os.ReadDir(dir)
	if err != nil || len(names) != want {
		t.Fatalf("directory %s holds %d entries, want %d (%v)", dir, len(names), want, err)
	}
}

// A failed export never leaves a truncated file: the previous export stays.
func TestExportOutKeepsPreviousFileOnFailure(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	out := filepath.Join(dir, "export.json")
	if err := writeFileReplacing(out, func(w io.Writer) error { _, err := io.WriteString(w, "old"); return err }); err != nil {
		t.Fatal(err)
	}
	err := writeFileReplacing(out, func(w io.Writer) error {
		io.WriteString(w, `{"partial":`)
		return errors.New("database went away")
	})
	if data, _ := os.ReadFile(out); err == nil || string(data) != "old" {
		t.Fatalf("failed export: %v, file %q", err, data)
	}
	assertNoPartialFiles(t, dir, 1)
	if err := writeFileReplacing(out, func(w io.Writer) error { _, err := io.WriteString(w, "new"); return err }); err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(out); string(data) != "new" {
		t.Fatalf("export not replaced: %q", data)
	}
}
