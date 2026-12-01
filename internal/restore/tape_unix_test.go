//go:build linux || darwin

package restore

import (
	"context"
	"errors"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"testing"

	"github.com/CAOShurong/coldshelf/internal/scanner"
	"golang.org/x/sys/unix"
)

func TestRestoreInTapeOrderResumesAfterItsPosition(t *testing.T) {
	t.Parallel()
	f := newFixture(t, scanner.HashFull)
	prefix := "user.ltfs."
	if runtime.GOOS == "darwin" {
		prefix = "ltfs."
	}
	// Positions in reverse path order; a.txt has none and goes last.
	placed := slices.Clone(f.files[1:])
	slices.Reverse(placed)
	for i, name := range placed {
		for attr, value := range map[string]string{"partition": "b", "startblock": strconv.Itoa(10 * (i + 1))} {
			if err := unix.Setxattr(filepath.Join(f.root, filepath.FromSlash(name)), prefix+attr, []byte(value), 0); err != nil {
				if errors.Is(err, unix.ENOTSUP) || errors.Is(err, unix.EPERM) {
					t.Skipf("filesystem rejects user xattrs: %v", err)
				}
				t.Fatal(err)
			}
		}
	}
	f.seen = sourceState(t, f.root)
	// The selection leaves b/ out; tape order covers only what is selected.
	var want []string
	for _, name := range append(placed, "a.txt") {
		if !slices.Contains([]string{"b/c.txt", "b/d.txt"}, name) {
			want = append(want, name)
		}
	}

	var order []string
	ctx, cancel := context.WithCancel(context.Background())
	options := f.options()
	options.Order, options.Prefixes, options.BatchFiles = "tape", []string{"a.txt", "b-x.txt", "b.txt", "z"}, 1
	options.OnProgress = func(p Progress) {
		if p.Files > 0 && (len(order) == 0 || order[len(order)-1] != p.Path) {
			order = append(order, p.Path)
		}
		if p.Files == 2 {
			cancel()
		}
	}
	run, err := Run(ctx, f.c, f.drive.ID, options)
	if !errors.Is(err, context.Canceled) || run.ReadOrder != "tape" || run.LastPath != want[1] || run.FilesRestored != 2 {
		t.Fatalf("interrupted tape restore: %#v, %v", run, err)
	}
	resume := f.options()
	resume.Resume, resume.Order, resume.OnProgress = true, "path", options.OnProgress
	if _, err := Run(context.Background(), f.c, f.drive.ID, resume); !errors.Is(err, ErrRefused) {
		t.Fatalf("resume in another order: %v", err)
	}
	resume.Order = ""
	resumed, err := Run(context.Background(), f.c, f.drive.ID, resume)
	if err != nil || resumed.ID != run.ID || resumed.Status != "complete" || resumed.FilesRestored != int64(len(want)) || resumed.Problems() != 0 {
		t.Fatalf("resumed tape restore: %#v, %v", resumed, err)
	}
	if !slices.Equal(order, want) {
		t.Fatalf("read order %v, want %v", order, want)
	}
	slices.Sort(want)
	if got := f.restored(t); !reflect.DeepEqual(got, want) {
		t.Fatalf("restored %v, want %v", got, want)
	}
}
