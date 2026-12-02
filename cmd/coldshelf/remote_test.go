package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/CAOShurong/coldshelf/internal/catalog"
)

const sum = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

const fixture = `[
{"Path":"photos/2020/a b.jpg","Name":"a b.jpg","Size":10,"ModTime":"2020-01-02T03:04:05Z","IsDir":false,"Hashes":{"sha256":"` + sum + `","md5":"x"}},
{"Path":"photos/.hidden","Name":".hidden","Size":-1,"ModTime":"","IsDir":false},
{"Path":"ünï/é \"q\".txt","Name":"x","Size":3,"IsDir":false,"Hashes":{"md5":"y"}},
{"Path":"empty","Name":"empty","Size":0,"IsDir":true}
]`

func runRemote(t *testing.T, db string, args ...string) (string, error) {
	t.Helper()
	var out, errb bytes.Buffer
	err := scanRemoteCommand(append([]string{"--db", db}, args...), &out, &errb)
	return out.String(), err
}

func snapshotCount(t *testing.T, db string) int {
	t.Helper()
	c, err := catalog.Open(db)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	drives, _ := c.ListDrives(context.Background())
	n := 0
	for _, d := range drives {
		snaps, _ := c.ListSnapshots(context.Background(), d.ID)
		for _, sn := range snaps {
			if sn.Status == "complete" {
				n++
			}
		}
	}
	return n
}

// allEntries lists every entry of the drive's latest snapshot.
func allEntries(t *testing.T, c *catalog.Catalog, d catalog.Drive) []catalog.Entry {
	t.Helper()
	var out []catalog.Entry
	var walk func(parent string)
	walk = func(parent string) {
		es, err := c.ListEntries(context.Background(), *d.LatestSnapshotID, parent, 1000, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range es {
			out = append(out, e)
			if e.Kind == "directory" {
				walk(e.Path)
			}
		}
	}
	walk("")
	return out
}

func fakeRclone(t *testing.T, body string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("shell script fake")
	}
	dir := t.TempDir()
	log := filepath.Join(dir, "argv")
	script := "#!/bin/sh\nprintf '%s\\n' \"$*\" >> " + log + "\n" + body
	if err := os.WriteFile(filepath.Join(dir, "rclone"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return log
}

func TestScanRemoteFromJSONTrustOffOn(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "l.json")
	os.WriteFile(file, []byte(fixture), 0o644)
	for _, trust := range []bool{false, true} {
		db := filepath.Join(dir, "c.db")
		os.Remove(db)
		args := []string{"cloud", "--from-json", file}
		if trust {
			args = append(args, "--trust-remote-hashes")
		}
		if _, err := runRemote(t, db, args...); err != nil {
			t.Fatal(err)
		}
		c, _ := catalog.Open(db)
		d, _ := c.ResolveDrive(context.Background(), "cloud")
		p, _ := c.GetDrivePolicy(context.Background(), d.ID)
		var hashed, dirs, files int
		for _, e := range allEntries(t, c, d) {
			switch {
			case e.Kind == "directory":
				dirs++
			default:
				files++
			}
			if strings.HasPrefix(e.Hash, "sha256:") {
				hashed++
			}
		}
		c.Close()
		if want := map[bool]int{false: 0, true: 1}[trust]; hashed != want {
			t.Fatalf("trust=%v hashed=%d", trust, hashed)
		}
		if files != 3 || dirs != 4 { // photos, photos/2020, ünï, empty
			t.Fatalf("files=%d dirs=%d", files, dirs)
		}
		if p.Site != "remote" || p.MediaType != "cloud" {
			t.Fatalf("policy %+v", p)
		}
	}
}

func TestScanRemoteRcloneArgvOnlyLsjson(t *testing.T) {
	log := fakeRclone(t, "cat <<'EOF'\n"+fixture+"\nEOF\n")
	db := filepath.Join(t.TempDir(), "c.db")
	if _, err := runRemote(t, db, "cloud", "--rclone", "b2:bucket/x"); err != nil {
		t.Fatal(err)
	}
	argv, _ := os.ReadFile(log)
	if strings.TrimSpace(string(argv)) != "lsjson -R --hash --files-only -- b2:bucket/x" {
		t.Fatalf("argv %q", argv)
	}
}

func TestScanRemoteRefusesBadRemote(t *testing.T) {
	log := fakeRclone(t, "echo '[]'\n")
	db := filepath.Join(t.TempDir(), "c.db")
	for _, bad := range []string{"--config=/etc/passwd", "-x", "a:b\nc", ""} {
		if _, err := runRemote(t, db, "cloud", "--rclone="+bad); err == nil {
			t.Fatalf("accepted %q", bad)
		}
	}
	if _, err := os.Stat(log); err == nil {
		t.Fatal("rclone ran for a refused remote")
	}
}

func TestScanRemoteFailureLeavesNoSnapshot(t *testing.T) {
	fakeRclone(t, "echo '[{\"Path\":\"a\",\"Size\":1}'\necho boom >&2\nexit 3\n")
	db := filepath.Join(t.TempDir(), "c.db")
	_, err := runRemote(t, db, "cloud", "--rclone", "r:x")
	if err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("err %v", err)
	}
	if n := snapshotCount(t, db); n != 0 {
		t.Fatalf("%d complete snapshots", n)
	}
}

func TestScanRemoteRejectsTraversalAndGarbage(t *testing.T) {
	dir := t.TempDir()
	for i, body := range []string{`[{"Path":"../x","Size":1}]`, `{"nope":1}`, `[{"Path":"a"`} {
		file := filepath.Join(dir, "l.json")
		os.WriteFile(file, []byte(body), 0o644)
		db := filepath.Join(dir, "c"+string(rune('a'+i))+".db")
		if _, err := runRemote(t, db, "cloud", "--from-json", file); err == nil {
			t.Fatalf("accepted %s", body)
		}
		if n := snapshotCount(t, db); n != 0 {
			t.Fatalf("snapshot after %s", body)
		}
	}
}
