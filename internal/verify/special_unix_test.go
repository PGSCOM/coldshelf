//go:build !windows

package verify_test

import (
	"os"
	"syscall"
	"testing"
	"time"

	"github.com/CAOShurong/coldshelf/internal/catalog"
	"github.com/CAOShurong/coldshelf/internal/verify"
)

func TestFIFOAtAReferencePathIsModifiedAndNeverOpened(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	path := f.path("b.txt")
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(path, 0o644); err != nil {
		t.Skipf("mkfifo unsupported: %v", err)
	}
	type outcome struct {
		run catalog.VerifyRun
		err error
	}
	done := make(chan outcome, 1)
	go func() {
		run, err := f.verify(t, verify.Options{})
		done <- outcome{run, err}
	}()
	var got outcome
	select {
	case got = <-done:
	case <-time.After(5 * time.Second):
		// Release a verifier blocked in open(2) on the FIFO before failing.
		if fifo, err := os.OpenFile(path, os.O_WRONLY|syscall.O_NONBLOCK, 0); err == nil {
			fifo.Close()
		}
		t.Fatal("verify blocked on a FIFO")
	}
	if got.err != nil {
		t.Fatal(got.err)
	}
	result := f.results(t, got.run.ID)["b.txt"]
	if got.run.FilesModified != 1 || got.run.Problems() != 1 || result.Outcome != "modified" || result.ActualHash != "" {
		t.Fatalf("run %#v result %#v", got.run, result)
	}
}
