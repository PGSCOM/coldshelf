package main

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/CAOShurong/coldshelf/internal/catalog"
)

// scanTree writes files into a new directory and scans it as a drive.
func scanTree(t *testing.T, dbPath, name, hash string, files map[string]string) string {
	t.Helper()
	root := filepath.Join(t.TempDir(), name)
	for path, content := range files {
		target := filepath.Join(root, filepath.FromSlash(path))
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(target, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := run([]string{"scan", root, "--name", name, "--hash", hash, "--db", dbPath}, io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
	return root
}

func runCLI(t *testing.T, args ...string) (string, int) {
	t.Helper()
	var stdout bytes.Buffer
	err := run(args, &stdout, io.Discard)
	return stdout.String(), exitCode(err)
}

func TestPolicyCommand(t *testing.T) {
	t.Parallel()
	dbPath := filepath.Join(t.TempDir(), "catalog.db")
	scanTree(t, dbPath, "Solo", "full", map[string]string{"a.txt": "only here"})

	out, code := runCLI(t, "policy", "Solo", "--db", dbPath)
	if code != 0 || !strings.Contains(out, "Site:          onsite") || !strings.Contains(out, "365 days (global default)") || !strings.Contains(out, "never verified") {
		t.Fatalf("show: exit %d\n%s", code, out)
	}
	out, code = runCLI(t, "policy", "Solo", "--site", "offsite", "--media", "ssd", "--verify-every-days", "90", "--purchased", "2015-06-01", "--db", dbPath)
	if code != 0 || !strings.Contains(out, "Site:          offsite") || !strings.Contains(out, "Media:         ssd") || !strings.Contains(out, "90 days (set for this drive)") {
		t.Fatalf("set: exit %d\n%s", code, out)
	}
	out, code = runCLI(t, "policy", "--json", "Solo", "--verify-every-days", "default", "--db", dbPath)
	var schedule catalog.DriveDue
	if code != 0 || json.Unmarshal([]byte(out), &schedule) != nil || schedule.CadenceDays != catalog.AgedVerifyEveryDays ||
		schedule.CadenceSource != catalog.CadenceAged || schedule.Policy.Site != "offsite" {
		t.Fatalf("reset to default (aged drive): exit %d\n%s", code, out)
	}

	// Refused before anything is written.
	for _, args := range [][]string{
		{"--site", "moon"}, {"--verify-every-days", "0"}, {"--verify-every-days", "often"}, {"--purchased", "2015/06/01"},
		{"--yes"}, {"--retire", "--unretire"},
	} {
		if _, code := runCLI(t, append([]string{"policy", "Solo", "--db", dbPath}, args...)...); code != 1 {
			t.Errorf("%v: exit %d, want 1", args, code)
		}
	}

	// Retire is a dry run without --yes and says what loses its only copy.
	out, code = runCLI(t, "policy", "Solo", "--retire", "--db", dbPath)
	if code != 0 || !strings.Contains(out, "Dry run") || !strings.Contains(out, "1 contents") {
		t.Fatalf("retire dry run: exit %d\n%s", code, out)
	}
	out, code = runCLI(t, "policy", "Solo", "--retire", "--json", "--db", dbPath)
	var dryRun struct {
		DryRun bool `json:"dry_run"`
		Risk   struct {
			LosesLastCopy catalog.Totals `json:"loses_last_copy"`
		} `json:"risk"`
	}
	if code != 0 || json.Unmarshal([]byte(out), &dryRun) != nil || !dryRun.DryRun || dryRun.Risk.LosesLastCopy.Contents != 1 {
		t.Fatalf("retire dry run JSON: exit %d\n%s", code, out)
	}
	if out, _ = runCLI(t, "policy", "Solo", "--db", dbPath); !strings.Contains(out, "Retired:       no") {
		t.Fatalf("dry run retired the drive:\n%s", out)
	}
	out, code = runCLI(t, "policy", "Solo", "--retire", "--yes", "--db", dbPath)
	if code != 0 || !strings.Contains(out, "no longer counts as a copy") {
		t.Fatalf("retire: exit %d\n%s", code, out)
	}
	if out, code = runCLI(t, "due", "--db", dbPath); code != 0 || !strings.Contains(out, "No drive is due") {
		t.Fatalf("a retired drive is due: exit %d\n%s", code, out)
	}
	// Unretiring a drive not verified since its retirement warns: the disk may have been reused.
	var stdout, stderr bytes.Buffer
	err := run([]string{"policy", "Solo", "--unretire", "--db", dbPath}, &stdout, &stderr)
	if err != nil || !strings.Contains(stdout.String(), "Retired:       no") || !strings.Contains(stderr.String(), "has not been verified since it was retired") {
		t.Fatalf("unretire: %v\n%s\n%s", err, stdout.String(), stderr.String())
	}

	// A second drive with the same file: retiring one drops it below 2 copies.
	scanTree(t, dbPath, "Twin", "full", map[string]string{"a.txt": "only here"})
	if out, code = runCLI(t, "policy", "Twin", "--retire", "--db", dbPath); code != 0 || !strings.Contains(out, "1 contents (9 B) would drop below 2 copies, 0 contents") {
		t.Fatalf("retire dry run with a twin: exit %d\n%s", code, out)
	}

	// A mistyped catalog path is an error, never a new empty catalog.
	missing := filepath.Join(t.TempDir(), "typo.db")
	if _, code := runCLI(t, "due", "--db", missing); code != 1 {
		t.Fatalf("missing catalog: exit %d", code)
	}
	if _, err := os.Stat(missing); !os.IsNotExist(err) {
		t.Fatalf("a missing catalog was created: %v", err)
	}
}

func TestDueCommandExitCodes(t *testing.T) {
	t.Parallel()
	dbPath := filepath.Join(t.TempDir(), "catalog.db")
	root := scanTree(t, dbPath, "Cold", "full", map[string]string{"a.txt": "alpha", "b.txt": "bravo"})

	out, code := runCLI(t, "due", "--db", dbPath)
	if code != 2 || !strings.Contains(out, "Cold") || !strings.Contains(out, "never verified") {
		t.Fatalf("never verified: exit %d\n%s", code, out)
	}
	if _, code := runCLI(t, "verify", "Cold", "--path", root, "--db", dbPath); code != 0 {
		t.Fatalf("verify: exit %d", code)
	}
	if out, code = runCLI(t, "due", "--db", dbPath); code != 0 {
		t.Fatalf("just verified: exit %d\n%s", code, out)
	}
	// Due within the cadence window.
	out, code = runCLI(t, "due", "--json", "--within", "400", "--db", dbPath)
	var report struct {
		Due []catalog.DriveDue `json:"due"`
	}
	if code != 2 || json.Unmarshal([]byte(out), &report) != nil || len(report.Due) != 1 || report.Due[0].Reasons[0] != catalog.DueSoon {
		t.Fatalf("within 400 days: exit %d\n%s", code, out)
	}

	// A corrupt file (same size and mtime) makes the drive due for its problems.
	path := filepath.Join(root, "b.txt")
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
	if _, code := runCLI(t, "verify", "Cold", "--path", root, "--db", dbPath); code != 2 {
		t.Fatalf("verify corrupt: exit %d", code)
	}
	if out, code = runCLI(t, "due", "--db", dbPath); code != 2 || !strings.Contains(out, "found 1 problem file") {
		t.Fatalf("problems: exit %d\n%s", code, out)
	}
	if _, code := runCLI(t, "due", "--within", "-1", "--db", dbPath); code != 1 {
		t.Fatalf("negative window: exit %d", code)
	}
}

func TestRedundancyCommandExitCodes(t *testing.T) {
	t.Parallel()
	dbPath := filepath.Join(t.TempDir(), "catalog.db")
	if err := os.WriteFile(dbPath, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	// Nothing hashed: nothing could be compared, never exit 0.
	if out, code := runCLI(t, "redundancy", "--db", dbPath); code != 2 {
		t.Fatalf("empty catalog: exit %d\n%s", code, out)
	}
	files := map[string]string{"a.txt": "alpha", "big.bin": strings.Repeat("x", 4096)}
	scanTree(t, dbPath, "One", "full", files)
	out, code := runCLI(t, "redundancy", "--db", dbPath)
	if code != 2 || !strings.Contains(out, "Below 2 copies:    2 contents") || !strings.Contains(out, "4.10 KB  1 copies (0 verified)  One  big.bin") {
		t.Fatalf("single copies: exit %d\n%s", code, out)
	}
	scanTree(t, dbPath, "Two", "full", files)
	if out, code = runCLI(t, "redundancy", "--db", dbPath); code != 0 || !strings.Contains(out, "Below 2 copies:    0 contents") {
		t.Fatalf("two copies: exit %d\n%s", code, out)
	}
	if _, code = runCLI(t, "redundancy", "--min-copies", "3", "--db", dbPath); code != 2 {
		t.Fatalf("three copies wanted: exit %d", code)
	}
	// Files without a full SHA-256 make the answer unknown, not safe.
	scanTree(t, dbPath, "Quick", "quick", map[string]string{"q.txt": "quick"})
	if _, code = runCLI(t, "redundancy", "--db", dbPath); code != 2 {
		t.Fatalf("unknown files: exit %d", code)
	}
	out, code = runCLI(t, "redundancy", "--allow-unhashed", "--json", "--db", dbPath)
	var report catalog.RedundancyReport
	if code != 0 || json.Unmarshal([]byte(out), &report) != nil || report.Unknown.Files != 1 || report.Hashed.Contents != 2 {
		t.Fatalf("allow unhashed: exit %d\n%s", code, out)
	}
	if _, code = runCLI(t, "redundancy", "--min-copies", "0", "--db", dbPath); code != 1 {
		t.Fatalf("min-copies 0: exit %d", code)
	}
}
