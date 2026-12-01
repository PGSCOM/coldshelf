//go:build linux || darwin

package verify_test

import (
	"context"
	"errors"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/CAOShurong/coldshelf/internal/catalog"
	"github.com/CAOShurong/coldshelf/internal/tapeorder"
	"github.com/CAOShurong/coldshelf/internal/verify"
	"golang.org/x/sys/unix"
)

// placeOnTape gives every fixture file but the last an LTFS position in
// reverse path order, so tape order differs from path order.
func placeOnTape(t *testing.T, f *fixture) {
	t.Helper()
	prefix := "user.ltfs."
	if runtime.GOOS == "darwin" {
		prefix = "ltfs."
	}
	placed := slices.Clone(f.files[:len(f.files)-1])
	slices.Reverse(placed)
	for i, name := range placed {
		for attr, value := range map[string]string{"partition": "b", "startblock": strconv.Itoa(100 + i)} {
			if err := unix.Setxattr(f.path(name), prefix+attr, []byte(value), 0); err != nil {
				if errors.Is(err, unix.ENOTSUP) || errors.Is(err, unix.EPERM) {
					t.Skipf("filesystem rejects user xattrs: %v", err)
				}
				t.Fatal(err)
			}
		}
	}
}

func TestTapeOrderVerifyReadsByPositionAndResumesLikeACleanRun(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFixture(t)
	placeOnTape(t, f)
	seedProblems(t, f)
	// z/1.bin was deleted: with no position it goes last, in path order.
	want := []string{"z/3.bin", "z/2.bin", "b/d.txt", "b/c.txt", "b.txt", "b-x.txt", "a.txt", "z/1.bin", "z/deep/4.bin"}
	var order []string
	record := func(p verify.Progress) {
		if p.Files > 0 && (len(order) == 0 || order[len(order)-1] != p.Path) {
			order = append(order, p.Path)
		}
	}
	clean, err := f.verify(t, verify.Options{Order: "tape", OnProgress: record})
	if err != nil || clean.ReadOrder != "tape" || !slices.Equal(order, want) {
		t.Fatalf("clean tape run: %v, %#v\nread %v\nwant %v", err, clean, order, want)
	}

	order = nil
	runUntil := func(resume bool, stopAfter int64) (catalog.VerifyRun, error) {
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		options := verify.Options{Mount: f.root, Resume: resume, BatchFiles: 2, BatchEvery: time.Hour,
			OnProgress: func(p verify.Progress) {
				record(p)
				if p.Files == stopAfter {
					cancel()
				}
			}}
		if !resume {
			options.Order = "tape"
		}
		return verify.Run(ctx, f.c, f.drive.ID, options)
	}
	first, err := runUntil(false, 3)
	if !errors.Is(err, context.Canceled) || first.Status != "interrupted" || first.LastPath != want[2] {
		t.Fatalf("first interruption: %v, %#v", err, first)
	}
	// A resume reads in the run's own order; asking for another is refused.
	if _, err := f.verify(t, verify.Options{Resume: true, Order: "path"}); !errors.Is(err, verify.ErrRefused) {
		t.Fatalf("resume in another order: %v", err)
	}
	second, err := runUntil(true, 3)
	if !errors.Is(err, context.Canceled) || second.ID != first.ID || second.LastPath != want[5] {
		t.Fatalf("second interruption: %v, %#v", err, second)
	}
	final, err := runUntil(true, -1)
	if err != nil || final.ID != first.ID || final.Status != "complete" {
		t.Fatalf("final resume: %v, %#v", err, final)
	}
	if !slices.Equal(order, want) {
		t.Fatalf("resumed runs read\n%v\nwant\n%v", order, want)
	}
	if final.VerifyCounts != clean.VerifyCounts || final.LastPath != clean.LastPath {
		t.Fatalf("resumed totals differ:\nresumed %#v\nclean   %#v", final.VerifyCounts, clean.VerifyCounts)
	}
	if got, cleanResults := f.results(t, final.ID), f.results(t, clean.ID); len(cleanResults) != 3 || !reflect.DeepEqual(got, cleanResults) {
		t.Fatalf("resumed results differ:\nresumed %#v\nclean   %#v", got, cleanResults)
	}
	if _, err := f.verify(t, verify.Options{Order: "sideways"}); !errors.Is(err, verify.ErrRefused) {
		t.Fatalf("unknown order: %v", err)
	}
}

// Regression: the last committed file loses its LTFS position between the
// interruption and the resume (a remount, a mount without the attributes).
// The rebuilt order moves it to the tail; continuing after it there would
// skip every file in between and report the run complete.
func TestTapeResumeRefusesAnOrderThatMoved(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	placeOnTape(t, f)
	seedProblems(t, f)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	first, err := verify.Run(ctx, f.c, f.drive.ID, verify.Options{Mount: f.root, Order: "tape", BatchFiles: 1,
		OnProgress: func(p verify.Progress) {
			if p.Files == 3 {
				cancel()
			}
		}})
	if !errors.Is(err, context.Canceled) || first.LastPath != "b/d.txt" {
		t.Fatalf("interruption: %v, %#v", err, first)
	}
	prefix := "user.ltfs."
	if runtime.GOOS == "darwin" {
		prefix = "ltfs."
	}
	for _, attr := range []string{"partition", "startblock"} {
		if err := unix.Removexattr(f.path("b/d.txt"), prefix+attr); err != nil {
			t.Fatal(err)
		}
	}
	resumed, err := f.verify(t, verify.Options{Resume: true})
	if !errors.Is(err, tapeorder.ErrOrderChanged) || resumed.Status != "failed" || resumed.FilesOK+resumed.Problems() != 3 {
		t.Fatalf("resume after the order moved: %v, %#v", err, resumed)
	}
	if _, err := f.verify(t, verify.Options{Resume: true}); !errors.Is(err, verify.ErrRefused) {
		t.Fatalf("a failed run was resumable: %v", err)
	}
}
