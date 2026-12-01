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
	out, err = smartRun("usb-nosmart.json", 4, "--json")
	var stored catalog.SmartReport
	if exitCode(err) != 2 || !strings.Contains(err.Error(), "no SMART data") || json.Unmarshal([]byte(out), &stored) != nil || stored.Available || stored.Passed != nil {
		t.Fatalf("bridge without SMART: exit %d %v\n%s", exitCode(err), err, out)
	}
	// Nothing read: an error, with the USB hint, and no report stored.
	if _, err := smartRun("unknown-bridge.json", 1); exitCode(err) != 1 || !strings.Contains(err.Error(), "Unknown USB bridge") || !strings.Contains(err.Error(), "--type sat") {
		t.Fatalf("unknown bridge: %v", err)
	}

	var stdout bytes.Buffer
	if err := run([]string{"smart", "Archive 03", "--history", "--json", "--db", dbPath}, &stdout, io.Discard); err != nil {
		t.Fatal(err)
	}
	var history []catalog.SmartReport
	if err := json.Unmarshal(stdout.Bytes(), &history); err != nil || len(history) != 3 || history[0].Available || len(history[1].Warnings) != 5 {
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
	if len(lines) != 5 || !strings.Contains(lines[1], "smart     SMART not available") || !strings.Contains(lines[4], "scanned   Snapshot 1 complete: 1 files") {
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

func TestParseSmartOptions(t *testing.T) {
	for _, args := range [][]string{
		{"Archive"}, // neither --device nor --history
		{"Archive", "--device", "/dev/sdb", "--history"}, // both
		{"--device", "/dev/sdb"},                         // no drive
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
