package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/CAOShurong/coldshelf/internal/catalog"
)

func TestMigrateCheckRetire(t *testing.T) {
	t.Parallel()
	dbPath := filepath.Join(t.TempDir(), "catalog.db")
	files := map[string]string{"a.txt": "alpha", "docs/b.txt": "bravo"}
	oldRoot := scanTree(t, dbPath, "Old", "full", files)
	scanTree(t, dbPath, "Backup", "full", files) // a second copy elsewhere

	// copy is the whole-drive verified restore (see migrate_linux_test.go); a selection is refused.
	if _, code := runCLI(t, "migrate", "copy", "Old", "--path", oldRoot, "--dest", t.TempDir(), "--prefix=a.txt", "--db", dbPath); code != 1 {
		t.Fatalf("copy with --prefix: exit %d", code)
	}
	// The new drive, as a copy would leave it.
	newRoot := scanTree(t, dbPath, "New", "quick", files)

	// A quick scan of the new drive cannot prove anything.
	if out, code := runCLI(t, "migrate", "check", "Old", "New", "--db", dbPath); code != 2 || !strings.Contains(out, "Unhashed new:  2") {
		t.Fatalf("check against a quick scan: exit %d\n%s", code, out)
	}
	// retire --yes re-runs the check and refuses.
	if out, code := runCLI(t, "migrate", "retire", "Old", "--replaced-by", "New", "--yes", "--db", dbPath); code != 2 || !strings.Contains(out, "Refused") {
		t.Fatalf("retire --yes with a failing check: exit %d\n%s", code, out)
	}
	assertRetired(t, dbPath, "Old", false)

	if _, code := runCLI(t, "scan", newRoot, "--drive", "New", "--hash", "full", "--db", dbPath); code != 0 {
		t.Fatalf("full scan of New: exit %d", code)
	}
	out, code := runCLI(t, "migrate", "check", "Old", "New", "--json", "--db", dbPath)
	var result struct {
		Passed     bool  `json:"passed"`
		Verified   int64 `json:"verified"`
		RetireRisk struct {
			DropsBelowMin catalog.Totals `json:"drops_below_min_copies"`
		} `json:"retire_risk"`
	}
	if code != 0 || json.Unmarshal([]byte(out), &result) != nil || !result.Passed || result.Verified != 2 || result.RetireRisk.DropsBelowMin.Contents != 0 {
		t.Fatalf("check after a full scan: exit %d\n%s", code, out)
	}
	if _, code := runCLI(t, "migrate", "check", "Old", "Old", "--db", dbPath); code != 1 {
		t.Fatalf("same drive: exit %d", code)
	}

	// The dry run changes nothing.
	if out, code := runCLI(t, "migrate", "retire", "Old", "--replaced-by", "New", "--db", dbPath); code != 0 || !strings.Contains(out, "Dry run") {
		t.Fatalf("retire dry run: exit %d\n%s", code, out)
	}
	assertRetired(t, dbPath, "Old", false)

	if out, code := runCLI(t, "migrate", "retire", "Old", "--replaced-by", "New", "--yes", "--db", dbPath); code != 0 || !strings.Contains(out, "Retired Old, replaced by New") {
		t.Fatalf("retire: exit %d\n%s", code, out)
	}
	assertRetired(t, dbPath, "Old", true)
	if out, code := runCLI(t, "events", "Old", "--json", "--db", dbPath); code != 0 || !strings.Contains(out, `replaced_by_name`) {
		t.Fatalf("retired event: exit %d\n%s", code, out)
	}
	// The retired drive no longer counts as a copy.
	c, err := catalog.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	report, err := c.Redundancy(context.Background(), catalog.RedundancyOptions{})
	if err != nil || report.Drives != 2 {
		t.Fatalf("redundancy counts %d drives, want 2 (Backup, New): %v", report.Drives, err)
	}
	for _, item := range report.PerDrive {
		if item.Drive.Name == "Old" {
			t.Fatal("retired drive in the redundancy report")
		}
	}
	// The old drive's files are untouched.
	if data, err := os.ReadFile(filepath.Join(oldRoot, "docs", "b.txt")); err != nil || string(data) != "bravo" {
		t.Fatalf("old file changed: %q %v", data, err)
	}
}

func assertRetired(t *testing.T, dbPath, drive string, want bool) {
	t.Helper()
	out, _ := runCLI(t, "policy", drive, "--db", dbPath)
	if got := !strings.Contains(out, "Retired:       no"); got != want {
		t.Fatalf("%s retired=%v, want %v\n%s", drive, got, want, out)
	}
}

// A directory OLD's scan could not read is in no snapshot: the check must
// not pass, and retire must refuse, even though every cataloged file is on NEW.
func TestMigrateCheckFailsOnOldReadErrors(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs POSIX permissions enforced for the current user")
	}
	dbPath := filepath.Join(t.TempDir(), "catalog.db")
	oldRoot := filepath.Join(t.TempDir(), "Old")
	locked := filepath.Join(oldRoot, "locked")
	if err := os.MkdirAll(locked, 0o755); err != nil {
		t.Fatal(err)
	}
	for path, content := range map[string]string{filepath.Join(oldRoot, "a.txt"): "alpha", filepath.Join(locked, "b.txt"): "bravo"} {
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chmod(locked, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(locked, 0o755) })
	if _, code := runCLI(t, "scan", oldRoot, "--name", "Old", "--hash", "full", "--db", dbPath); code != 0 {
		t.Fatalf("scan old: exit %d", code)
	}
	scanTree(t, dbPath, "New", "full", map[string]string{"a.txt": "alpha"})
	out, code := runCLI(t, "migrate", "check", "Old", "New", "--db", dbPath)
	if code != 2 || !strings.Contains(out, "Read errors:   1") || !strings.Contains(out, `unreadable_old  "locked"`) || strings.Contains(out, "Every file") {
		t.Fatalf("check with read errors: exit %d\n%s", code, out)
	}
	if _, code := runCLI(t, "migrate", "retire", "Old", "--replaced-by", "New", "--yes", "--db", dbPath); code != 2 {
		t.Fatalf("retire with read errors: exit %d", code)
	}
	assertRetired(t, dbPath, "Old", false)
}
