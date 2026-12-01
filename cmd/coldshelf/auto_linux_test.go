//go:build linux

package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/CAOShurong/coldshelf/internal/catalog"
	"github.com/CAOShurong/coldshelf/internal/device/devicetest"
)

type autoFixture struct {
	t                    *testing.T
	dbPath, known, other string
	hookOut, hook        string
}

// newAutoFixture catalogs one drive (fs_uuid "uuid-known", full hashes) and
// fakes a host on which "known" and "other" (an uncataloged disk) are
// mounted, from /dev/sdz1 and /dev/sdz2. The hook appends each event to
// hookOut.
func newAutoFixture(t *testing.T) autoFixture {
	t.Helper()
	f := autoFixture{t: t, dbPath: filepath.Join(t.TempDir(), "catalog.db")}
	for _, dir := range []*string{&f.known, &f.other} {
		path, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		*dir = path
	}
	for name, content := range map[string]string{"a.txt": "alpha", "b.txt": "bravo"} {
		if err := os.WriteFile(filepath.Join(f.known, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(f.other, "x.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("COLDSHELF_DEVICE_ROOT", devicetest.FakeHost(t, map[string]string{f.known: "uuid-known", f.other: "uuid-other"}))
	if err := run([]string{"scan", f.known, "--name", "Cold 1", "--hash", "full", "--db", f.dbPath}, io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
	hooks := t.TempDir()
	f.hookOut = filepath.Join(hooks, "events.jsonl")
	f.hook = writeHook(t, hooks, "record", "cat >> '"+f.hookOut+"'")
	return f
}

func writeHook(t *testing.T, dir, name, body string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func (f autoFixture) auto(args ...string) (string, int) {
	var stdout, stderr bytes.Buffer
	err := run(append([]string{"auto", "--db", f.dbPath}, args...), &stdout, &stderr)
	if err != nil {
		stderr.WriteString(err.Error())
	}
	return stdout.String() + stderr.String(), exitCode(err)
}

// events returns the hook's events and clears them.
func (f autoFixture) events() []map[string]any {
	f.t.Helper()
	data, _ := os.ReadFile(f.hookOut)
	os.Remove(f.hookOut)
	var out []map[string]any
	for line := range strings.Lines(string(data)) {
		var event map[string]any
		if err := json.Unmarshal([]byte(line), &event); err != nil {
			f.t.Fatalf("hook got invalid JSON %q: %v", line, err)
		}
		out = append(out, event)
	}
	return out
}

func eventNames(events []map[string]any) string {
	var names []string
	for _, event := range events {
		names = append(names, event["event"].(string))
	}
	return strings.Join(names, ",")
}

func (f autoFixture) driveEvents() []catalog.DriveEvent {
	f.t.Helper()
	c, err := catalog.Open(f.dbPath)
	if err != nil {
		f.t.Fatal(err)
	}
	defer c.Close()
	drive, err := c.ResolveDrive(context.Background(), "Cold 1")
	if err != nil {
		f.t.Fatal(err)
	}
	events, err := c.DriveEvents(context.Background(), drive.ID, 100)
	if err != nil {
		f.t.Fatal(err)
	}
	return events
}

func TestAutoUnknownDriveWritesNothing(t *testing.T) {
	f := newAutoFixture(t)
	before, err := os.ReadFile(f.dbPath)
	if err != nil {
		t.Fatal(err)
	}
	out, code := f.auto("--mount", f.other, "--verify-due", "--smart", "--hook", f.hook)
	if code != 0 || !strings.Contains(out, "Unknown drive") {
		t.Fatalf("exit %d\n%s", code, out)
	}
	after, err := os.ReadFile(f.dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if sha256.Sum256(before) != sha256.Sum256(after) {
		t.Fatal("an unknown drive changed the catalog file")
	}
	events := f.events()
	if eventNames(events) != "unknown_drive" || events[0]["mount"] != f.other {
		t.Fatalf("hook events: %v", events)
	}
	// auto never creates a catalog either.
	missing := filepath.Join(t.TempDir(), "none.db")
	if err := run([]string{"auto", "--db", missing, "--mount", f.other}, io.Discard, io.Discard); exitCode(err) != 1 {
		t.Fatalf("missing catalog: %v", err)
	}
	if _, err := os.Stat(missing); err == nil {
		t.Fatal("auto created a catalog")
	}
}

func TestAutoKnownDriveVerifiesOnlyWhenDue(t *testing.T) {
	f := newAutoFixture(t)
	out, code := f.auto("--device", "/dev/sdz1", "--verify-due", "--hook", f.hook)
	if code != 0 || !strings.Contains(out, "Verifying Cold 1 (never_verified)") {
		t.Fatalf("due drive: exit %d\n%s", code, out)
	}
	events := f.events()
	if eventNames(events) != "connected,verify_finished" || events[1]["files_ok"] != 2.0 || events[1]["status"] != "complete" ||
		events[0]["mount"] != f.known || events[0]["drive"].(map[string]any)["name"] != "Cold 1" {
		t.Fatalf("hook events: %v", events)
	}
	kinds := ""
	for _, event := range f.driveEvents() {
		kinds += event.Kind + ","
	}
	if kinds != "verified,connected,scanned," {
		t.Fatalf("drive events (newest first): %s", kinds)
	}

	out, code = f.auto("--mount", f.known, "--verify-due", "--hook", f.hook)
	if code != 0 || !strings.Contains(out, "not due") {
		t.Fatalf("not due: exit %d\n%s", code, out)
	}
	if names := eventNames(f.events()); names != "connected" {
		t.Fatalf("not due: hook events %s", names)
	}
	if got := f.driveEvents(); got[0].Kind != catalog.EventConnected || got[1].Kind != catalog.EventVerified {
		t.Fatalf("not due drive was verified again: %+v", got[:2])
	}

	// Problems found: exit 2 and a verify_problems event, once due again.
	path := filepath.Join(f.known, "b.txt")
	info, _ := os.Stat(path)
	if err := os.WriteFile(path, []byte("BRAVO"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	if err := run([]string{"policy", "Cold 1", "--verify-every-days", "1", "--db", f.dbPath}, io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
	raw, err := sql.Open("sqlite", f.dbPath)
	if err != nil {
		t.Fatal(err)
	}
	// Age the complete run so the 1-day cadence has passed.
	if _, err := raw.Exec(`UPDATE verify_runs SET completed_at=completed_at-172800, started_at=started_at-172800, updated_at=updated_at-172800`); err != nil {
		t.Fatal(err)
	}
	raw.Close()
	out, code = f.auto("--mount", f.known, "--verify-due", "--hook", f.hook)
	if code != 2 || eventNames(f.events()) != "connected,verify_finished,verify_problems" {
		t.Fatalf("problems: exit %d\n%s", code, out)
	}
}

func TestAutoBusyDriveIsSkipped(t *testing.T) {
	f := newAutoFixture(t)
	c, err := catalog.Open(f.dbPath)
	if err != nil {
		t.Fatal(err)
	}
	drive, err := c.ResolveDrive(context.Background(), "Cold 1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.StartVerifyRun(context.Background(), drive.ID, *drive.LatestSnapshotID, f.known); err != nil {
		t.Fatal(err)
	}
	c.Close()
	out, code := f.auto("--mount", f.known, "--verify-due", "--hook", f.hook)
	if code != 0 || !strings.Contains(out, "skipped") {
		t.Fatalf("busy: exit %d\n%s", code, out)
	}
	events := f.events()
	if eventNames(events) != "connected,verify_skipped" || !strings.Contains(events[1]["reason"].(string), "already being verified") {
		t.Fatalf("hook events: %v", events)
	}
	if got := f.driveEvents(); got[0].Kind != catalog.EventNote || !strings.Contains(got[0].Summary, "skipped") {
		t.Fatalf("no skipped event: %+v", got[0])
	}
}

func TestAutoHookFailuresDoNotChangeResult(t *testing.T) {
	f := newAutoFixture(t)
	saved := hookTimeout
	hookTimeout = 300 * time.Millisecond
	t.Cleanup(func() { hookTimeout = saved })
	dir := t.TempDir()
	writeHook(t, dir, "1-fails", "exit 3")
	pidFile := filepath.Join(t.TempDir(), "child.pid")
	writeHook(t, dir, "2-hangs", "sleep 20 & echo $! > '"+pidFile+"'; wait")
	writeHook(t, dir, "3-records", "cat >> '"+f.hookOut+"'")
	writeHook(t, dir, ".hidden", "exit 9")
	if err := os.WriteFile(filepath.Join(dir, "notes.txt"), []byte("not executable"), 0o644); err != nil {
		t.Fatal(err)
	}
	started := time.Now()
	out, code := f.auto("--mount", f.known, "--hooks-dir", dir)
	if code != 0 {
		t.Fatalf("hook failures changed the result: exit %d\n%s", code, out)
	}
	if !strings.Contains(out, "1-fails (connected event): exit status 3") || !strings.Contains(out, "2-hangs (connected event): timed out") {
		t.Fatalf("hook failures not logged:\n%s", out)
	}
	if strings.Contains(out, ".hidden") || strings.Contains(out, "notes.txt") {
		t.Fatalf("ran a hidden or non-executable file:\n%s", out)
	}
	if elapsed := time.Since(started); elapsed > 10*time.Second {
		t.Fatalf("hanging hook held the run for %s", elapsed)
	}
	if names := eventNames(f.events()); names != "connected" {
		t.Fatalf("later hook did not run: %s", names)
	}
	// The timeout killed the hook's whole process group, its child included.
	pid, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat("/proc/" + strings.TrimSpace(string(pid))); err == nil {
		status, _ := os.ReadFile("/proc/" + strings.TrimSpace(string(pid)) + "/stat")
		if !strings.Contains(string(status), ") Z ") {
			t.Fatalf("the hook's child %s outlived the timeout", pid)
		}
	}
	if _, err := parseAutoOptions([]string{"--mount", "/a", "--hook", "notify"}, io.Discard); err == nil {
		t.Fatal("accepted a hook name looked up in PATH")
	}
}

func TestAutoBusyCatalogIsSkipped(t *testing.T) {
	if testing.Short() {
		t.Skip("waits for the 5 s busy timeout")
	}
	f := newAutoFixture(t)
	raw, err := sql.Open("sqlite", f.dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	conn, err := raw.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.ExecContext(context.Background(), "BEGIN IMMEDIATE"); err != nil {
		t.Fatal(err)
	}
	defer conn.ExecContext(context.Background(), "ROLLBACK")
	out, code := f.auto("--mount", f.known, "--verify-due", "--hook", f.hook)
	events := f.events()
	if code != 0 || eventNames(events) != "verify_skipped" || !strings.Contains(out, "Skipped") {
		t.Fatalf("busy catalog: exit %d %v\n%s", code, events, out)
	}
}

func TestAutoHookEnvironmentIsMinimal(t *testing.T) {
	f := newAutoFixture(t)
	envOut := filepath.Join(t.TempDir(), "env")
	hook := writeHook(t, t.TempDir(), "env", "env > '"+envOut+"'")
	t.Setenv("COLDSHELF_SECRET_TEST", "leak")
	if out, code := f.auto("--mount", f.other, "--hook", hook); code != 0 {
		t.Fatalf("exit %d\n%s", code, out)
	}
	env, err := os.ReadFile(envOut)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(env), "COLDSHELF_SECRET_TEST") || strings.Contains(string(env), "COLDSHELF_DEVICE_ROOT") ||
		!strings.Contains(string(env), "COLDSHELF_EVENT=unknown_drive") {
		t.Fatalf("hook environment:\n%s", env)
	}
}

func TestAutoSmart(t *testing.T) {
	f := newAutoFixture(t)
	useFakeSmartctl(t, "failing.json", 216)
	out, code := f.auto("--mount", f.known, "--smart", "--hook", f.hook)
	events := f.events()
	if code != 0 || eventNames(events) != "connected,smart_warning" || len(events[1]["warnings"].([]any)) == 0 {
		t.Fatalf("smart warning: exit %d %v\n%s", code, events, out)
	}
	// smartctl missing: reported, and the run goes on.
	t.Setenv("PATH", t.TempDir())
	out, code = f.auto("--mount", f.known, "--smart", "--hook", f.hook)
	events = f.events()
	if code != 0 || eventNames(events) != "connected,error" || events[1]["stage"] != "smart" || !strings.Contains(out, "SMART skipped") {
		t.Fatalf("smartctl missing: exit %d %v\n%s", code, events, out)
	}
}

func TestAutoErrorsReachHooks(t *testing.T) {
	f := newAutoFixture(t)
	out, code := f.auto("--device", "/dev/sdz9", "--hook", f.hook)
	events := f.events()
	if code != 1 || eventNames(events) != "error" || !strings.Contains(events[0]["message"].(string), "not mounted") {
		t.Fatalf("unmounted device: exit %d %v\n%s", code, events, out)
	}
}

func TestParseAutoOptions(t *testing.T) {
	for _, args := range [][]string{{}, {"--mount", "/a", "--device", "/dev/sdb1"}, {"--mount", "/a", "extra"}, {"--mount", "/a", "--smart-type", "jmb39x"}} {
		if _, err := parseAutoOptions(args, io.Discard); err == nil {
			t.Fatalf("accepted %v", args)
		}
	}
	options, err := parseAutoOptions([]string{"--device", "/dev/sdb1", "--verify-due", "--hook", "/a", "--hook", "/b", "--max-rate", "50M"}, io.Discard)
	if err != nil || !options.verifyDue || len(options.hooks) != 2 || options.maxRate != 50_000_000 {
		t.Fatalf("%+v %v", options, err)
	}
}
