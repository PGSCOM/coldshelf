//go:build linux

package verify_test

import (
	"os"
	"syscall"
	"testing"
	"time"

	"github.com/CAOShurong/coldshelf/internal/verify"
)

func TestVerifyDoesNotUpdateAccessTimes(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	path := f.path("b/c.txt")
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	// An access time older than both a day and the mtime: a relatime mount
	// would refresh it on the next plain read.
	old := info.ModTime().Add(-72 * time.Hour)
	if err := os.Chtimes(path, old, info.ModTime()); err != nil {
		t.Fatal(err)
	}
	if run, err := f.verify(t, verify.Options{}); err != nil || run.FilesOK != int64(len(f.files)) {
		t.Fatalf("verify: %v, %#v", err, run)
	}
	after, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	atime := after.Sys().(*syscall.Stat_t).Atim
	if got := time.Unix(atime.Sec, atime.Nsec); !got.Equal(old) {
		t.Fatalf("verify updated the access time: %v -> %v", old, got)
	}
}
