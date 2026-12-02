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
	"github.com/CAOShurong/coldshelf/internal/tapeorder"
	"golang.org/x/sys/unix"
)

func ltfsPrefix() string {
	if runtime.GOOS == "darwin" {
		return "ltfs."
	}
	return "user.ltfs."
}

// tapeFixture gives every file but a.txt an LTFS position in reverse path
// order (a.txt has none and goes last) and returns the expected tape order
// of a selection that leaves b/ out.
func tapeFixture(t *testing.T) (*fixture, []string) {
	t.Helper()
	f := newFixture(t, scanner.HashFull)
	placed := slices.Clone(f.files[1:])
	slices.Reverse(placed)
	for i, name := range placed {
		for attr, value := range map[string]string{"partition": "b", "startblock": strconv.Itoa(10 * (i + 1))} {
			if err := unix.Setxattr(filepath.Join(f.root, filepath.FromSlash(name)), ltfsPrefix()+attr, []byte(value), 0); err != nil {
				if errors.Is(err, unix.ENOTSUP) || errors.Is(err, unix.EPERM) {
					t.Skipf("filesystem rejects user xattrs: %v", err)
				}
				t.Fatal(err)
			}
		}
	}
	f.seen = sourceState(t, f.root)
	var want []string
	for _, name := range append(placed, "a.txt") {
		if !slices.Contains([]string{"b/c.txt", "b/d.txt"}, name) {
			want = append(want, name)
		}
	}
	return f, want
}

// interruptedTapeRestore restores the selection in tape order and stops
// after 2 files; order collects the files read, in order.
func interruptedTapeRestore(t *testing.T, f *fixture, order *[]string) (Options, Progress) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	options := f.options()
	options.Order, options.Prefixes, options.BatchFiles = "tape", []string{"a.txt", "b-x.txt", "b.txt", "z"}, 1
	var last Progress
	options.OnProgress = func(p Progress) {
		last = p
		if p.Files > 0 && (len(*order) == 0 || (*order)[len(*order)-1] != p.Path) {
			*order = append(*order, p.Path)
		}
		if p.Files == 2 {
			cancel()
		}
	}
	_, err := Run(ctx, f.c, f.drive.ID, options)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("interrupted tape restore: %v", err)
	}
	return options, last
}

func TestRestoreInTapeOrderResumesAfterItsPosition(t *testing.T) {
	t.Parallel()
	f, want := tapeFixture(t)
	var order []string
	options, _ := interruptedTapeRestore(t, f, &order)
	run, err := f.c.ResumableRestoreRun(context.Background(), f.drive.ID)
	if err != nil || run.ReadOrder != "tape" || run.LastPath != want[1] || run.FilesRestored != 2 {
		t.Fatalf("interrupted run: %#v, %v", run, err)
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

// Regression: the last committed file loses its position before the
// resume, which moves it in the rebuilt order. The resume fails instead of
// skipping the files in between and reporting the restore complete.
func TestRestoreTapeResumeRefusesAnOrderThatMoved(t *testing.T) {
	t.Parallel()
	f, want := tapeFixture(t)
	var order []string
	interruptedTapeRestore(t, f, &order)
	for _, attr := range []string{"partition", "startblock"} {
		if err := unix.Removexattr(filepath.Join(f.root, filepath.FromSlash(want[1])), ltfsPrefix()+attr); err != nil {
			t.Fatal(err)
		}
	}
	f.seen = sourceState(t, f.root)
	resume := f.options()
	resume.Resume = true
	run, err := Run(context.Background(), f.c, f.drive.ID, resume)
	if !errors.Is(err, tapeorder.ErrOrderChanged) || run.Status != "failed" || run.FilesRestored != 2 {
		t.Fatalf("resume after the order moved: %#v, %v", run, err)
	}
}
