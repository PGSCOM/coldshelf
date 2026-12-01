package catalog_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"github.com/CAOShurong/coldshelf/internal/catalog"
)

func writeString(s string) func(io.Writer) error {
	return func(w io.Writer) error { _, err := io.WriteString(w, s); return err }
}

func TestCreateFileNoReplace(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	out := filepath.Join(dir, "m.sha256")
	if err := catalog.CreateFileNoReplace(out, writeString("one\n")); err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(out); string(data) != "one\n" {
		t.Fatalf("published %q", data)
	}
	if err := catalog.CreateFileNoReplace(out, writeString("two\n")); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("existing file replaced: %v", err)
	}
	failed := filepath.Join(dir, "failed.sha256")
	if err := catalog.CreateFileNoReplace(failed, func(w io.Writer) error {
		io.WriteString(w, "partial")
		return errors.New("boom")
	}); err == nil {
		t.Fatal("write error ignored")
	}
	if names := dirNames(t, dir); !reflect.DeepEqual(names, []string{"m.sha256"}) {
		t.Fatalf("unexpected files: %v", names)
	}
}

// Not parallel: it swaps the package-level publish functions. A file that
// appears just before publishing is never replaced, by the rename step or the
// copy fallback, for both Backup and CreateFileNoReplace.
func TestPublishNeverReplacesAFileThatAppearsLate(t *testing.T) {
	intruder := []byte("someone else's file")
	cases := map[string]func(out string) func(){
		"rename": func(out string) func() {
			return catalog.SetRenameNoReplaceForTest(func(rename func(string, string) error, oldname, newname string) error {
				if err := os.WriteFile(out, intruder, 0o600); err != nil {
					t.Error(err)
				}
				return rename(oldname, newname)
			})
		},
		"copy fallback": func(out string) func() {
			return catalog.SetLinkFileForTest(func(string, string) error {
				if err := os.WriteFile(out, intruder, 0o600); err != nil {
					t.Error(err)
				}
				return errors.New("no hard links")
			})
		},
	}
	db := seedBackupCatalog(t, filepath.Join(t.TempDir(), "catalog.db"))
	for name, install := range cases {
		for _, target := range []string{"manifest", "backup"} {
			dir := t.TempDir()
			out := filepath.Join(dir, "out")
			restore := install(out)
			var err error
			if target == "backup" {
				_, err = db.Backup(context.Background(), out)
			} else {
				err = catalog.CreateFileNoReplace(out, writeString("new\n"))
			}
			restore()
			if err == nil || !strings.Contains(err.Error(), "already exists") {
				t.Fatalf("%s/%s: expected refusal, got %v", name, target, err)
			}
			if got, _ := os.ReadFile(out); !bytes.Equal(got, intruder) {
				t.Fatalf("%s/%s: existing file changed: %q", name, target, got)
			}
			if names := dirNames(t, dir); !reflect.DeepEqual(names, []string{"out"}) {
				t.Fatalf("%s/%s: temporary files left: %v", name, target, names)
			}
		}
	}
}

// Not parallel: it swaps the package-level publish functions.
func TestCreateFileNoReplaceUsesAtomicRename(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" && runtime.GOOS != "windows" {
		t.Skip("no atomic no-replace rename on this OS")
	}
	var renameErr error
	calls := 0
	restore := catalog.SetRenameNoReplaceForTest(func(rename func(string, string) error, oldname, newname string) error {
		calls++
		renameErr = rename(oldname, newname)
		return renameErr
	})
	err := catalog.CreateFileNoReplace(filepath.Join(t.TempDir(), "m.sha256"), writeString("x\n"))
	restore()
	if err != nil || calls != 1 || renameErr != nil {
		t.Fatalf("publish: %v, rename called %d time(s): %v", err, calls, renameErr)
	}
}

// Not parallel: it swaps the package-level publish functions.
func TestCreateFileNoReplaceCopyFallback(t *testing.T) {
	dir := t.TempDir()
	out := filepath.Join(dir, "m.sha256")
	restore := catalog.SetLinkFileForTest(func(string, string) error { return errors.New("no hard links") })
	err := catalog.CreateFileNoReplace(out, writeString("copied\n"))
	restore()
	if data, _ := os.ReadFile(out); err != nil || string(data) != "copied\n" {
		t.Fatalf("copy fallback: %q, %v", data, err)
	}
	if names := dirNames(t, dir); !reflect.DeepEqual(names, []string{"m.sha256"}) {
		t.Fatalf("unexpected files: %v", names)
	}
}
