//go:build !windows

package scanner_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/CAOShurong/coldshelf/internal/catalog"
	"github.com/CAOShurong/coldshelf/internal/scanner"
)

func TestScanDoesNotHashSpecialFiles(t *testing.T) {
	t.Parallel()
	for mode, prefix := range map[scanner.HashMode]string{scanner.HashFull: "sha256:", scanner.HashQuick: "quick:"} {
		t.Run(string(mode), func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			if err := os.WriteFile(filepath.Join(root, "regular.txt"), []byte("bytes"), 0o644); err != nil {
				t.Fatal(err)
			}
			fifo := filepath.Join(root, "pipe")
			if err := syscall.Mkfifo(fifo, 0o644); err != nil {
				t.Skipf("mkfifo unsupported: %v", err)
			}

			type outcome struct {
				result  scanner.Result
				entries map[string]catalog.Entry
				err     error
			}
			done := make(chan outcome, 1)
			go func() {
				entries := map[string]catalog.Entry{}
				result, err := scanner.Scan(context.Background(), root, scanner.Options{HashMode: mode},
					func(entry catalog.Entry) error { entries[entry.Name] = entry; return nil }, nil, nil)
				done <- outcome{result, entries, err}
			}()

			var got outcome
			select {
			case got = <-done:
			case <-time.After(5 * time.Second):
				// Release the scanner blocked in open(2) on the FIFO before failing.
				if f, err := os.OpenFile(fifo, os.O_WRONLY|syscall.O_NONBLOCK, 0); err == nil {
					f.Close()
				}
				t.Fatal("scan blocked on a FIFO")
			}
			if got.err != nil {
				t.Fatal(got.err)
			}
			if got.result.Errors != 0 {
				t.Fatalf("special files must not count as errors: %#v", got.result)
			}
			if hash := got.entries["regular.txt"].Hash; !strings.HasPrefix(hash, prefix) {
				t.Fatalf("regular file hash = %q, want prefix %q", hash, prefix)
			}
			pipe, ok := got.entries["pipe"]
			if !ok || pipe.Hash != "" {
				t.Fatalf("FIFO entry must be cataloged unhashed, got %#v (present=%v)", pipe, ok)
			}
		})
	}
}
