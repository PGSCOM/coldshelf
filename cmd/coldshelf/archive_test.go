package main

import (
	"archive/zip"
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/CAOShurong/coldshelf/internal/catalog"
)

func TestScanIndexArchivesSurvivesCorruptArchive(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "catalog.db")
	root := filepath.Join(t.TempDir(), "drive")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w, _ := zw.Create("../escape/notes.txt")
	w.Write([]byte("x"))
	zw.Close()
	files := map[string][]byte{"good.zip": buf.Bytes(), "broken.zip": []byte("PK nope"), "plain.txt": []byte("hi")}
	for name, data := range files {
		if err := os.WriteFile(filepath.Join(root, name), data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := run([]string{"scan", root, "--name", "Box", "--index-archives", "--db", dbPath}, io.Discard, io.Discard); err != nil {
		t.Fatalf("scan must complete despite a corrupt archive: %v", err)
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
	errs, err := c.SnapshotErrors(ctx, *drive.LatestSnapshotID, 10)
	if err != nil || len(errs.Errors) != 1 || errs.Errors[0].Op != "archive" || errs.Errors[0].Path != "broken.zip" {
		t.Fatalf("scan errors = %#v, %v", errs, err)
	}
	var out bytes.Buffer
	if err := run([]string{"archive", "Box", "good.zip", "--db", dbPath}, &out, io.Discard); err != nil || !strings.Contains(out.String(), "../escape/notes.txt") {
		t.Fatalf("archive listing: %q, %v", out.String(), err)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(root), "escape")); err == nil {
		t.Fatal("a member name was used as a path")
	}
	out.Reset()
	if err := run([]string{"search", "notes", "--archives", "--db", dbPath}, &out, io.Discard); err != nil || !strings.Contains(out.String(), "member\tgood.zip\t../escape/notes.txt") {
		t.Fatalf("search --archives: %q, %v", out.String(), err)
	}
	out.Reset()
	if err := run([]string{"search", "notes", "--db", dbPath}, &out, io.Discard); err != nil || strings.Contains(out.String(), "member") {
		t.Fatalf("plain search must not list members: %q, %v", out.String(), err)
	}
}
