//go:build linux || darwin

package tapeorder_test

import (
	"context"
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
	if err := tapeorder.Sort(root, entries); err != nil {
		t.Fatal(err)
	}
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
	drain := func(p *tapeorder.Pager) ([]string, error) {
		var got []string
		for {
			entries, err := p.Next(context.Background())
			if err != nil || len(entries) == 0 {
				return got, err
			}
			got = append(got, paths(entries)...)
		}
	}
	pager := func(order, last string, done int64, keep func(string) bool) *tapeorder.Pager {
		return tapeorder.NewPager(order, root, last, done, keep, nil, page)
	}
	all, err := drain(pager(tapeorder.Tape, "", 0, nil))
	if err != nil || !slices.Equal(all, []string{"e", "d", "c", "b", "a"}) {
		t.Fatalf("full tape order: %v, %v", all, err)
	}
	rest, err := drain(pager(tapeorder.Tape, "c", 3, nil))
	if err != nil || !slices.Equal(rest, []string{"b", "a"}) {
		t.Fatalf("resumed after c: %v, %v", rest, err)
	}
	kept, err := drain(pager(tapeorder.Tape, "", 0, func(p string) bool { return p != "d" }))
	if err != nil || !slices.Equal(kept, []string{"e", "c", "b", "a"}) {
		t.Fatalf("selection: %v, %v", kept, err)
	}
	// The resume point must sit exactly after the committed file count:
	// anything else means the order moved and files would be skipped.
	for _, bad := range []struct {
		last string
		done int64
	}{{"zz", 3}, {"c", 2}, {"c", 4}, {"", 1}} {
		if _, err := drain(pager(tapeorder.Tape, bad.last, bad.done, nil)); !errors.Is(err, tapeorder.ErrOrderChanged) {
			t.Fatalf("resume after %q with %d done: %v", bad.last, bad.done, err)
		}
	}
	byPath, err := drain(pager(tapeorder.Path, "b", 99, nil))
	if err != nil || !slices.Equal(byPath, []string{"c", "d", "e"}) {
		t.Fatalf("path order: %v, %v", byPath, err)
	}
	// The load honours cancellation and a failing heartbeat.
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := tapeorder.NewPager(tapeorder.Tape, root, "", 0, nil, nil, page).Next(cancelled); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled load: %v", err)
	}
	lost := errors.New("run taken over")
	if _, err := tapeorder.NewPager(tapeorder.Tape, root, "", 0, nil, func() error { return lost }, page).Next(context.Background()); !errors.Is(err, lost) {
		t.Fatalf("heartbeat failure: %v", err)
	}
}

// A read error other than "no attribute" fails the sort instead of moving
// the file to the unplaced tail.
func TestSortFailsOnAnAttributeReadError(t *testing.T) {
	t.Parallel()
	root, entries := tree(t, "a", "b")
	place(t, filepath.Join(root, "a"), "b", "1")
	place(t, filepath.Join(root, "b"), "b", strings.Repeat("9", 200)) // too long: ERANGE
	if err := tapeorder.Sort(root, entries); err == nil {
		t.Fatal("an unreadable attribute was treated as no position")
	}
}

func TestCheck(t *testing.T) {
	t.Parallel()
	if tapeorder.Check(tapeorder.Path) != nil || tapeorder.Check(tapeorder.Tape) != nil || tapeorder.Check("random") == nil {
		t.Fatal("Check accepts path and tape and nothing else")
	}
}
