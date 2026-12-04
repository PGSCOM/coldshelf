package restore

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/CAOShurong/coldshelf/internal/catalog"
	"github.com/CAOShurong/coldshelf/internal/device"
	"github.com/CAOShurong/coldshelf/internal/scanner"
	"github.com/CAOShurong/coldshelf/internal/verify"
)

var mtime = time.Date(2019, 4, 1, 10, 30, 0, 0, time.UTC)

type fixture struct {
	root  string // the "drive"
	dest  string // an empty directory on the "other" filesystem
	c     *catalog.Catalog
	drive catalog.Drive
	files []string
	seen  map[string]string // source snapshot taken before the test
}

// newFixture writes a tree whose paths sort differently by component and by
// string ("b/…" vs "b-x.txt"), dates every file in 2019, and catalogs it.
func newFixture(t *testing.T, mode scanner.HashMode, names ...string) *fixture {
	t.Helper()
	if len(names) == 0 {
		names = []string{"a.txt", "b/c.txt", "b/d.txt", "b-x.txt", "b.txt", "z/1.bin", "z/deep/4.bin"}
	}
	f := &fixture{root: filepath.Join(t.TempDir(), "drive"), dest: filepath.Join(t.TempDir(), "restored")}
	if err := os.Mkdir(f.dest, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range names {
		path := filepath.Join(f.root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("content of "+name), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, mtime, mtime); err != nil {
			t.Fatal(err)
		}
		f.files = append(f.files, name)
	}
	slices.Sort(f.files)
	var err error
	if f.c, err = catalog.Open(filepath.Join(t.TempDir(), "catalog.db")); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.c.Close() })
	if f.drive, err = f.c.CreateDrive(context.Background(), catalog.NewDrive{Name: "Archive"}); err != nil {
		t.Fatal(err)
	}
	scan(t, f.c, f.drive.ID, f.root, mode)
	f.seen = sourceState(t, f.root)
	// Every test must leave the source exactly as it found it, except where
	// the test itself damages it (then it refreshes f.seen).
	t.Cleanup(func() {
		if got := sourceState(t, f.root); !reflect.DeepEqual(got, f.seen) {
			t.Errorf("the source changed:\n got %v\nwant %v", got, f.seen)
		}
	})
	return f
}

func scan(t *testing.T, c *catalog.Catalog, driveID, root string, mode scanner.HashMode) {
	t.Helper()
	ctx := context.Background()
	writer, err := c.StartSnapshot(ctx, driveID, root, string(mode))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := scanner.Scan(ctx, root, scanner.Options{HashMode: mode}, writer.Add, nil, writer.AddError); err != nil {
		t.Fatal(err)
	}
	if _, err := writer.Complete(); err != nil {
		t.Fatal(err)
	}
}

// sourceState is every path under root with its type, permissions, size,
// mtime and content hash.
func sourceState(t *testing.T, root string) map[string]string {
	t.Helper()
	state := map[string]string{}
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := os.Lstat(path)
		if err != nil {
			return err
		}
		line := fmt.Sprintf("%v %d %d", info.Mode(), info.Size(), info.ModTime().UnixNano())
		if info.Mode().IsRegular() {
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			line += fmt.Sprintf(" %x", sha256.Sum256(data))
		}
		state[path] = line
		return nil
	})
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	return state
}

// options reports the source tree as device 1 and everything else as device
// 2, like a drive mounted next to the destination disk.
func (f *fixture) options() Options {
	return Options{Mount: f.root, Dest: f.dest, Identify: noIdentity, deviceOf: func(path string) (uint64, error) {
		pathInfo, err := os.Stat(path)
		if err != nil {
			return 0, err
		}
		rootInfo, err := os.Stat(f.root)
		if err != nil {
			return 0, err
		}
		if os.SameFile(pathInfo, rootInfo) {
			return 1, nil
		}
		return 2, nil
	}}
}

func noIdentity(string) ([]device.Identity, error) { return nil, nil }

func (f *fixture) restored(t *testing.T) []string {
	t.Helper()
	var out []string
	err := filepath.WalkDir(f.dest, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		rel, _ := filepath.Rel(f.dest, path)
		out = append(out, filepath.ToSlash(rel))
		return nil
	})
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	slices.Sort(out)
	return out
}

func (f *fixture) items(t *testing.T, run catalog.RestoreRun) map[string]catalog.RestoreItem {
	t.Helper()
	items, _, err := f.c.RestoreItems(context.Background(), run.ID, 0)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]catalog.RestoreItem{}
	for _, item := range items {
		out[item.Path] = item
	}
	return out
}

func TestRestoreCopiesEveryFileVerifiedWithItsDate(t *testing.T) {
	t.Parallel()
	f := newFixture(t, scanner.HashFull)
	run, err := Run(context.Background(), f.c, f.drive.ID, f.options())
	if err != nil {
		t.Fatal(err)
	}
	if run.Status != "complete" || run.FilesRestored != int64(len(f.files)) || run.Problems() != 0 || run.LastPath != f.files[len(f.files)-1] {
		t.Fatalf("run = %#v", run)
	}
	if got := f.restored(t); !reflect.DeepEqual(got, f.files) {
		t.Fatalf("restored %v, want %v (no temporary files)", got, f.files)
	}
	for _, name := range f.files {
		path := filepath.Join(f.dest, filepath.FromSlash(name))
		data, err := os.ReadFile(path)
		if err != nil || string(data) != "content of "+name {
			t.Fatalf("%s = %q, %v", name, data, err)
		}
		if info, _ := os.Stat(path); !info.ModTime().Equal(mtime) {
			t.Fatalf("%s mtime = %v, want %v", name, info.ModTime(), mtime)
		}
	}
	stored, err := f.c.ListRestoreRuns(context.Background(), f.drive.ID, 10)
	if err != nil || len(stored) != 1 {
		t.Fatalf("stored runs = %#v, %v", stored, err)
	}
	storedDest, err := os.Stat(stored[0].DestPath)
	if err != nil {
		t.Fatal(err)
	}
	dest, err := os.Stat(f.dest)
	if err != nil || !os.SameFile(storedDest, dest) {
		t.Fatalf("stored destination %s is not %s: %v", stored[0].DestPath, f.dest, err)
	}

	// Restoring again into the same destination changes nothing.
	again, err := Run(context.Background(), f.c, f.drive.ID, f.options())
	if err != nil || again.FilesPresent != int64(len(f.files)) || again.FilesRestored != 0 || again.BytesWritten != 0 {
		t.Fatalf("second run = %#v, %v", again, err)
	}
}

func TestRestoreNeverTouchesExistingFiles(t *testing.T) {
	t.Parallel()
	f := newFixture(t, scanner.HashFull)
	// A first restore makes f.dest a known destination of this drive: once it
	// holds most of the drive's top-level names it looks like the drive, and
	// only earlier destinations are allowed to.
	first := f.options()
	first.Prefixes = []string{"b-x.txt"}
	if _, err := Run(context.Background(), f.c, f.drive.ID, first); err != nil {
		t.Fatal(err)
	}
	same := filepath.Join(f.dest, "a.txt")
	other := filepath.Join(f.dest, "b", "c.txt")
	if err := os.MkdirAll(filepath.Dir(other), 0o755); err != nil {
		t.Fatal(err)
	}
	old := time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC)
	for path, content := range map[string]string{same: "content of a.txt", other: "my newer edit"} {
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, old, old); err != nil {
			t.Fatal(err)
		}
	}
	// A directory where a file should go, and a file where a directory should go.
	if err := os.MkdirAll(filepath.Join(f.dest, "b.txt"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.dest, "z"), []byte("not a directory"), 0o600); err != nil {
		t.Fatal(err)
	}
	run, err := Run(context.Background(), f.c, f.drive.ID, f.options())
	if err != nil {
		t.Fatal(err)
	}
	if run.FilesPresent != 2 || run.FilesConflict != 4 || run.FilesRestored != int64(len(f.files)-6) {
		t.Fatalf("run = %#v", run)
	}
	items := f.items(t, run)
	if items["b/c.txt"].Outcome != "conflict" || items["b/c.txt"].ActualHash == "" || items["b.txt"].Outcome != "conflict" ||
		items["z/1.bin"].Outcome != "conflict" || items["z/deep/4.bin"].Outcome != "conflict" {
		t.Fatalf("items = %#v", items)
	}
	for path, content := range map[string]string{same: "content of a.txt", other: "my newer edit"} {
		data, _ := os.ReadFile(path)
		info, _ := os.Stat(path)
		if string(data) != content || !info.ModTime().Equal(old) ||
			(runtime.GOOS != "windows" && info.Mode().Perm() != 0o600) {
			t.Fatalf("%s changed: %q %v %v", path, data, info.ModTime(), info.Mode())
		}
	}
}

func TestRestoreRefusesCorruptAndReportsMissingSources(t *testing.T) {
	t.Parallel()
	f := newFixture(t, scanner.HashFull)
	ctx := context.Background()
	// A second drive holds a verified copy of b/c.txt under another name.
	other := t.TempDir()
	if err := os.WriteFile(filepath.Join(other, "copy-of-c.txt"), []byte("content of b/c.txt"), 0o644); err != nil {
		t.Fatal(err)
	}
	backup, err := f.c.CreateDrive(ctx, catalog.NewDrive{Name: "Backup"})
	if err != nil {
		t.Fatal(err)
	}
	scan(t, f.c, backup.ID, other, scanner.HashFull)
	if _, err := verify.Run(ctx, f.c, backup.ID, verify.Options{Mount: other, Identify: noIdentity}); err != nil {
		t.Fatal(err)
	}

	// Bit rot: one byte flipped, size and date kept. And one file lost.
	corrupt := filepath.Join(f.root, "b", "c.txt")
	data, _ := os.ReadFile(corrupt)
	data[0] ^= 0x01
	if err := os.WriteFile(corrupt, data, 0o644); err != nil {
		t.Fatal(err)
	}
	// Same second as the scan with a sub-second part, as on ext4 or NTFS:
	// the catalog keeps whole seconds, so this is not a modification.
	if err := os.Chtimes(corrupt, mtime, mtime.Add(250*time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(f.root, "z", "1.bin")); err != nil {
		t.Fatal(err)
	}
	f.seen = sourceState(t, f.root)

	run, err := Run(ctx, f.c, f.drive.ID, f.options())
	if err != nil {
		t.Fatal(err)
	}
	if run.FilesCorrupt != 1 || run.FilesMissing != 1 || run.FilesRestored != int64(len(f.files)-2) {
		t.Fatalf("run = %#v", run)
	}
	if _, err := os.Lstat(filepath.Join(f.dest, "b", "c.txt")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("a corrupt file was published: %v", err)
	}
	if got := f.restored(t); slices.ContainsFunc(got, func(name string) bool { return strings.Contains(name, TempPrefix) }) {
		t.Fatalf("temporary file left: %v", got)
	}
	items := f.items(t, run)
	bad := items["b/c.txt"]
	if bad.Outcome != "corrupt_source" || bad.ActualHash == bad.ExpectedHash || len(bad.Copies) != 1 ||
		bad.Copies[0].DriveName != "Backup" || bad.Copies[0].Path != "copy-of-c.txt" || !bad.Copies[0].Verified {
		t.Fatalf("corrupt item = %#v", bad)
	}
	if strings.Contains(bad.Message, "modified") {
		t.Fatalf("bit rot reported as an edit: %q", bad.Message)
	}
	if gone := items["z/1.bin"]; gone.Outcome != "missing" || len(gone.Copies) != 0 {
		t.Fatalf("missing item = %#v", gone)
	}
}

func TestRestoreInterruptedThenResumedEqualsACleanRun(t *testing.T) {
	t.Parallel()
	f := newFixture(t, scanner.HashFull)
	ctx, cancel := context.WithCancel(context.Background())
	options := f.options()
	options.BatchFiles = 1
	options.OnProgress = func(p Progress) {
		if p.Files == 3 {
			cancel()
		}
	}
	run, err := Run(ctx, f.c, f.drive.ID, options)
	if err == nil || run.Status != "interrupted" || run.FilesRestored != 3 || run.LastPath != f.files[2] {
		t.Fatalf("interrupted run = %#v, %v", run, err)
	}
	if got := f.restored(t); !reflect.DeepEqual(got, f.files[:3]) {
		t.Fatalf("after interrupt: %v", got)
	}

	// Selection flags cannot change a resumed run; the destination must match.
	bad := f.options()
	bad.Resume, bad.Prefixes = true, []string{"b"}
	if _, err := Run(context.Background(), f.c, f.drive.ID, bad); !errors.Is(err, ErrRefused) {
		t.Fatalf("resume with a new selection: %v", err)
	}
	bad = f.options()
	bad.Resume, bad.Dest = true, t.TempDir()
	if _, err := Run(context.Background(), f.c, f.drive.ID, bad); !errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), "--dest") {
		t.Fatalf("resume into another destination: %v", err)
	}

	resume := f.options()
	resume.Resume = true
	resumed, err := Run(context.Background(), f.c, f.drive.ID, resume)
	if err != nil || resumed.ID != run.ID || resumed.Status != "complete" || resumed.FilesRestored != int64(len(f.files)) || resumed.Problems() != 0 {
		t.Fatalf("resumed = %#v, %v", resumed, err)
	}
	if got := f.restored(t); !reflect.DeepEqual(got, f.files) {
		t.Fatalf("after resume: %v", got)
	}
	if _, err := Run(context.Background(), f.c, f.drive.ID, resume); !errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), "nothing to resume") {
		t.Fatalf("second resume: %v", err)
	}
}

// The crash window: the copy is complete, verified and synced under its
// temporary name, and the final name does not exist yet. Whatever stops the
// process there, nothing partial is ever at the final path.
func TestRestoreCrashBeforePublishLeavesNoFinalFile(t *testing.T) {
	t.Parallel()
	f := newFixture(t, scanner.HashFull, "only.txt")
	options := f.options()
	crash := errors.New("simulated crash")
	options.beforePublish = func(temp, final string) error {
		if data, err := os.ReadFile(temp); err != nil || string(data) != "content of only.txt" {
			t.Errorf("temporary copy = %q, %v", data, err)
		}
		if !strings.HasPrefix(filepath.Base(temp), TempPrefix) || filepath.Dir(temp) != filepath.Dir(final) {
			t.Errorf("temporary name %s for %s", temp, final)
		}
		if _, err := os.Lstat(final); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("final path exists before publishing: %v", err)
		}
		return crash
	}
	run, err := Run(context.Background(), f.c, f.drive.ID, options)
	if !errors.Is(err, crash) || run.Status != "interrupted" || run.FilesRestored != 0 {
		t.Fatalf("run = %#v, %v", run, err)
	}
	if got := f.restored(t); len(got) != 0 {
		t.Fatalf("files after the crash: %v", got)
	}
	resume := f.options()
	resume.Resume = true
	if run, err := Run(context.Background(), f.c, f.drive.ID, resume); err != nil || run.FilesRestored != 1 {
		t.Fatalf("resume = %#v, %v", run, err)
	}
}

func TestRestoreNeverReplacesAFileThatAppearsDuringTheCopy(t *testing.T) {
	t.Parallel()
	f := newFixture(t, scanner.HashFull, "only.txt")
	options := f.options()
	options.beforePublish = func(_, final string) error { return os.WriteFile(final, []byte("intruder"), 0o600) }
	run, err := Run(context.Background(), f.c, f.drive.ID, options)
	if err != nil || run.FilesConflict != 1 || run.FilesRestored != 0 {
		t.Fatalf("run = %#v, %v", run, err)
	}
	if data, _ := os.ReadFile(filepath.Join(f.dest, "only.txt")); string(data) != "intruder" {
		t.Fatalf("the late file was replaced: %q", data)
	}
	if got := f.restored(t); !reflect.DeepEqual(got, []string{"only.txt"}) {
		t.Fatalf("files: %v", got)
	}
}

func TestRestoreStopsWhenTheDriveDisappears(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("Windows keeps an open directory root locked against renames")
	}
	f := newFixture(t, scanner.HashFull)
	options := f.options()
	options.BatchFiles = 1
	moved := f.root + "-unplugged"
	unplugged := false
	options.OnProgress = func(p Progress) {
		if p.Files == 2 && !unplugged {
			unplugged = true
			if err := os.Rename(f.root, moved); err != nil {
				t.Error(err)
			}
		}
	}
	run, err := Run(context.Background(), f.c, f.drive.ID, options)
	if !errors.Is(err, verify.ErrRootUnavailable) || run.Status != "interrupted" || run.FilesRestored != 1 || run.Problems() != 0 {
		t.Fatalf("run = %#v, %v", run, err)
	}
	if err := os.Rename(moved, f.root); err != nil {
		t.Fatal(err)
	}
	resume := f.options()
	resume.Resume = true
	resumed, err := Run(context.Background(), f.c, f.drive.ID, resume)
	if err != nil || resumed.Status != "complete" || resumed.Problems() != 0 || resumed.FilesRestored+resumed.FilesPresent != int64(len(f.files)) {
		t.Fatalf("resumed = %#v, %v", resumed, err)
	}
	if got := f.restored(t); !reflect.DeepEqual(got, f.files) {
		t.Fatalf("after resume: %v", got)
	}
}

func TestRestoreRefusesADestinationOnTheSourceDrive(t *testing.T) {
	t.Parallel()
	f := newFixture(t, scanner.HashFull)
	outside := t.TempDir()
	// A second view of the drive with its own device number (a FUSE, network
	// or pooled mount), simulated by a directory that mirrors its top level.
	view := filepath.Join(t.TempDir(), "view")
	for _, name := range []string{"a.txt", "b/c.txt", "b-x.txt", "z/1.bin", "restored/"} {
		path := filepath.Join(view, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if !strings.HasSuffix(name, "/") {
			if err := os.WriteFile(path, nil, 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	viewDevices := func(o *Options) {
		o.deviceOf = func(path string) (uint64, error) {
			switch {
			case within(path, f.root):
				return 1, nil
			case within(path, view):
				return 3, nil
			}
			return 2, nil
		}
	}
	cases := map[string]func(*Options){
		"inside the mount": func(o *Options) { o.Dest = filepath.Join(f.root, "b") },
		"not mounted":      func(o *Options) { o.Dest = filepath.Join(outside, "not-mounted") },
		"a view of it":     func(o *Options) { o.Dest = view; viewDevices(o) },
		"below a view":     func(o *Options) { o.Dest = filepath.Join(view, "restored"); viewDevices(o) },
		"the mount itself": func(o *Options) { o.Dest = f.root },
		"containing it":    func(o *Options) { o.Dest = filepath.Dir(f.root) },
		"same device":      func(o *Options) { o.Dest = outside; o.deviceOf = func(string) (uint64, error) { return 7, nil } },
		"device unknown": func(o *Options) {
			o.Dest = outside
			o.deviceOf = func(string) (uint64, error) { return 0, errors.ErrUnsupported }
		},
		"no destination":     func(o *Options) { o.Dest = "" },
		"unknown prefix":     func(o *Options) { o.Dest = outside; o.Prefixes = []string{"b", "nope"} },
		"prefix escapes":     func(o *Options) { o.Dest = outside; o.Prefixes = []string{"../etc"} },
		"wrong drive":        func(o *Options) { o.Dest = outside; o.Mount = t.TempDir() },
		"mount not a folder": func(o *Options) { o.Dest = outside; o.Mount = filepath.Join(f.root, "a.txt") },
	}
	for name, change := range cases {
		options := f.options()
		change(&options)
		run, err := Run(context.Background(), f.c, f.drive.ID, options)
		if !errors.Is(err, ErrRefused) || run.ID != 0 {
			t.Fatalf("%s: run %#v, %v", name, run, err)
		}
		if entries, _ := os.ReadDir(outside); len(entries) != 0 {
			t.Fatalf("%s: something was written to the destination: %v", name, entries)
		}
		if entries, _ := os.ReadDir(filepath.Join(view, "restored")); len(entries) != 0 {
			t.Fatalf("%s: something was written into the view of the drive", name)
		}
	}
	if runs, err := f.c.ListRestoreRuns(context.Background(), f.drive.ID, 10); err != nil || len(runs) != 0 {
		t.Fatalf("refusals created runs: %#v, %v", runs, err)
	}
}

func TestRestoreNeverFollowsASymlinkInTheDestination(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symbolic links need privileges on Windows")
	}
	t.Parallel()
	f := newFixture(t, scanner.HashFull)
	// dest/b points into the source drive: following it would write there.
	if err := os.Symlink(filepath.Join(f.root, "b"), filepath.Join(f.dest, "b")); err != nil {
		t.Fatal(err)
	}
	run, err := Run(context.Background(), f.c, f.drive.ID, f.options())
	if err != nil || run.FilesConflict != 2 || run.FilesRestored != int64(len(f.files)-2) {
		t.Fatalf("run = %#v, %v", run, err)
	}
	if item := f.items(t, run)["b/c.txt"]; item.Outcome != "conflict" || !strings.Contains(item.Message, "not a directory") {
		t.Fatalf("item = %#v", item)
	}
}

func TestRestoreSkipsSymlinksAndHandlesUnhashedFiles(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symbolic links need privileges on Windows")
	}
	t.Parallel()
	f := newFixture(t, scanner.HashQuick, "a.txt", "b.txt")
	if err := os.Symlink("a.txt", filepath.Join(f.root, "link")); err != nil {
		t.Fatal(err)
	}
	scan(t, f.c, f.drive.ID, f.root, scanner.HashQuick)
	f.seen = sourceState(t, f.root)

	run, err := Run(context.Background(), f.c, f.drive.ID, f.options())
	if err != nil || run.FilesUnhashed != 2 || run.FilesSkipped != 1 || run.BytesWritten != 0 {
		t.Fatalf("refused run = %#v, %v", run, err)
	}
	if got := f.restored(t); len(got) != 0 {
		t.Fatalf("unhashed files copied without --allow-unhashed: %v", got)
	}
	options := f.options()
	options.AllowUnhashed = true
	run, err = Run(context.Background(), f.c, f.drive.ID, options)
	if err != nil || run.FilesUnverified != 2 || run.FilesSkipped != 1 || run.FilesRestored != 0 {
		t.Fatalf("allowed run = %#v, %v", run, err)
	}
	if item := f.items(t, run)["a.txt"]; item.Outcome != "unverified" || !strings.HasPrefix(item.ActualHash, "sha256:") {
		t.Fatalf("item = %#v", item)
	}
	if got := f.restored(t); !reflect.DeepEqual(got, []string{"a.txt", "b.txt"}) {
		t.Fatalf("files: %v", got)
	}
	// Without a catalog hash the source's bytes decide: rerunning finds
	// restore's own copies present, and an edited copy is a conflict.
	if err := os.WriteFile(filepath.Join(f.dest, "b.txt"), []byte("edited"), 0o644); err != nil {
		t.Fatal(err)
	}
	again, err := Run(context.Background(), f.c, f.drive.ID, options)
	if err != nil || again.FilesPresent != 1 || again.FilesConflict != 1 || again.FilesUnverified != 0 {
		t.Fatalf("again = %#v, %v", again, err)
	}
}

func TestRestoreSelection(t *testing.T) {
	t.Parallel()
	f := newFixture(t, scanner.HashFull)
	options := f.options()
	options.Prefixes = []string{"/b/", "b/c.txt", "z/deep/4.bin"}
	run, err := Run(context.Background(), f.c, f.drive.ID, options)
	if err != nil || run.FilesRestored != 3 || !reflect.DeepEqual(run.Selection, []string{"b", "z/deep/4.bin"}) {
		t.Fatalf("run = %#v, %v", run, err)
	}
	if got, want := f.restored(t), []string{"b/c.txt", "b/d.txt", "z/deep/4.bin"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("restored %v, want %v", got, want)
	}
	if files, size, err := f.c.RestoreTotals(context.Background(), run.SnapshotID, run.Selection); err != nil || files != 3 ||
		size != int64(len("content of b/c.txt")+len("content of b/d.txt")+len("content of z/deep/4.bin")) {
		t.Fatalf("totals = %d %d %v", files, size, err)
	}
}

func TestRestoreHoldsALockPerDriveAndDestination(t *testing.T) {
	t.Parallel()
	f := newFixture(t, scanner.HashFull, "only.txt")
	ctx := context.Background()
	live, err := f.c.StartRestoreRun(ctx, catalog.RestoreRun{DriveID: f.drive.ID, SnapshotID: *mustDrive(t, f).LatestSnapshotID,
		MountPath: f.root, DestPath: filepath.Join(t.TempDir(), "other")})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Run(ctx, f.c, f.drive.ID, f.options()); !errors.Is(err, catalog.ErrRestoreBusy) {
		t.Fatalf("second restore from the drive: %v", err)
	}
	// Another drive into the same destination is refused too.
	other, err := f.c.CreateDrive(ctx, catalog.NewDrive{Name: "Other"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.c.StartRestoreRun(ctx, catalog.RestoreRun{DriveID: other.ID, SnapshotID: live.SnapshotID, DestPath: live.DestPath}); !errors.Is(err, catalog.ErrRestoreBusy) {
		t.Fatalf("second restore into the destination: %v", err)
	}
	if got := f.restored(t); len(got) != 0 {
		t.Fatalf("a refused restore wrote %v", got)
	}
	// Released (interrupted), the drive is free again.
	live.Status, live.UpdatedAt = "interrupted", time.Now().UTC().Truncate(time.Second)
	if err := f.c.SaveRestoreProgress(ctx, live.StartedAt, live, nil); err != nil {
		t.Fatal(err)
	}
	if run, err := Run(ctx, f.c, f.drive.ID, f.options()); err != nil || run.FilesRestored != 1 {
		t.Fatalf("after release: %#v, %v", run, err)
	}
}

func mustDrive(t *testing.T, f *fixture) catalog.Drive {
	t.Helper()
	drive, err := f.c.GetDrive(context.Background(), f.drive.ID)
	if err != nil {
		t.Fatal(err)
	}
	return drive
}

func TestNormalize(t *testing.T) {
	got, err := normalize([]string{"a/b", "a", "/c/", "c/d/e", "f.txt", "a-b"})
	if err != nil || !reflect.DeepEqual(got, []string{"a", "a-b", "c", "f.txt"}) {
		t.Fatalf("normalize = %v, %v", got, err)
	}
	for _, bad := range []string{".", "/", "..", "a/../../b"} {
		if _, err := normalize([]string{bad}); !errors.Is(err, ErrRefused) {
			t.Fatalf("normalize(%q) = %v", bad, err)
		}
	}
	r := &restorer{selection: map[string]bool{"a": true}}
	for path, want := range map[string]bool{"a": true, "a/x": true, "a/x/y": true, "a-b": false, "ab": false, "b/a": false} {
		if r.selected(path) != want {
			t.Fatalf("selected(%q) != %v", path, want)
		}
	}
}

// A name the destination cannot hold is that file's problem; the run goes on.
func TestRestoreReportsUnwritableNamesAndContinues(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := &fixture{root: t.TempDir(), dest: t.TempDir()}
	var err error
	if f.c, err = catalog.Open(filepath.Join(t.TempDir(), "catalog.db")); err != nil {
		t.Fatal(err)
	}
	defer f.c.Close()
	if f.drive, err = f.c.CreateDrive(ctx, catalog.NewDrive{Name: "Names"}); err != nil {
		t.Fatal(err)
	}
	writer, err := f.c.StartSnapshot(ctx, f.drive.ID, f.root, "full")
	if err != nil {
		t.Fatal(err)
	}
	// An imported or hostile catalog can hold names no filesystem accepts.
	for _, name := range []string{"a.txt", "bad\x00name.txt", strings.Repeat("x", 300), "z.txt"} {
		content := []byte("content of " + name)
		if name == "a.txt" || name == "z.txt" {
			if err := os.WriteFile(filepath.Join(f.root, name), content, 0o644); err != nil {
				t.Fatal(err)
			}
		}
		if err := writer.Add(catalog.Entry{Path: name, Name: name, Kind: "file", Size: int64(len(content)),
			Hash: fmt.Sprintf("sha256:%x", sha256.Sum256(content))}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := writer.Complete(); err != nil {
		t.Fatal(err)
	}
	run, err := Run(ctx, f.c, f.drive.ID, f.options())
	if err != nil || run.Status != "complete" || run.FilesUnwritable != 2 || run.FilesRestored != 2 {
		t.Fatalf("run = %#v, %v", run, err)
	}
	if got := f.restored(t); !reflect.DeepEqual(got, []string{"a.txt", "z.txt"}) {
		t.Fatalf("restored %v", got)
	}
}

func TestRestoreAndVerifyShareTheDriveLock(t *testing.T) {
	t.Parallel()
	f := newFixture(t, scanner.HashFull, "only.txt")
	ctx := context.Background()
	verifying, err := f.c.StartVerifyRun(ctx, f.drive.ID, *mustDrive(t, f).LatestSnapshotID, f.root)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Run(ctx, f.c, f.drive.ID, f.options()); !errors.Is(err, catalog.ErrRestoreBusy) || !strings.Contains(err.Error(), "verification") {
		t.Fatalf("restore during a verify: %v", err)
	}
	verifying.Status, verifying.UpdatedAt = "interrupted", time.Now().UTC().Truncate(time.Second)
	if err := f.c.SaveVerifyProgress(ctx, verifying.StartedAt, verifying, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := f.c.StartRestoreRun(ctx, catalog.RestoreRun{DriveID: f.drive.ID, SnapshotID: verifying.SnapshotID, DestPath: t.TempDir()}); err != nil {
		t.Fatal(err)
	}
	if _, err := verify.Run(ctx, f.c, f.drive.ID, verify.Options{Mount: f.root, Identify: noIdentity}); !errors.Is(err, catalog.ErrVerifyBusy) {
		t.Fatalf("verify during a restore: %v", err)
	}
	if _, err := verify.Run(ctx, f.c, f.drive.ID, verify.Options{Mount: f.root, Identify: noIdentity, Resume: true}); !errors.Is(err, catalog.ErrVerifyBusy) {
		t.Fatalf("verify resume during a restore: %v", err)
	}
}
