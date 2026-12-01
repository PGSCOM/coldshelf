package main

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// migrate copy restores the whole drive onto another filesystem (/dev/shm);
// running it again copies nothing and replaces nothing.
func TestMigrateCopy(t *testing.T) {
	t.Parallel()
	shm, err := os.MkdirTemp("/dev/shm", "coldshelf-migrate-test-")
	if err != nil {
		t.Skip("no /dev/shm: ", err)
	}
	t.Cleanup(func() { os.RemoveAll(shm) })
	dbPath := filepath.Join(t.TempDir(), "catalog.db")
	oldRoot := scanTree(t, dbPath, "Old", "full", map[string]string{"a.txt": "alpha", "docs/b.txt": "bravo"})
	var a, b syscall.Stat_t
	if syscall.Stat(shm, &a) != nil || syscall.Stat(oldRoot, &b) != nil || a.Dev == b.Dev {
		t.Skip("/dev/shm is on the same filesystem as the temporary directory")
	}
	if out, code := runCLI(t, "migrate", "copy", "Old", "--path", oldRoot, "--dest", shm, "--db", dbPath); code != 0 || !strings.Contains(out, "Restored:    2") {
		t.Fatalf("copy: exit %d\n%s", code, out)
	}
	if out, code := runCLI(t, "migrate", "copy", "Old", "--path", oldRoot, "--dest", shm, "--db", dbPath); code != 0 || !strings.Contains(out, "Present:     2") {
		t.Fatalf("second copy: exit %d\n%s", code, out)
	}
	if _, code := runCLI(t, "scan", shm, "--name", "New", "--hash", "full", "--db", dbPath); code != 0 {
		t.Fatalf("scan new: exit %d", code)
	}
	if out, code := runCLI(t, "migrate", "check", "Old", "New", "--db", dbPath); code != 0 || !strings.Contains(out, "Verified:      2") {
		t.Fatalf("check: exit %d\n%s", code, out)
	}
}
