//go:build linux

package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/CAOShurong/coldshelf/internal/device/devicetest"
)

func TestIdentityCommandsEndToEnd(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "catalog.db")
	mounts := map[string]string{}
	for _, name := range []string{"a", "b", "clone"} {
		dir, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name+".txt"), []byte(name), 0o644); err != nil {
			t.Fatal(err)
		}
		mounts[name] = dir
	}
	t.Setenv("COLDSHELF_DEVICE_ROOT", devicetest.FakeHost(t, map[string]string{
		mounts["a"]: "uuid-a", mounts["b"]: "uuid-b", mounts["clone"]: "uuid-a",
	}))
	cli := func(args ...string) (string, string, int) {
		var stdout, stderr bytes.Buffer
		err := run(append(args, "--db", dbPath), &stdout, &stderr)
		if err != nil {
			stderr.WriteString(err.Error())
		}
		return stdout.String(), stderr.String(), exitCode(err)
	}
	identity := func(args ...string) (report struct {
		Stored []struct {
			Kind, Value string
			SharedWith  []struct{ Name string } `json:"shared_with"`
		} `json:"stored"`
		Conflicts int                      `json:"conflicts"`
		Check     struct{ Verdict string } `json:"check"`
	}, code int) {
		t.Helper()
		out, errOut, code := cli(append([]string{"identity", "--json"}, args...)...)
		if err := json.Unmarshal([]byte(out), &report); err != nil {
			t.Fatalf("identity %v: %v\n%s%s", args, err, out, errOut)
		}
		return report, code
	}

	if _, errOut, code := cli("scan", mounts["a"], "--name", "A", "--hash", "full"); code != 0 {
		t.Fatalf("scan A: %d %s", code, errOut)
	}
	if report, _ := identity("A"); len(report.Stored) != 1 || report.Stored[0].Kind != "fs_uuid" || report.Stored[0].Value != "uuid-a" {
		t.Fatalf("identity after scan: %#v", report)
	}
	// Rescanning A from another filesystem is refused.
	if _, errOut, code := cli("scan", mounts["b"], "--drive", "A"); code != 1 || !strings.Contains(errOut, `is not drive "A"`) {
		t.Fatalf("rescan from wrong mount: %d %s", code, errOut)
	}
	if _, errOut, code := cli("scan", mounts["b"], "--name", "B", "--hash", "full"); code != 0 {
		t.Fatalf("scan B: %d %s", code, errOut)
	}
	if report, code := identity("A", "--path", mounts["b"]); code != 2 || report.Check.Verdict != "other_drive" {
		t.Fatalf("identity A at B: %d %#v", code, report)
	}
	if _, errOut, code := cli("verify", "A", "--path", mounts["b"]); code != 1 || !strings.Contains(errOut, `belongs to drive "B"`) {
		t.Fatalf("verify A at B: %d %s", code, errOut)
	}
	if _, errOut, code := cli("verify", "A", "--path", mounts["a"]); code != 0 {
		t.Fatalf("verify A: %d %s", code, errOut)
	}
	// A clone of A is refused as a new drive unless forced, then conflicts.
	if _, errOut, code := cli("scan", mounts["clone"], "--name", "Clone"); code != 1 || !strings.Contains(errOut, `already cataloged as drive "A"`) {
		t.Fatalf("clone scan: %d %s", code, errOut)
	}
	if _, errOut, code := cli("scan", mounts["clone"], "--name", "Clone", "--force-identity"); code != 0 || !strings.Contains(errOut, "--force-identity") {
		t.Fatalf("forced clone scan: %d %s", code, errOut)
	}
	report, _ := identity("A")
	if report.Conflicts != 1 || len(report.Stored[0].SharedWith) != 1 || report.Stored[0].SharedWith[0].Name != "Clone" {
		t.Fatalf("clone conflict: %#v", report)
	}
	if report, code := identity("A", "--path", mounts["clone"]); code != 0 || report.Check.Verdict != "unknown" {
		t.Fatalf("a shared UUID decided: %d %#v", code, report)
	}
	if out, _, _ := cli("identity", "A", "--path", mounts["a"]); !strings.Contains(out, "CONFLICT: also recorded on \"Clone\"") || !strings.Contains(out, "Verdict: unknown") {
		t.Fatalf("text report:\n%s", out)
	}
	if _, _, code := cli("identity"); code != 1 {
		t.Fatal("identity without a drive did not fail")
	}
}
