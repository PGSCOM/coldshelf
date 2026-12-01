package main

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// End to end through the CLI, with the drive in t.TempDir and the destination
// on another tmpfs (/dev/shm), where Linux has one.
func TestRestoreCommandExitCodes(t *testing.T) {
	t.Parallel()
	shm, err := os.MkdirTemp("/dev/shm", "coldshelf-restore-test-")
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
	dest := filepath.Join(shm, "out")
	if err := os.Mkdir(dest, 0o755); err != nil {
		t.Fatal(err)
	}
	var stdout bytes.Buffer
	err = run([]string{"restore", "Cold 1", "--path", root, "--dest", dest, "--prefix", "docs", "--db", dbPath}, &stdout, io.Discard)
	if exitCode(err) != 0 || !strings.Contains(stdout.String(), "Restored:    2") {
		t.Fatalf("clean restore: exit %d (%v)\n%s", exitCode(err), err, stdout.String())
	}
	if data, _ := os.ReadFile(filepath.Join(dest, "docs", "b.txt")); string(data) != "bravo" {
		t.Fatalf("restored %q", data)
	}

	// A conflict is left untouched and exits 2, with the item in the JSON.
	if err := os.WriteFile(filepath.Join(dest, "top.txt"), []byte("mine"), 0o644); err != nil {
		t.Fatal(err)
	}
	stdout.Reset()
	err = run([]string{"restore", "--json", "Cold 1", "--path", root, "--dest", dest, "--db", dbPath}, &stdout, io.Discard)
	if exitCode(err) != 2 {
		t.Fatalf("conflict: exit %d (%v)", exitCode(err), err)
	}
	var report struct {
		Run struct {
			Status        string `json:"status"`
			FilesPresent  int64  `json:"files_present"`
			FilesConflict int64  `json:"files_conflict"`
		} `json:"run"`
		Items []struct{ Path, Outcome string } `json:"items"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &report); err != nil {
		t.Fatal(err)
	}
	if report.Run.Status != "complete" || report.Run.FilesPresent != 2 || report.Run.FilesConflict != 1 || len(report.Items) != 1 || report.Items[0].Path != "top.txt" {
		t.Fatalf("unexpected JSON: %s", stdout.String())
	}
	if data, _ := os.ReadFile(filepath.Join(dest, "top.txt")); string(data) != "mine" {
		t.Fatalf("existing file replaced: %q", data)
	}
	// Nothing to resume after a complete run.
	if err := run([]string{"restore", "Cold 1", "--path", root, "--dest", dest, "--resume", "--db", dbPath}, io.Discard, io.Discard); exitCode(err) != 1 {
		t.Fatalf("resume of a complete run: exit %d (%v)", exitCode(err), err)
	}
}
