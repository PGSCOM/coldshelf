//go:build unix

package smart

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// fakeSmartctl puts a smartctl first on PATH that records its arguments,
// prints a captured fixture and exits with the given status. It never
// touches a real device.
func fakeSmartctl(t *testing.T, fixture string, exit int) (argsFile string) {
	t.Helper()
	dir := t.TempDir()
	fixturePath, err := filepath.Abs(filepath.Join("testdata", fixture))
	if err != nil {
		t.Fatal(err)
	}
	argsFile = filepath.Join(dir, "args")
	script := "#!/bin/sh\nprintf '%s\\n' \"$*\" > '" + argsFile + "'\ncat '" + fixturePath + "'\nexit " + strconv.Itoa(exit) + "\n"
	if err := os.WriteFile(filepath.Join(dir, "smartctl"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return argsFile
}

func TestReadParsesOutputWhenOnlyDiskProblemBitsAreSet(t *testing.T) {
	argsFile := fakeSmartctl(t, "failing.json", 216) // bits 3, 4, 6, 7: disk problems, JSON is valid
	raw, err := Read(context.Background(), "/dev/sdb", "sat")
	if err != nil {
		t.Fatal(err)
	}
	if report, err := Parse(raw); err != nil || report.Passed == nil || *report.Passed {
		t.Fatalf("failing disk: %+v, %v", report, err)
	}
	if args, _ := os.ReadFile(argsFile); strings.TrimSpace(string(args)) != "--json -a -d sat /dev/sdb" {
		t.Fatalf("smartctl args = %q", args)
	}

	argsFile = fakeSmartctl(t, "scsi-nosmart.json", 4) // bit 2: a SMART command failed
	if _, err := Read(context.Background(), "/dev/sdc", "auto"); err != nil {
		t.Fatalf("bridge without SMART: %v", err)
	}
	if args, _ := os.ReadFile(argsFile); strings.TrimSpace(string(args)) != "--json -a /dev/sdc" {
		t.Fatalf("auto must not pass -d: %q", args)
	}
}

func TestReadRefusesWhenNothingWasRead(t *testing.T) {
	fakeSmartctl(t, "unknown-bridge.json", 1)
	_, err := Read(context.Background(), "/dev/sdc", "")
	if err == nil || !strings.Contains(err.Error(), "Unknown USB bridge") || !strings.Contains(err.Error(), "exit status 1") {
		t.Fatalf("unknown bridge: %v", err)
	}
	fakeSmartctl(t, "usb-nosmart.json", 2) // IDENTIFY failed behind a bridge: bit 1
	if _, err := Read(context.Background(), "/dev/sdc", "sat"); err == nil || !strings.Contains(err.Error(), "Read Device Identity failed") {
		t.Fatalf("identify failure accepted: %v", err)
	}
}

func TestReadValidatesArgumentsAndMissingSmartctl(t *testing.T) {
	argsFile := fakeSmartctl(t, "healthy.json", 0)
	for _, call := range [][2]string{{"-a", ""}, {"", ""}, {"/dev/sdb", "-T permissive"}, {"/dev/sdb", "SAT"},
		{"/dev/sdb", "jmb39x,0,force"}, {"/dev/sdb", "jms56x,1,s34,force"}, {"/dev/sdb", "intelliprop,1+sat"}, {"/dev/sdb", "usbjmicron,x"}} {
		if _, err := Read(context.Background(), call[0], call[1]); err == nil {
			t.Fatalf("accepted device %q type %q", call[0], call[1])
		}
	}
	if _, err := os.Stat(argsFile); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("smartctl ran for invalid arguments")
	}
	t.Setenv("PATH", t.TempDir())
	if _, err := Read(context.Background(), "/dev/sdb", ""); !errors.Is(err, ErrNotInstalled) {
		t.Fatalf("missing smartctl: %v", err)
	}
}
