//go:build unix

package main

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/CAOShurong/coldshelf/internal/catalog"
	"github.com/CAOShurong/coldshelf/internal/device"
)

// useFakeSmartctl puts a smartctl first on PATH that prints a captured
// fixture of internal/smart/testdata and exits with the given status.
func useFakeSmartctl(t *testing.T, fixture string, exit int) {
	t.Helper()
	dir := t.TempDir()
	fixturePath, err := filepath.Abs(filepath.Join("..", "..", "internal", "smart", "testdata", fixture))
	if err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\ncat '" + fixturePath + "'\nexit " + strconv.Itoa(exit) + "\n"
	if err := os.WriteFile(filepath.Join(dir, "smartctl"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func TestSmartAndEventsCommands(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "catalog.db")
	root := filepath.Join(dir, "drive")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "a.txt"), []byte("abc"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := run([]string{"scan", root, "--name", "Archive 03", "--hash", "full", "--db", dbPath}, io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
	smartRun := func(fixture string, exit int, extra ...string) (string, error) {
		useFakeSmartctl(t, fixture, exit)
		var stdout bytes.Buffer
		err := run(append([]string{"smart", "Archive 03", "--device", "/dev/sdb", "--db", dbPath}, extra...), &stdout, io.Discard)
		return stdout.String(), err
	}

	out, err := smartRun("healthy.json", 0)
	if err != nil || !strings.Contains(out, "Overall:      PASSED") || !strings.Contains(out, "serial 3GHXXXXX") ||
		!strings.Contains(out, "Warnings:     none") || !strings.Contains(out, "not a guarantee") {
		t.Fatalf("healthy: %v\n%s", err, out)
	}
	out, err = smartRun("failing.json", 216, "--type", "sat")
	if exitCode(err) != 2 || !strings.Contains(out, "Overall:      FAILED") || !strings.Contains(out, "WARNING:      2048 reallocated sectors") ||
		!strings.Contains(out, "UDMA CRC errors rose from 0 to 7") {
		t.Fatalf("failing: exit %d %v\n%s", exitCode(err), err, out)
	}
	out, err = smartRun("scsi-nosmart.json", 4, "--json")
	var stored catalog.SmartReport
	if exitCode(err) != 2 || !strings.Contains(err.Error(), "no SMART data") || json.Unmarshal([]byte(out), &stored) != nil || stored.Available || stored.Passed != nil {
		t.Fatalf("bridge without SMART: exit %d %v\n%s", exitCode(err), err, out)
	}
	// A missing reading shows the last real one instead of hiding it.
	out, err = smartRun("scsi-nosmart.json", 4)
	if exitCode(err) != 2 || !strings.Contains(out, "Health:       NOT AVAILABLE") || !strings.Contains(out, "Last data:    report 2 of") ||
		!strings.Contains(out, "WARNING: SMART overall self-assessment FAILED") {
		t.Fatalf("unavailable text: exit %d\n%s", exitCode(err), out)
	}
	// Nothing read: an error, with the USB hint, and no report stored.
	for fixture, exit := range map[string]int{"unknown-bridge.json": 1, "usb-nosmart.json": 2} {
		if _, err := smartRun(fixture, exit); exitCode(err) != 1 || !strings.Contains(err.Error(), "could not read") || !strings.Contains(err.Error(), "--type sat") {
			t.Fatalf("%s: %v", fixture, err)
		}
	}

	var stdout bytes.Buffer
	if err := run([]string{"smart", "Archive 03", "--history", "--json", "--db", dbPath}, &stdout, io.Discard); err != nil {
		t.Fatal(err)
	}
	var history []catalog.SmartReport
	if err := json.Unmarshal(stdout.Bytes(), &history); err != nil || len(history) != 4 || history[0].Available || len(history[2].Warnings) != 8 {
		t.Fatalf("history: %v %s", err, stdout.String())
	}
	stdout.Reset()
	if err := run([]string{"smart", "Archive 03", "--history", "--db", dbPath}, &stdout, io.Discard); err != nil ||
		!strings.Contains(stdout.String(), "not available through this connection") || !strings.Contains(stdout.String(), "WARNING: SMART overall self-assessment FAILED") {
		t.Fatalf("history text: %v\n%s", err, stdout.String())
	}

	stdout.Reset()
	if err := run([]string{"events", "Archive 03", "--db", dbPath}, &stdout, io.Discard); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(stdout.String()), "\n")
	if len(lines) != 6 || !strings.Contains(lines[1], "smart     SMART not available") || !strings.Contains(lines[5], "scanned   Snapshot 1 complete: 1 files") {
		t.Fatalf("events:\n%s", stdout.String())
	}
	stdout.Reset()
	if err := run([]string{"events", "Archive 03", "--limit", "1", "--json", "--db", dbPath}, &stdout, io.Discard); err != nil {
		t.Fatal(err)
	}
	var events []catalog.DriveEvent
	if err := json.Unmarshal(stdout.Bytes(), &events); err != nil || len(events) != 1 || events[0].Kind != "smart" {
		t.Fatalf("events json: %v %s", err, stdout.String())
	}
}

// The disk smartctl reads must be the drive's: a disk recorded for another
// drive is refused unless forced, and --from-json stores saved output.
func TestSmartIdentityAndFromJSON(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "catalog.db")
	c, err := catalog.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	a, err := c.CreateDrive(ctx, catalog.NewDrive{Name: "A"})
	if err != nil {
		t.Fatal(err)
	}
	b, err := c.CreateDrive(ctx, catalog.NewDrive{Name: "B"})
	if err != nil {
		t.Fatal(err)
	}
	if err := c.RecordIdentities(ctx, a.ID, []device.Identity{{Kind: device.WWN, Value: "0x5000cca111111111"}}); err != nil {
		t.Fatal(err)
	}
	if err := c.RecordIdentities(ctx, b.ID, []device.Identity{{Kind: device.DiskSerial, Value: "ata-WDC_WUH721818ALE6L4_3GHXXXXX"}}); err != nil {
		t.Fatal(err)
	}
	c.Close()
	fixture, err := filepath.Abs(filepath.Join("..", "..", "internal", "smart", "testdata", "healthy.json"))
	if err != nil {
		t.Fatal(err)
	}
	smartFrom := func(drive string, extra ...string) (string, error) {
		var stdout bytes.Buffer
		err := run(append([]string{"smart", drive, "--from-json", fixture, "--db", dbPath}, extra...), &stdout, io.Discard)
		return stdout.String(), err
	}
	count := func(driveID string) int {
		c, err := catalog.Open(dbPath)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		reports, err := c.SmartReports(ctx, driveID, 100)
		if err != nil {
			t.Fatal(err)
		}
		return len(reports)
	}
	// healthy.json is B's disk (serial 3GHXXXXX).
	if _, err := smartFrom("A"); exitCode(err) != 1 || !strings.Contains(err.Error(), `"B"`) || count(a.ID) != 0 {
		t.Fatalf("other drive's disk: %v", err)
	}
	if out, err := smartFrom("B"); err != nil || !strings.Contains(out, "Identity:     matches") || count(b.ID) != 1 {
		t.Fatalf("own disk from JSON: %v\n%s", err, out)
	}
	if out, err := smartFrom("A", "--force-identity"); err != nil || !strings.Contains(out, "stored with --force-identity") || count(a.ID) != 1 {
		t.Fatalf("forced: %v\n%s", err, out)
	}
	// A disk recorded nowhere, on a drive with disk identities: stored, exit 2.
	other := filepath.Join(dir, "other.json")
	raw, err := os.ReadFile(fixture)
	if err != nil {
		t.Fatal(err)
	}
	raw = bytes.ReplaceAll(bytes.ReplaceAll(raw, []byte("3GHXXXXX"), []byte("ZZZZZZZZ")), []byte(`"id": 41234567890`), []byte(`"id": 1`))
	if err := os.WriteFile(other, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	var stdout bytes.Buffer
	err = run([]string{"smart", "B", "--from-json", other, "--db", dbPath}, &stdout, io.Discard)
	if exitCode(err) != 2 || !strings.Contains(err.Error(), "may not be this drive") || count(b.ID) != 2 {
		t.Fatalf("unknown disk: %v\n%s", err, stdout.String())
	}
	// Output of a read that failed is refused, never stored.
	bridge, err := filepath.Abs(filepath.Join("..", "..", "internal", "smart", "testdata", "unknown-bridge.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := run([]string{"smart", "B", "--from-json", bridge, "--db", dbPath}, io.Discard, io.Discard); exitCode(err) != 1 || count(b.ID) != 2 {
		t.Fatalf("failed read from JSON: %v", err)
	}
}

func TestParseSmartOptions(t *testing.T) {
	for _, args := range [][]string{
		{"Archive"}, // neither --device nor --history
		{"Archive", "--device", "/dev/sdb", "--history"},        // both
		{"Archive", "--device", "/dev/sdb", "--from-json", "-"}, // both
		{"--device", "/dev/sdb"},                                // no drive
		{"Archive", "--device", "/dev/sdb", "--type", "jmb39x,0,force"},
	} {
		if _, err := parseSmartOptions(args, io.Discard); err == nil {
			t.Fatalf("accepted %q", args)
		}
	}
	options, err := parseSmartOptions([]string{"--device", "/dev/sdb", "Archive", "--type", "sat"}, io.Discard)
	if err != nil || options.drive != "Archive" || options.device != "/dev/sdb" || options.deviceType != "sat" || options.history {
		t.Fatalf("options: %+v, %v", options, err)
	}
}
