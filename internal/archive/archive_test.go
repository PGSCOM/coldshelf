package archive_test

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/CAOShurong/coldshelf/internal/archive"
)

var names = []string{"docs/a.txt", "../../etc/evil.txt", "/abs/path.txt", "b.txt"}

func write(t *testing.T, name string, data []byte) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func zipBytes(t *testing.T) []byte {
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	zw.Create("docs/") // a directory entry is not a member
	for _, n := range names {
		w, _ := zw.Create(n)
		w.Write([]byte("data"))
	}
	zw.Close()
	return buf.Bytes()
}

func tarBytes(t *testing.T) []byte {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	tw.WriteHeader(&tar.Header{Name: "dir/", Typeflag: tar.TypeDir, Mode: 0o755})
	tw.WriteHeader(&tar.Header{Name: "link", Typeflag: tar.TypeSymlink, Linkname: "/etc/passwd"})
	for _, n := range names {
		tw.WriteHeader(&tar.Header{Name: n, Size: 4, Mode: 0o644, Typeflag: tar.TypeReg})
		tw.Write([]byte("data"))
	}
	tw.Close()
	return buf.Bytes()
}

func paths(m []archive.Member) []string {
	out := []string{}
	for _, x := range m {
		out = append(out, x.Path)
	}
	return out
}

func TestListZipTarTgzKeepsNamesVerbatim(t *testing.T) {
	t.Parallel()
	var gz bytes.Buffer
	zw := gzip.NewWriter(&gz)
	zw.Write(tarBytes(t))
	zw.Close()
	for name, data := range map[string][]byte{"x.zip": zipBytes(t), "x.tar": tarBytes(t), "x.tgz": gz.Bytes()} {
		got, err := archive.List(context.Background(), write(t, name, data), archive.Kind(name), archive.Limits{})
		if err != nil || !slices.Equal(paths(got), names) {
			t.Fatalf("%s: %v, %v", name, paths(got), err)
		}
		if got[0].Size != 4 {
			t.Fatalf("%s: size %d", name, got[0].Size)
		}
	}
	if archive.Kind("a.TAR.GZ") != "tgz" || archive.Kind("a.7z") != "" || archive.Kind("a.txt") != "" {
		t.Fatal("Kind misclassifies")
	}
}

func TestListRejectsCorruptAndOverLimitArchives(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for name, data := range map[string][]byte{
		"bad.zip": []byte("not a zip"),
		"bad.tar": bytes.Repeat([]byte("garbage!"), 200),
		"bad.tgz": []byte("not gzip"),
		"cut.zip": zipBytes(t)[:30],
	} {
		if got, err := archive.List(ctx, write(t, name, data), archive.Kind(name), archive.Limits{}); err == nil || got != nil {
			t.Fatalf("%s listed: %v, %v", name, got, err)
		}
	}
	for name, data := range map[string][]byte{"x.zip": zipBytes(t), "x.tar": tarBytes(t)} {
		if _, err := archive.List(ctx, write(t, name, data), archive.Kind(name), archive.Limits{MaxMembers: 2}); err == nil || !strings.Contains(err.Error(), "more than 2 members") {
			t.Fatalf("%s over the member limit: %v", name, err)
		}
	}
	var gz bytes.Buffer
	zw := gzip.NewWriter(&gz)
	zw.Write(tarBytes(t))
	zw.Close()
	if _, err := archive.List(ctx, write(t, "x.tgz", gz.Bytes()), "tgz", archive.Limits{MaxBytes: 600}); err == nil {
		t.Fatal("tgz over the byte limit was listed")
	}
}
