package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/CAOShurong/coldshelf/internal/catalog"
)

func TestParseProjectOptions(t *testing.T) {
	t.Parallel()
	options, err := parseProjectOptions([]string{"create", "Thesis", "--tag", "a", "--tag", "b", "--min-copies", "3", "--started", "2020-01-01", "--db", "c.db"}, io.Discard)
	if err != nil || options.input.Name != "Thesis" || strings.Join(options.input.Tags, ",") != "a,b" || options.input.MinCopies != 3 ||
		options.input.StartedOn != "2020-01-01" || options.dbPath != "c.db" {
		t.Fatalf("got %+v, %v", options, err)
	}
	options, err = parseProjectOptions([]string{"remove-root", "P", "D", "work", "--yes"}, io.Discard)
	if err != nil || !options.yes || strings.Join(options.args, "|") != "P|D|work" {
		t.Fatalf("got %+v, %v", options, err)
	}
	for _, args := range [][]string{{}, {"rename", "x"}, {"create"}, {"show", "a", "b"}, {"add-root", "P", "D"}, {"create", "x", "--min-copies", "0"}, {"show", "x", "--limit", "0"}} {
		if _, err := parseProjectOptions(args, io.Discard); err == nil {
			t.Fatalf("%q accepted", args)
		}
	}
}

func runProjectCLI(t *testing.T, args ...string) (string, error) {
	t.Helper()
	var out bytes.Buffer
	err := run(args, &out, io.Discard)
	return out.String(), err
}

func TestProjectCommandEndToEnd(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	dbPath := filepath.Join(t.TempDir(), "catalog.db")
	for name, content := range map[string]string{"work/notes.txt": "notes", "work/data.csv": "1,2", "work-old/notes.txt": "old"} {
		full := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := runProjectCLI(t, "scan", root, "--db", dbPath, "--name", "Alpha", "--hash", "full"); err != nil {
		t.Fatal(err)
	}
	if _, err := runProjectCLI(t, "project", "create", "Thesis", "--db", dbPath, "--tag", "phd"); err != nil {
		t.Fatal(err)
	}
	out, err := runProjectCLI(t, "project", "add-root", "thesis", "Alpha", "/work/", "--db", dbPath)
	if err != nil || !strings.Contains(out, "Alpha:/work to Thesis as master") || strings.Contains(out, "Warning") {
		t.Fatalf("add-root: %q, %v", out, err)
	}
	if out, err := runProjectCLI(t, "project", "add-root", "Thesis", "Alpha", "typo", "--role", "copy", "--db", dbPath); err != nil || !strings.Contains(out, "Warning") {
		t.Fatalf("add-root of a missing path must warn: %q, %v", out, err)
	}

	if _, err := runProjectCLI(t, "project", "add-root", "Thesis", "Alpha", "work/../x", "--db", dbPath); err == nil || !strings.Contains(err.Error(), "..") {
		t.Fatalf("a root with .. was accepted: %v", err)
	}
	// "typo" matches no file: a problem, whatever the copies say.
	if _, err := runProjectCLI(t, "project", "show", "Thesis", "--db", dbPath); err == nil || !strings.Contains(err.Error(), "Alpha:/typo matches no file") {
		t.Fatalf("an empty root did not fail show: %v", err)
	}

	// One drive only: every content is below the default 2 copies, exit 2.
	out, err = runProjectCLI(t, "project", "show", "Thesis", "--db", dbPath)
	var problems problemsFoundError
	if !errors.As(err, &problems) || !strings.Contains(err.Error(), "2 contents below 2 copies") || !strings.Contains(out, "2 files") {
		t.Fatalf("show: %q, %v", out, err)
	}
	out, _ = runProjectCLI(t, "project", "show", "Thesis", "--json", "--db", dbPath)
	var report catalog.ProjectReport
	if err := json.Unmarshal([]byte(out), &report); err != nil || report.Total.Files != 2 || report.Copies.UnderMin.Contents != 2 {
		t.Fatalf("show --json: %v %#v", err, report)
	}

	out, err = runProjectCLI(t, "search", "notes", "--project", "Thesis", "--db", dbPath)
	if err != nil || !strings.Contains(out, "work/notes.txt") || strings.Contains(out, "work-old") {
		t.Fatalf("search --project: %q, %v", out, err)
	}
	if _, err := runProjectCLI(t, "search", "notes", "--project", "Thesis", "--drive", "x", "--db", dbPath); err == nil {
		t.Fatal("--drive with --project accepted")
	}
	if _, err := runProjectCLI(t, "search", "notes", "--project", "Nope", "--db", dbPath); err == nil || !strings.Contains(err.Error(), "project not found") {
		t.Fatalf("unknown project: %v", err)
	}

	// Removal is a dry run without --yes.
	if out, err := runProjectCLI(t, "project", "remove-root", "Thesis", "Alpha", "typo", "--db", dbPath); err != nil || !strings.Contains(out, "Would remove") {
		t.Fatalf("remove-root dry run: %q, %v", out, err)
	}
	if out, _ := runProjectCLI(t, "project", "list", "--db", dbPath); !strings.Contains(out, "2 roots on 1 drives") {
		t.Fatalf("dry run removed the root: %q", out)
	}
	if _, err := runProjectCLI(t, "project", "remove-root", "Thesis", "Alpha", "typo", "--yes", "--db", dbPath); err != nil {
		t.Fatal(err)
	}
	if out, err := runProjectCLI(t, "project", "delete", "Thesis", "--db", dbPath); err != nil || !strings.Contains(out, "Would delete") {
		t.Fatalf("delete dry run: %q, %v", out, err)
	}
	if _, err := runProjectCLI(t, "project", "delete", "Thesis", "--yes", "--db", dbPath); err != nil {
		t.Fatal(err)
	}
	if out, _ := runProjectCLI(t, "project", "list", "--db", dbPath); !strings.Contains(out, "No projects") {
		t.Fatalf("after delete: %q", out)
	}
	// Catalog metadata only: the files are untouched.
	if data, err := os.ReadFile(filepath.Join(root, "work", "notes.txt")); err != nil || string(data) != "notes" {
		t.Fatalf("source file changed: %q, %v", data, err)
	}
}
