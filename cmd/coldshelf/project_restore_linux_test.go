package main

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// restore --project restores only the project's folders on that drive, on
// another tmpfs (/dev/shm) like the restore tests.
func TestRestoreProjectRestoresItsFoldersOnly(t *testing.T) {
	t.Parallel()
	shm, err := os.MkdirTemp("/dev/shm", "coldshelf-project-restore-")
	if err != nil {
		t.Skip("no /dev/shm: ", err)
	}
	t.Cleanup(func() { os.RemoveAll(shm) })
	root := filepath.Join(t.TempDir(), "drive")
	var a, b syscall.Stat_t
	if syscall.Stat(shm, &a) != nil || syscall.Stat(filepath.Dir(root), &b) != nil || a.Dev == b.Dev {
		t.Skip("/dev/shm is on the same filesystem as the temporary directory")
	}
	dbPath := seedRestoreDrive(t, root)
	other := filepath.Join(t.TempDir(), "other")
	if err := os.MkdirAll(other, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"scan", other, "--name", "Other", "--json"},
		{"project", "create", "Docs"},
		{"project", "add-root", "Docs", "Cold 1", "docs"},
	} {
		if err := run(append(args, "--db", dbPath), io.Discard, io.Discard); err != nil {
			t.Fatal(args, err)
		}
	}
	dest := filepath.Join(shm, "out")
	if err := os.Mkdir(dest, 0o755); err != nil {
		t.Fatal(err)
	}
	err = run([]string{"restore", "--project", "docs", "--drive", "Other", "--path", other, "--dest", dest, "--db", dbPath}, io.Discard, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "no folder on drive Other") {
		t.Fatalf("drive without project folders: %v", err)
	}
	if err := run([]string{"restore", "--project", "docs", "--drive", "Cold 1", "--path", root, "--dest", dest, "--db", dbPath}, io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(filepath.Join(dest, "docs", "a.txt")); string(data) != "alpha" {
		t.Fatalf("restored %q", data)
	}
	if _, err := os.Stat(filepath.Join(dest, "top.txt")); !os.IsNotExist(err) {
		t.Fatalf("a file outside the project was restored: %v", err)
	}
}

func TestParseRestoreProjectOptions(t *testing.T) {
	t.Parallel()
	options, err := parseRestoreOptions([]string{"--project", "P", "--drive", "D", "--path", "/m", "--dest", "/d"}, io.Discard)
	if err != nil || options.project != "P" || options.drive != "D" {
		t.Fatalf("%+v %v", options, err)
	}
	for _, args := range [][]string{
		{"--project", "P", "--path", "/m", "--dest", "/d"},                      // no --drive
		{"D", "--project", "P", "--drive", "D", "--path", "/m", "--dest", "/d"}, // positional too
		{"--project", "P", "--drive", "D", "--prefix", "x", "--path", "/m", "--dest", "/d"},
		{"--drive", "D", "--path", "/m", "--dest", "/d"}, // --drive without --project
	} {
		if _, err := parseRestoreOptions(args, io.Discard); err == nil {
			t.Fatalf("%q accepted", args)
		}
	}
}
