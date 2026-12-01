//go:build linux

package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/CAOShurong/coldshelf/internal/device/devicetest"
)

func TestIdentityAdoptForANewEnclosure(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "catalog.db")
	mount, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	other, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for dir, name := range map[string]string{mount: "a.txt", other: "b.txt"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(name), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	cli := func(args ...string) (string, int) {
		var stdout, stderr bytes.Buffer
		err := run(append(args, "--db", dbPath), &stdout, &stderr)
		if err != nil {
			stdout.WriteString(err.Error())
		}
		return stdout.String(), exitCode(err)
	}
	oldEnclosure := devicetest.FakeHost(t, map[string]string{mount: "uuid-a,0x1", other: "uuid-b,0x9"})
	newEnclosure := devicetest.FakeHost(t, map[string]string{mount: "uuid-a,0x2", other: "uuid-b,0x9"})

	t.Setenv("COLDSHELF_DEVICE_ROOT", oldEnclosure)
	for _, args := range [][]string{{"scan", mount, "--name", "A", "--hash", "full"}, {"scan", other, "--name", "B", "--hash", "full"}} {
		if out, code := cli(args...); code != 0 {
			t.Fatalf("%v: %d %s", args, code, out)
		}
	}
	t.Setenv("COLDSHELF_DEVICE_ROOT", newEnclosure)
	if out, code := cli("verify", "A", "--path", mount); code != 1 || !strings.Contains(out, "its disk (wwn)") {
		t.Fatalf("new enclosure: %d %s", code, out)
	}
	// Usage errors: --adopt needs --path, --yes needs --adopt.
	if _, code := cli("identity", "A", "--adopt"); code != 1 {
		t.Fatal("--adopt without --path accepted")
	}
	if _, code := cli("identity", "A", "--path", mount, "--yes"); code != 1 {
		t.Fatal("--yes without --adopt accepted")
	}
	// Another drive's mount and a mount failing the content check are refused.
	if out, code := cli("identity", "A", "--path", other, "--adopt", "--yes"); code != 1 || !strings.Contains(out, "refusing to adopt") || !strings.Contains(out, `belongs to drive "B"`) {
		t.Fatalf("adopt another drive: %d %s", code, out)
	}
	t.Setenv("COLDSHELF_DEVICE_ROOT", devicetest.FakeHost(t, map[string]string{other: "uuid-new,0x2"}))
	if out, code := cli("identity", "A", "--path", other, "--adopt", "--yes"); code != 1 || !strings.Contains(out, "does not look like drive A") {
		t.Fatalf("adopt a mount with other content: %d %s", code, out)
	}
	t.Setenv("COLDSHELF_DEVICE_ROOT", newEnclosure)
	// Dry run by default: nothing recorded, still refused.
	if out, code := cli("identity", "A", "--path", mount, "--adopt"); code != 0 || !strings.Contains(out, "add  wwn            0x2") || !strings.Contains(out, "Dry run") {
		t.Fatalf("dry run: %d %s", code, out)
	}
	if _, code := cli("verify", "A", "--path", mount); code != 1 {
		t.Fatal("a dry run changed the identity")
	}
	if out, code := cli("identity", "A", "--path", mount, "--adopt", "--yes"); code != 0 || !strings.Contains(out, "Recorded 1 new value(s)") {
		t.Fatalf("adopt: %d %s", code, out)
	}
	if out, code := cli("verify", "A", "--path", mount); code != 0 {
		t.Fatalf("verify after adopt: %d %s", code, out)
	}
	// The old enclosure's WWN is kept and still accepted.
	t.Setenv("COLDSHELF_DEVICE_ROOT", oldEnclosure)
	if out, code := cli("verify", "A", "--path", mount); code != 0 {
		t.Fatalf("verify in the old enclosure: %d %s", code, out)
	}
	if out, code := cli("identity", "A", "--path", mount, "--adopt"); code != 0 || !strings.Contains(out, "Nothing to add") {
		t.Fatalf("adopt twice: %d %s", code, out)
	}
}
