//go:build linux || darwin

package tapeorder_test

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/CAOShurong/coldshelf/internal/catalog"
	"github.com/CAOShurong/coldshelf/internal/tapeorder"
	"golang.org/x/sys/unix"
)

// place writes LTFS position attributes on path, or skips the test when the
// filesystem rejects user extended attributes.
func place(t *testing.T, path, partition, block string) {
	t.Helper()
	prefix := "user.ltfs."
	if runtime.GOOS == "darwin" {
		prefix = "ltfs."
	}
	for name, value := range map[string]string{"partition": partition, "startblock": block} {
		if err := unix.Setxattr(path, prefix+name, []byte(value), 0); err != nil {
			if errors.Is(err, unix.ENOTSUP) || errors.Is(err, unix.EPERM) || errors.Is(err, unix.EOPNOTSUPP) {
				t.Skipf("filesystem rejects user xattrs: %v", err)
			}
			t.Fatal(err)
		}
	}
}

func tree(t *testing.T, names ...string) (string, []catalog.Entry) {
	t.Helper()
	root := t.TempDir()
	var entries []catalog.Entry
	for _, name := range names {
		path := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(name), 0o644); err != nil {
			t.Fatal(err)
		}
		entries = append(entries, catalog.Entry{Path: name})
	}
	slices.SortFunc(entries, func(a, b catalog.Entry) int { return strings.Compare(a.Path, b.Path) })
	return root, entries
}

func paths(entries []catalog.Entry) []string {
	out := make([]string, len(entries))
	for i, entry := range entries {
		out[i] = entry.Path
	}
	return out
}

func TestSortByPartitionBlockThenPathWithUnplacedFilesLast(t *testing.T) {
	t.Parallel()
	root, entries := tree(t, "a.bin", "b/c.bin", "d.bin", "e.bin", "f.bin", "g.bin", "h.bin")
	place(t, filepath.Join(root, "a.bin"), "b", "900")
	place(t, filepath.Join(root, "b/c.bin"), "b", "12")
	place(t, filepath.Join(root, "d.bin"), "a", "5000") // index partition sorts first
	place(t, filepath.Join(root, "e.bin"), "b", "100")
	place(t, filepath.Join(root, "f.bin"), "b", "100") // same block: path decides
	place(t, filepath.Join(root, "g.bin"), "b", "not a number")
	// h.bin has no attributes; a missing file has none either.
	entries = append(entries, catalog.Entry{Path: "gone.bin"}, catalog.Entry{Path: "../outside"})
	tapeorder.Sort(root, entries)
	want := []string{"d.bin", "b/c.bin", "e.bin", "f.bin", "a.bin", "../outside", "g.bin", "gone.bin", "h.bin"}
	if got := paths(entries); !slices.Equal(got, want) {
		t.Fatalf("order = %v, want %v", got, want)
	}
}

func TestPagerResumesAfterTheLastCommittedFileInTapeOrder(t *testing.T) {
	t.Parallel()
	root, entries := tree(t, "a", "b", "c", "d", "e")
	for i, name := range []string{"e", "d", "c", "b", "a"} {
		place(t, filepath.Join(root, name), "b", string(rune('1'+i)))
	}
	page := func(after string, limit int) ([]catalog.Entry, error) {
		var out []catalog.Entry
		for _, entry := range entries {
			if entry.Path > after && len(out) < limit {
				out = append(out, entry)
			}
		}
		return out, nil
	}
	drain := func(next func() ([]catalog.Entry, error)) ([]string, error) {
		var got []string
		for {
			entries, err := next()
			if err != nil || len(entries) == 0 {
				return got, err
			}
			got = append(got, paths(entries)...)
		}
	}
	all, err := drain(tapeorder.Pager(tapeorder.Tape, root, "", nil, page))
	if err != nil || !slices.Equal(all, []string{"e", "d", "c", "b", "a"}) {
		t.Fatalf("full tape order: %v, %v", all, err)
	}
	rest, err := drain(tapeorder.Pager(tapeorder.Tape, root, "c", nil, page))
	if err != nil || !slices.Equal(rest, []string{"b", "a"}) {
		t.Fatalf("resumed after c: %v, %v", rest, err)
	}
	kept, err := drain(tapeorder.Pager(tapeorder.Tape, root, "", func(p string) bool { return p != "d" }, page))
	if err != nil || !slices.Equal(kept, []string{"e", "c", "b", "a"}) {
		t.Fatalf("selection: %v, %v", kept, err)
	}
	if _, err := drain(tapeorder.Pager(tapeorder.Tape, root, "zz", nil, page)); err == nil {
		t.Fatal("a resume point outside the selection was accepted")
	}
	byPath, err := drain(tapeorder.Pager(tapeorder.Path, root, "b", nil, page))
	if err != nil || !slices.Equal(byPath, []string{"c", "d", "e"}) {
		t.Fatalf("path order: %v, %v", byPath, err)
	}
}

func TestCheck(t *testing.T) {
	t.Parallel()
	if tapeorder.Check(tapeorder.Path) != nil || tapeorder.Check(tapeorder.Tape) != nil || tapeorder.Check("random") == nil {
		t.Fatal("Check accepts path and tape and nothing else")
	}
}
