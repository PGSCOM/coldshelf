package main

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestParseRestoreOptions(t *testing.T) {
	t.Parallel()
	options, err := parseRestoreOptions([]string{"Cold", "--path", "/mnt/c", "--dest", "/srv/out", "--prefix", "a", "--prefix=b c",
		"--files-from", "list.txt", "--resume", "--allow-unhashed", "--force-identity", "--max-rate", "50M", "--json", "--db", "c.db"}, io.Discard)
	if err != nil || options.drive != "Cold" || options.mount != "/mnt/c" || options.dest != "/srv/out" ||
		!reflect.DeepEqual(options.prefixes, []string{"a", "b c"}) || options.filesFrom != "list.txt" || !options.resume ||
		!options.allowUnhashed || !options.forceIdentity || options.maxRate != 50_000_000 || !options.json || options.dbPath != "c.db" {
		t.Fatalf("got %+v, %v", options, err)
	}
	for _, args := range [][]string{{}, {"Cold", "--path", "/m"}, {"Cold", "--dest", "/d"}, {"a", "b", "--path", "/m", "--dest", "/d"}} {
		if _, err := parseRestoreOptions(args, io.Discard); err == nil {
			t.Fatalf("%q accepted", args)
		}
	}
}

func TestReadFilesFrom(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "list.txt")
	if err := os.WriteFile(path, []byte("docs/a.txt\r\n\n  leading space\ntop.txt"), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := readFilesFrom(path)
	if err != nil || !reflect.DeepEqual(got, []string{"docs/a.txt", "  leading space", "top.txt"}) {
		t.Fatalf("got %q, %v", got, err)
	}
	empty := filepath.Join(t.TempDir(), "empty.txt")
	if err := os.WriteFile(empty, []byte("\n\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := readFilesFrom(empty); err == nil {
		t.Fatal("an empty list was accepted")
	}
}

func seedRestoreDrive(t *testing.T, root string) string {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "catalog.db")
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
	return dbPath
}

func TestRestoreCommandRefusesTheSameFilesystem(t *testing.T) {
	t.Parallel()
	root := filepath.Join(t.TempDir(), "drive")
	dbPath := seedRestoreDrive(t, root)
	dest := t.TempDir()
	err := run([]string{"restore", "Cold 1", "--path", root, "--dest", dest, "--db", dbPath}, io.Discard, io.Discard)
	if exitCode(err) != 1 || !strings.Contains(err.Error(), "same filesystem") {
		t.Fatalf("exit %d: %v", exitCode(err), err)
	}
	if entries, _ := os.ReadDir(dest); len(entries) != 0 {
		t.Fatal("a refused restore wrote to its destination")
	}
	missing := filepath.Join(dest, "not-mounted")
	err = run([]string{"restore", "Cold 1", "--path", root, "--dest", missing, "--db", dbPath}, io.Discard, io.Discard)
	if _, statErr := os.Lstat(missing); exitCode(err) != 1 || !errors.Is(statErr, fs.ErrNotExist) {
		t.Fatalf("missing destination: exit %d (%v), created: %v", exitCode(err), err, statErr)
	}
}
