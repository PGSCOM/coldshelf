// Package devicetest fakes a Linux host's /proc, /sys and /dev/disk for
// tests: point COLDSHELF_DEVICE_ROOT at FakeHost's result.
package devicetest

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// FakeHost returns a root in which each mount point (an absolute, symlink-free
// path without spaces) is a filesystem with the given fs_uuid, optionally
// followed by ",<wwn>" for its disk. Mounts with the same value look
// identical.
func FakeHost(t testing.TB, uuids map[string]string) string {
	t.Helper()
	root := t.TempDir()
	mountinfo := ""
	minors := map[string]int{}
	// Sorted, so the device names (sdz1, sdz2, ...) are deterministic.
	for _, mount := range slices.Sorted(maps.Keys(uuids)) {
		uuid := uuids[mount]
		minor, known := minors[uuid]
		if !known {
			minor = len(minors) + 1
			minors[uuid] = minor
		}
		name := fmt.Sprintf("sdz%d", minor)
		uuid, wwn, _ := strings.Cut(uuid, ",")
		mountinfo += fmt.Sprintf("%d 1 8:%d / %s rw - ext4 /dev/%s rw\n", 100+len(mountinfo), minor, mount, name)
		if known {
			continue
		}
		links := map[string]string{
			fmt.Sprintf("sys/dev/block/8:%d", minor): "../../devices/virtual/block/" + name,
			"dev/disk/by-uuid/" + uuid:               "../../" + name,
		}
		if wwn != "" {
			links["dev/disk/by-id/wwn-"+wwn] = "../../" + name
		}
		for path, target := range links {
			full := filepath.Join(root, path)
			if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(target, full); err != nil {
				t.Fatal(err)
			}
		}
	}
	path := filepath.Join(root, "proc", "self", "mountinfo")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(mountinfo), 0o644); err != nil {
		t.Fatal(err)
	}
	return root
}
