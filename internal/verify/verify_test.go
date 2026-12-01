package verify_test

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/CAOShurong/coldshelf/internal/catalog"
	"github.com/CAOShurong/coldshelf/internal/scanner"
	"github.com/CAOShurong/coldshelf/internal/verify"
)

type fixture struct {
	root   string
	dbPath string
	c      *catalog.Catalog
	drive  catalog.Drive
	files  []string // slash paths in BINARY order, the order verify walks
}

// newFixture writes a tree whose paths sort differently by component and by
// string ("b/…" vs "b-x.txt"), then catalogs it with full hashes.
func newFixture(t *testing.T) *fixture {
	return newFixtureWith(t, "a.txt", "b/c.txt", "b/d.txt", "b-x.txt", "b.txt", "z/1.bin", "z/2.bin", "z/3.bin", "z/deep/4.bin")
}

// newFixtureWith writes the named files (a trailing "/" makes an empty
// directory) and catalogs them with full hashes.
func newFixtureWith(t *testing.T, names ...string) *fixture {
	t.Helper()
	f := &fixture{root: filepath.Join(t.TempDir(), "drive"), dbPath: filepath.Join(t.TempDir(), "catalog.db")}
	for _, name := range names {
		path := filepath.Join(f.root, filepath.FromSlash(name))
		if strings.HasSuffix(name, "/") {
			if err := os.MkdirAll(path, 0o755); err != nil {
				t.Fatal(err)
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("content of "+name), 0o644); err != nil {
			t.Fatal(err)
		}
		f.files = append(f.files, name)
	}
	sort.Strings(f.files)
	var err error
	if f.c, err = catalog.Open(f.dbPath); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.c.Close() })
	if f.drive, err = f.c.CreateDrive(context.Background(), catalog.NewDrive{Name: "Archive", SourcePath: f.root}); err != nil {
		t.Fatal(err)
	}
	f.scan(t, scanner.HashFull)
	return f
}

func (f *fixture) scan(t *testing.T, mode scanner.HashMode) {
	t.Helper()
	ctx := context.Background()
	writer, err := f.c.StartSnapshot(ctx, f.drive.ID, f.root, string(mode))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := scanner.Scan(ctx, f.root, scanner.Options{HashMode: mode}, writer.Add, nil, writer.AddError); err != nil {
		writer.Fail(err)
		t.Fatal(err)
	}
	if _, err := writer.Complete(); err != nil {
		t.Fatal(err)
	}
	if f.drive, err = f.c.GetDrive(ctx, f.drive.ID); err != nil {
		t.Fatal(err)
	}
}

func (f *fixture) path(name string) string { return filepath.Join(f.root, filepath.FromSlash(name)) }

// abandonLatestRun moves the latest run's heartbeat past the stale limit, as
// if its process had died or hung that long ago.
func (f *fixture) abandonLatestRun(t *testing.T) catalog.VerifyRun {
	t.Helper()
	run, err := f.c.ResumableVerifyRun(context.Background(), f.drive.ID)
	if err != nil {
		t.Fatal(err)
	}
	f.shiftHeartbeat(t, run.ID, -(catalog.VerifyStaleAfter + time.Second))
	return run
}

func (f *fixture) shiftHeartbeat(t *testing.T, id int64, by time.Duration) {
	t.Helper()
	raw, err := sql.Open("sqlite", f.dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	if _, err := raw.Exec(`UPDATE verify_runs SET updated_at=updated_at+? WHERE id=?`, int64(by/time.Second), id); err != nil {
		t.Fatal(err)
	}
}

func (f *fixture) verify(t *testing.T, options verify.Options) (catalog.VerifyRun, error) {
	t.Helper()
	if options.Mount == "" {
		options.Mount = f.root
	}
	return verify.Run(context.Background(), f.c, f.drive.ID, options)
}

func (f *fixture) results(t *testing.T, runID int64) map[string]catalog.VerifyResult {
	t.Helper()
	items, total, err := f.c.VerifyResults(context.Background(), runID, 0)
	if err != nil || total != int64(len(items)) {
		t.Fatalf("results: %d of %d, %v", len(items), total, err)
	}
	out := map[string]catalog.VerifyResult{}
	for _, item := range items {
		out[item.Path] = item
	}
	return out
}

// treeState captures everything verify must never change on the source.
func treeState(t *testing.T, root string) map[string]string {
	t.Helper()
	state := map[string]string{}
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		line := fmt.Sprintf("%v %d %d", info.Mode(), info.Size(), info.ModTime().UnixNano())
		if info.Mode().IsRegular() {
			content, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			line += fmt.Sprintf(" %x", sha256.Sum256(content))
		}
		state[path] = line
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return state
}

func skipWithoutPermissionChecks(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs POSIX permissions enforced for the current user")
	}
}

func TestCleanVerifyIsOKAndNeverWritesToTheSource(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	before := treeState(t, f.root)
	run, err := f.verify(t, verify.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if after := treeState(t, f.root); !reflect.DeepEqual(before, after) {
		t.Fatalf("verify changed the source tree:\nbefore %v\nafter  %v", before, after)
	}
	var bytes int64
	for _, name := range f.files {
		bytes += int64(len("content of " + name))
	}
	if run.Status != "complete" || run.FilesOK != int64(len(f.files)) || run.Problems() != 0 || run.FilesUnhashed != 0 ||
		run.BytesRead != bytes || run.LastPath != f.files[len(f.files)-1] || run.SnapshotID != *f.drive.LatestSnapshotID || run.CompletedAt.IsZero() {
		t.Fatalf("unexpected clean run: %#v", run)
	}
	if results := f.results(t, run.ID); len(results) != 0 {
		t.Fatalf("clean run stored results: %#v", results)
	}
}

func TestFlippedByteWithRestoredMtimeIsCorrupt(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	path := f.path("b/c.txt")
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	file, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.WriteAt([]byte("X"), 3); err != nil {
		t.Fatal(err)
	}
	file.Close()
	if err := os.Chtimes(path, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	run, err := f.verify(t, verify.Options{})
	if err != nil {
		t.Fatal(err)
	}
	got := f.results(t, run.ID)["b/c.txt"]
	if run.Status != "complete" || run.FilesCorrupt != 1 || run.Problems() != 1 || got.Outcome != "corrupt" ||
		!strings.HasPrefix(got.ExpectedHash, "sha256:") || !strings.HasPrefix(got.ActualHash, "sha256:") || got.ExpectedHash == got.ActualHash ||
		got.ActualSize == nil || *got.ActualSize != got.ExpectedSize {
		t.Fatalf("run %#v result %#v", run, got)
	}
}

func TestContentDecidesBetweenOKModifiedAndCorrupt(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	// Size changed: modified.
	if err := os.WriteFile(f.path("a.txt"), []byte("a different, longer content"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Only the mtime moved (FAT across DST, a cross-OS copy): still OK.
	shifted := time.Now().Add(-time.Hour)
	if err := os.Chtimes(f.path("z/2.bin"), shifted, shifted); err != nil {
		t.Fatal(err)
	}
	// Same size, new content and a new mtime: an edit, not bit rot.
	if err := os.WriteFile(f.path("z/3.bin"), []byte("CONTENT OF z/3.bin"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(f.path("z/3.bin"), shifted.Add(-time.Hour), shifted.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	run, err := f.verify(t, verify.Options{})
	if err != nil {
		t.Fatal(err)
	}
	results := f.results(t, run.ID)
	sized, edited := results["a.txt"], results["z/3.bin"]
	if run.FilesModified != 2 || run.FilesCorrupt != 0 || run.FilesOK != int64(len(f.files)-2) || len(results) != 2 ||
		sized.Outcome != "modified" || edited.Outcome != "modified" {
		t.Fatalf("run %#v results %#v", run, results)
	}
	if sized.ActualHash == "" || *sized.ActualSize == sized.ExpectedSize || edited.ActualHash == edited.ExpectedHash || *edited.ActualSize != edited.ExpectedSize {
		t.Fatalf("modified details: %#v / %#v", sized, edited)
	}
}

func TestDeletedFileIsMissing(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	if err := os.Remove(f.path("z/deep/4.bin")); err != nil {
		t.Fatal(err)
	}
	run, err := f.verify(t, verify.Options{})
	if err != nil {
		t.Fatal(err)
	}
	got := f.results(t, run.ID)["z/deep/4.bin"]
	if run.Status != "complete" || run.FilesMissing != 1 || got.Outcome != "missing" || got.ActualSize != nil {
		t.Fatalf("run %#v result %#v", run, got)
	}
}

func TestUnreadableFileIsUnreadableNeverMissing(t *testing.T) {
	t.Parallel()
	skipWithoutPermissionChecks(t)
	f := newFixture(t)
	if err := os.Chmod(f.path("b/d.txt"), 0); err != nil {
		t.Fatal(err)
	}
	run, err := f.verify(t, verify.Options{})
	if err != nil {
		t.Fatal(err)
	}
	got := f.results(t, run.ID)["b/d.txt"]
	if run.FilesUnreadable != 1 || run.FilesMissing != 0 || got.Outcome != "unreadable" || !strings.Contains(got.Message, "permission denied") {
		t.Fatalf("run %#v result %#v", run, got)
	}
}

func TestUnhashedEntriesAreCountedAndNeverRead(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFixture(t)
	// A reference whose quick and unhashed entries do not even exist on disk:
	// reading them would report them missing.
	writer, err := f.c.StartSnapshot(ctx, f.drive.ID, f.root, "full")
	if err != nil {
		t.Fatal(err)
	}
	hash, _, err := scanner.FullHash(ctx, strings.NewReader("content of a.txt"))
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(f.path("a.txt"))
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range []catalog.Entry{
		{Path: "a.txt", Name: "a.txt", Kind: "file", Size: info.Size(), ModifiedAt: info.ModTime(), Hash: hash},
		{Path: "b", Name: "b", Kind: "directory"},
		{Path: "b/ghost-quick.bin", ParentPath: "b", Name: "ghost-quick.bin", Kind: "file", Size: 9, Hash: "quick:" + strings.Repeat("0", 64)},
		{Path: "b/ghost-unhashed.bin", ParentPath: "b", Name: "ghost-unhashed.bin", Kind: "file", Size: 9},
	} {
		if err := writer.Add(entry); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := writer.Complete(); err != nil {
		t.Fatal(err)
	}
	if f.drive, err = f.c.GetDrive(ctx, f.drive.ID); err != nil {
		t.Fatal(err)
	}
	run, err := f.verify(t, verify.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if run.FilesOK != 1 || run.FilesUnhashed != 2 || run.Problems() != 0 || len(f.results(t, run.ID)) != 0 {
		t.Fatalf("unexpected run %#v", run)
	}
}

func TestWrongMountIsRefusedBeforeAnyRun(t *testing.T) {
	t.Parallel()
	// The reproduced case: the reference holds lost+found and nine files; the
	// wrong drive has only its own lost+found, which nearly every volume has.
	f := newFixtureWith(t, "lost+found/", "f1.txt", "f2.txt", "f3.txt", "f4.txt", "f5.txt", "f6.txt", "f7.txt", "f8.txt", "f9.txt")
	other := t.TempDir()
	if err := os.Mkdir(filepath.Join(other, "lost+found"), 0o755); err != nil {
		t.Fatal(err)
	}
	_, err := f.verify(t, verify.Options{Mount: other})
	if !errors.Is(err, verify.ErrRefused) || !strings.Contains(err.Error(), "does not look like drive Archive: 9 of its 9 top-level entries are absent there (f1.txt, f2.txt") {
		t.Fatalf("wrong mount: %v", err)
	}
	// Four of nine still present is not enough either.
	for _, name := range []string{"f1.txt", "f2.txt", "f3.txt", "f4.txt"} {
		if err := os.WriteFile(filepath.Join(other, name), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := f.verify(t, verify.Options{Mount: other}); !errors.Is(err, verify.ErrRefused) {
		t.Fatalf("mount with 4 of 9 entries: %v", err)
	}
	if runs, err := f.c.ListVerifyRuns(context.Background(), f.drive.ID, 10); err != nil || len(runs) != 0 {
		t.Fatalf("refusal created runs: %#v, %v", runs, err)
	}
	if _, err := f.verify(t, verify.Options{Resume: true}); !errors.Is(err, verify.ErrRefused) {
		t.Fatalf("resume without a run: %v", err)
	}
}

func TestRootLostMidRunIsInterruptedWithoutMissingResults(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	// After the third file, delete the fourth and unplug the drive. The fourth
	// file then looks missing, but only because the root is gone.
	run, err := f.verify(t, verify.Options{BatchFiles: 2, BatchEvery: time.Hour, OnProgress: func(p verify.Progress) {
		if p.Files == 3 {
			if err := os.Remove(f.path(f.files[3])); err != nil {
				t.Error(err)
			}
			if err := os.Rename(f.root, f.root+"-unplugged"); err != nil {
				t.Error(err)
			}
		}
	}})
	if !errors.Is(err, verify.ErrRootUnavailable) {
		t.Fatalf("want ErrRootUnavailable, got %v", err)
	}
	stored, err := f.c.GetVerifyRun(context.Background(), run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.Status != "interrupted" || stored.FilesMissing != 0 || stored.FilesOK != 2 || stored.LastPath != f.files[1] || !strings.Contains(stored.Failure, "drive root unavailable") {
		t.Fatalf("interrupted run must keep only committed batches: %#v", stored)
	}
	if results := f.results(t, run.ID); len(results) != 0 {
		t.Fatalf("lost root recorded results: %#v", results)
	}
	// Plug the drive back in: the run resumes and the deleted file is now,
	// with the root intact, really missing.
	if err := os.Rename(f.root+"-unplugged", f.root); err != nil {
		t.Fatal(err)
	}
	resumed, err := f.verify(t, verify.Options{Resume: true})
	if err != nil || resumed.ID != run.ID || resumed.Status != "complete" || resumed.Failure != "" ||
		resumed.FilesMissing != 1 || resumed.FilesOK != int64(len(f.files)-1) || f.results(t, run.ID)[f.files[3]].Outcome != "missing" {
		t.Fatalf("resume after replug: %v, %#v", err, resumed)
	}
}

func TestResumeNeverContinuesAnOlderRun(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFixture(t)
	// Run 1 stops after five files; run 2 then completes.
	cancelled, cancel := context.WithCancel(ctx)
	first, err := verify.Run(cancelled, f.c, f.drive.ID, verify.Options{Mount: f.root, OnProgress: func(p verify.Progress) {
		if p.Files == 5 {
			cancel()
		}
	}})
	cancel()
	if first.Status != "interrupted" || !errors.Is(err, context.Canceled) {
		t.Fatalf("first run: %v, %#v", err, first)
	}
	if second, err := f.verify(t, verify.Options{}); err != nil || second.Status != "complete" {
		t.Fatalf("second run: %v, %#v", err, second)
	}
	// Bit rot in a.txt, a file run 1 had already passed.
	path := f.path("a.txt")
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("CONTENT OF a.txt"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	if _, err := f.verify(t, verify.Options{Resume: true}); !errors.Is(err, verify.ErrRefused) || !strings.Contains(err.Error(), "nothing to resume") {
		t.Fatalf("resume of a stale run: %v", err)
	}
	third, err := f.verify(t, verify.Options{})
	if err != nil || third.FilesCorrupt != 1 {
		t.Fatalf("new run must find the corruption: %v, %#v", err, third)
	}
}

func TestSnapshotWithoutFullHashesIsRefused(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.scan(t, scanner.HashNone)
	if _, err := f.verify(t, verify.Options{}); !errors.Is(err, verify.ErrRefused) || !strings.Contains(err.Error(), "no full SHA-256 hashes") {
		t.Fatalf("unhashed reference: %v", err)
	}
	if runs, err := f.c.ListVerifyRuns(context.Background(), f.drive.ID, 10); err != nil || len(runs) != 0 {
		t.Fatalf("refusal created runs: %#v, %v", runs, err)
	}
}

func TestRunReplacedByAnotherProcessStopsWithoutTouchingIt(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFixture(t)
	var newer catalog.VerifyRun
	run, err := f.verify(t, verify.Options{BatchFiles: 2, BatchEvery: time.Hour, OnProgress: func(p verify.Progress) {
		if p.Files == 3 {
			// This process looks hung for longer than the stale limit, so
			// another one is allowed to start a new run.
			f.abandonLatestRun(t)
			var err error
			if newer, err = f.c.StartVerifyRun(ctx, f.drive.ID, *f.drive.LatestSnapshotID, f.root); err != nil {
				t.Error(err)
			}
		}
	}})
	if err == nil || !strings.Contains(err.Error(), "finished or replaced by another verify process") || strings.Contains(err.Error(), "--resume") {
		t.Fatalf("replaced run: %v", err)
	}
	stored, err := f.c.GetVerifyRun(ctx, run.ID)
	if err != nil || stored.Status != "interrupted" || stored.FilesOK != 2 {
		t.Fatalf("replaced run changed: %#v, %v", stored, err)
	}
	if again, err := f.c.GetVerifyRun(ctx, newer.ID); err != nil || again.Status != "running" || again.FilesOK != 0 {
		t.Fatalf("newer run changed: %#v, %v", again, err)
	}
}

// seedProblems leaves one file of each problem kind.
func seedProblems(t *testing.T, f *fixture) {
	t.Helper()
	if err := os.WriteFile(f.path("a.txt"), []byte("grown"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(f.path("z/1.bin")); err != nil {
		t.Fatal(err)
	}
	path := f.path("b-x.txt")
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("CONTENT OF b-x.txt"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
}

func TestInterruptedRunResumesToTheSameTotalsAsACleanRun(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFixture(t)
	seedProblems(t, f)
	clean, err := f.verify(t, verify.Options{})
	if err != nil {
		t.Fatal(err)
	}

	// runUntil cancels the run after stopAfter files of this invocation.
	runUntil := func(resume bool, stopAfter int64) (catalog.VerifyRun, error) {
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		return verify.Run(ctx, f.c, f.drive.ID, verify.Options{Mount: f.root, Resume: resume, BatchFiles: 2, BatchEvery: time.Hour,
			OnProgress: func(p verify.Progress) {
				if p.Files == stopAfter {
					cancel()
				}
			}})
	}
	first, err := runUntil(false, 3)
	if err == nil || !errors.Is(err, context.Canceled) || first.Status != "interrupted" || first.LastPath != f.files[2] ||
		first.FilesOK+first.Problems()+first.FilesUnhashed != 3 {
		t.Fatalf("first interruption: %v, %#v", err, first)
	}
	second, err := runUntil(true, 2)
	if err == nil || second.ID != first.ID || second.Status != "interrupted" || second.LastPath != f.files[4] {
		t.Fatalf("second interruption: %v, %#v", err, second)
	}
	final, err := runUntil(true, -1)
	if err != nil || final.ID != first.ID || final.Status != "complete" {
		t.Fatalf("final resume: %v, %#v", err, final)
	}
	if final.VerifyCounts != clean.VerifyCounts || final.LastPath != clean.LastPath {
		t.Fatalf("resumed totals differ from a clean run:\nresumed %#v\nclean   %#v", final.VerifyCounts, clean.VerifyCounts)
	}
	resumedResults, cleanResults := f.results(t, final.ID), f.results(t, clean.ID)
	if len(cleanResults) != 3 || !reflect.DeepEqual(resumedResults, cleanResults) {
		t.Fatalf("resumed results differ:\nresumed %#v\nclean   %#v", resumedResults, cleanResults)
	}
	// Nothing is left to resume, and trying does not touch the finished run.
	if _, err := runUntil(true, -1); !errors.Is(err, verify.ErrRefused) {
		t.Fatalf("resume after completion: %v", err)
	}
	if again, err := f.c.GetVerifyRun(ctx, final.ID); err != nil || again.VerifyCounts != final.VerifyCounts || again.Status != "complete" {
		t.Fatalf("finished run changed: %#v, %v", again, err)
	}
}

func TestBlockedBatchCommitLeavesARunThatResumes(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFixture(t)
	var holder *catalog.SnapshotWriter
	_, err := f.verify(t, verify.Options{BatchFiles: 2, BatchEvery: time.Hour, OnProgress: func(p verify.Progress) {
		if p.Files != 3 {
			return
		}
		// A scan in another connection takes the catalog's write lock.
		other, err := catalog.Open(f.dbPath)
		if err != nil {
			t.Error(err)
			return
		}
		t.Cleanup(func() { other.Close() })
		if holder, err = other.StartSnapshot(ctx, f.drive.ID, f.root, "none"); err != nil {
			t.Error(err)
			return
		}
		if err := holder.Add(catalog.Entry{Path: "held", Name: "held", Kind: "file"}); err != nil {
			t.Error(err)
		}
	}})
	if err == nil || !strings.Contains(err.Error(), "could not be released") || !strings.Contains(err.Error(), "resume with --resume") {
		t.Fatalf("blocked commit must stop with a resumable error, got %v", err)
	}
	runs, err := f.c.ListVerifyRuns(ctx, f.drive.ID, 10)
	if err != nil || len(runs) != 1 || runs[0].Status != "running" || runs[0].FilesOK != 2 || runs[0].LastPath != f.files[1] {
		t.Fatalf("blocked run must keep its last committed batch: %#v, %v", runs, err)
	}
	if err := holder.Fail(errors.New("test scan released")); err != nil {
		t.Fatal(err)
	}
	// The stopped process could not mark the run interrupted, so its recent
	// heartbeat still holds the drive until it goes stale.
	if _, err := f.verify(t, verify.Options{Resume: true}); !errors.Is(err, catalog.ErrVerifyBusy) {
		t.Fatalf("resume over a recent heartbeat: %v", err)
	}
	f.abandonLatestRun(t)
	resumed, err := f.verify(t, verify.Options{Resume: true})
	if err != nil || resumed.ID != runs[0].ID || resumed.Status != "complete" || resumed.FilesOK != int64(len(f.files)) {
		t.Fatalf("resume after the lock was released: %v, %#v", err, resumed)
	}
}

func TestBlockedCommitReleasesTheRunOnceTheLockIsFree(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFixture(t)
	var holder *catalog.SnapshotWriter
	run, err := verify.RunWithReleaseHook(ctx, f.c, f.drive.ID, verify.Options{Mount: f.root, BatchFiles: 2, BatchEvery: time.Hour,
		OnProgress: func(p verify.Progress) {
			if p.Files != 3 {
				return
			}
			other, err := catalog.Open(f.dbPath)
			if err != nil {
				t.Error(err)
				return
			}
			t.Cleanup(func() { other.Close() })
			if holder, err = other.StartSnapshot(ctx, f.drive.ID, f.root, "none"); err != nil {
				t.Error(err)
				return
			}
			if err := holder.Add(catalog.Entry{Path: "held", Name: "held", Kind: "file"}); err != nil {
				t.Error(err)
			}
		}},
		// The scan finishes between the failed commit and the release.
		func() {
			if err := holder.Fail(errors.New("test scan released")); err != nil {
				t.Error(err)
			}
		})
	if err == nil || !strings.Contains(err.Error(), "marked interrupted") || run.Status != "interrupted" {
		t.Fatalf("released run: %v, %#v", err, run)
	}
	stored, err := f.c.GetVerifyRun(ctx, run.ID)
	if err != nil || stored.Status != "interrupted" || stored.FilesOK != 2 || stored.LastPath != f.files[1] {
		t.Fatalf("released run must keep only its committed batch: %#v, %v", stored, err)
	}
	// No 5-minute wait: the run resumes at once.
	resumed, err := f.verify(t, verify.Options{Resume: true})
	if err != nil || resumed.ID != run.ID || resumed.Status != "complete" || resumed.FilesOK != int64(len(f.files)) {
		t.Fatalf("resume after release: %v, %#v", err, resumed)
	}
}

func TestSecondProcessCannotVerifyTheSameDrive(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFixture(t)
	other, err := catalog.Open(f.dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	var startErr, resumeErr error
	run, err := f.verify(t, verify.Options{BatchFiles: 2, BatchEvery: time.Hour, OnProgress: func(p verify.Progress) {
		if p.Files == 3 {
			_, startErr = verify.Run(ctx, other, f.drive.ID, verify.Options{Mount: f.root})
			_, resumeErr = verify.Run(ctx, other, f.drive.ID, verify.Options{Mount: f.root, Resume: true})
		}
	}})
	if err != nil || run.Status != "complete" || run.FilesOK != int64(len(f.files)) {
		t.Fatalf("first process: %v, %#v", err, run)
	}
	if !errors.Is(startErr, catalog.ErrVerifyBusy) || !errors.Is(resumeErr, catalog.ErrVerifyBusy) {
		t.Fatalf("second process: start %v, resume %v", startErr, resumeErr)
	}
	if runs, err := f.c.ListVerifyRuns(ctx, f.drive.ID, 10); err != nil || len(runs) != 1 {
		t.Fatalf("the refused process created or changed runs: %#v, %v", runs, err)
	}
}

func TestHeartbeatStopsAProcessWhoseRunWasTakenOver(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFixture(t)
	other, err := catalog.Open(f.dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	// No batch save before the end, so only the heartbeat, written on the
	// first read of the next file, can notice the takeover that early.
	var seen int64
	run, err := f.verify(t, verify.Options{BatchFiles: 1000, BatchEvery: time.Hour, HeartbeatEvery: time.Nanosecond, OnProgress: func(p verify.Progress) {
		seen = p.Files
		if p.Files == 3 {
			abandoned := f.abandonLatestRun(t)
			if err := other.ResumeVerifyRun(ctx, abandoned.ID, "/elsewhere"); err != nil {
				t.Error(err)
			}
			// In real time the takeover is at least VerifyStaleAfter after
			// the owner's last write; here it may share its second.
			f.shiftHeartbeat(t, abandoned.ID, time.Second)
		}
	}})
	if err == nil || !strings.Contains(err.Error(), "finished or replaced by another verify process") || seen != 3 {
		t.Fatalf("taken-over process must stop on its next read, after 3 files; read %d: %v", seen, err)
	}
	stored, err := f.c.GetVerifyRun(ctx, run.ID)
	if err != nil || stored.Status != "running" || stored.MountPath != "/elsewhere" || stored.FilesOK != 0 || stored.Problems() != 0 {
		t.Fatalf("the former owner wrote over the new one: %#v, %v", stored, err)
	}
	if results := f.results(t, run.ID); len(results) != 0 {
		t.Fatalf("the lost heartbeat was recorded as a file problem: %#v", results)
	}
}

func TestProgressReportsTotalsAndResumedCounts(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFixture(t)
	var wantBytes int64
	for _, name := range f.files {
		wantBytes += int64(len("content of " + name))
	}
	cancelled, cancel := context.WithCancel(ctx)
	defer cancel()
	var last verify.Progress
	_, err := verify.Run(cancelled, f.c, f.drive.ID, verify.Options{Mount: f.root, BatchFiles: 1, OnProgress: func(p verify.Progress) {
		last = p
		if p.Files == 3 {
			cancel()
		}
	}})
	if !errors.Is(err, context.Canceled) || last.TotalFiles != int64(len(f.files)) || last.TotalBytes != wantBytes || last.PriorFiles != 0 {
		t.Fatalf("first invocation: %v, %#v", err, last)
	}
	firstBytes := last.Bytes
	var first verify.Progress
	run, err := f.verify(t, verify.Options{Resume: true, OnProgress: func(p verify.Progress) {
		if first.Files == 0 {
			first = p
		}
		last = p
	}})
	if err != nil || first.PriorFiles != 3 || first.PriorBytes != firstBytes || first.Files != 1 ||
		last.PriorFiles+last.Files != last.TotalFiles || last.PriorBytes+last.Bytes != run.BytesRead || run.BytesRead != wantBytes {
		t.Fatalf("resumed invocation: %v, first %#v, last %#v, run %#v", err, first, last, run)
	}
}
