// Package verify re-reads a mounted drive and compares every fully hashed file
// with its reference snapshot (bit-rot scrubbing). It detects; it never
// repairs, never writes to the drive, and never rewrites reference hashes.
package verify

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/CAOShurong/coldshelf/internal/catalog"
	"github.com/CAOShurong/coldshelf/internal/device"
	"github.com/CAOShurong/coldshelf/internal/scanner"
	"github.com/CAOShurong/coldshelf/internal/tapeorder"
	"github.com/CAOShurong/coldshelf/internal/throttle"
)

var (
	// ErrRefused reports that verification did not start; no run was created
	// or changed.
	ErrRefused = errors.New("verification refused")
	// ErrRootUnavailable reports that the mount disappeared or was replaced
	// while verifying (for example, the drive was unplugged).
	ErrRootUnavailable = errors.New("drive root unavailable")
)

// osArtefacts are top-level names that operating systems create on almost any
// volume; their presence says nothing about which drive is mounted.
var osArtefacts = map[string]bool{
	"lost+found": true, "system volume information": true, "$recycle.bin": true, "recycler": true,
	".trash": true, ".trashes": true, ".spotlight-v100": true, ".fseventsd": true,
	".ds_store": true, "desktop.ini": true, "thumbs.db": true,
}

func isOSArtefact(name string) bool {
	name = strings.ToLower(name)
	return osArtefacts[name] || strings.HasPrefix(name, ".trash-")
}

// Never open these: a FIFO blocks open(2) forever and devices can be endless.
// Not IsRegular: Windows reports some data files (compressed, cloud
// placeholders) as ModeIrregular, and those must still be verified.
const blockingTypes = os.ModeNamedPipe | os.ModeSocket | os.ModeDevice | os.ModeCharDevice

// Progress reports the files and bytes processed by this invocation, the
// run's committed counts when it started (non-zero after a resume), and the
// reference totals: every file, and the bytes of files with a full hash.
type Progress struct {
	Path       string `json:"path"`
	Files      int64  `json:"files"`
	Bytes      int64  `json:"bytes"`
	PriorFiles int64  `json:"prior_files"`
	PriorBytes int64  `json:"prior_bytes"`
	TotalFiles int64  `json:"total_files"`
	TotalBytes int64  `json:"total_bytes"`
}

type Options struct {
	Mount  string
	Resume bool
	// Order is the read order of a new run: "path" (default, BINARY path
	// order) or "tape" (LTFS position, see package tapeorder). A resume
	// reads in the run's own order; a different Order is refused.
	Order string
	// Progress is committed every BatchFiles files or BatchEvery, whichever
	// comes first; zero means 256 files and 2 seconds.
	BatchFiles int
	BatchEvery time.Duration
	// ForceIdentity verifies even if the mount's physical identity says it is
	// another drive. The top-level entries check still applies, and the
	// mount's identities are not recorded.
	ForceIdentity bool
	// Identify reads the mount's physical identity; nil means device.Identify.
	Identify func(mount string) ([]device.Identity, error)
	// MaxRate limits reads to this many bytes per second; zero is unlimited.
	MaxRate int64
	// HeartbeatEvery is how often the run's heartbeat is written while one
	// long file is read; zero means 30 seconds. It must stay well under
	// catalog.VerifyStaleAfter.
	HeartbeatEvery time.Duration
	// OnProgress, when set, is called after every processed file and about
	// once a second while a large file is read.
	OnProgress func(Progress)
}

type verifier struct {
	catalog   *catalog.Catalog
	options   Options
	mount     string
	rootInfo  os.FileInfo
	root      *os.Root
	run       catalog.VerifyRun // last committed state
	written   time.Time         // updated_at as this process last wrote it
	pending   catalog.VerifyCounts
	results   []catalog.VerifyResult
	files     int
	lastPath  string
	saved     time.Time
	progress  Progress
	limiter   *throttle.Limiter
	reading   int64 // bytes read so far of the file being hashed
	reported  time.Time
	heartbeat time.Time
	// driveID and identities are recorded after a complete, unforced run.
	driveID    string
	identities []device.Identity
	// beforeRelease is a test seam run before release tries to commit.
	beforeRelease func()
}

// Session is a verification that passed every check before reading and holds
// a running run. Call Run exactly once.
type Session struct{ v *verifier }

// Run returns the run as committed when the session started.
func (s *Session) Run() catalog.VerifyRun { return s.v.run }

// Verify reads the drive; see the package-level Run. A completed run that
// was not forced records the mount's physical identities, whoever started
// it (CLI or server).
func (s *Session) Verify(ctx context.Context) (catalog.VerifyRun, error) {
	defer s.v.root.Close()
	run, err := s.v.loop(ctx)
	if err == nil && !s.v.options.ForceIdentity {
		// ponytail: best effort; a busy catalog skips it and the next
		// successful scan or verify records the identities.
		_ = s.v.catalog.RecordIdentities(context.Background(), s.v.driveID, s.v.identities)
		if space, err := device.Capacity(s.v.options.Mount); err == nil {
			_ = s.v.catalog.RecordCapacity(context.Background(), s.v.driveID, space)
		}
	}
	return run, err
}

// Run verifies a drive. Without Resume it starts a new run against the drive's
// latest complete snapshot; with Resume it continues the drive's latest run,
// if it is running or interrupted, from its last committed path, against that
// run's own reference snapshot. The returned run is the last committed state. Run
// returns nil only when the run completed; a completed run can still contain
// problems (see VerifyCounts.Problems).
func Run(ctx context.Context, c *catalog.Catalog, driveID string, options Options) (catalog.VerifyRun, error) {
	session, err := Start(ctx, c, driveID, options)
	if err != nil {
		return catalog.VerifyRun{}, err
	}
	return session.Verify(ctx)
}

// Start runs every check that must pass before anything is read (mount,
// reference hashes, drive match, no other live verify of the drive) and
// creates or resumes the run. Errors wrap ErrRefused, or catalog.ErrVerifyBusy
// when another process is verifying the drive; then no run was created or
// changed.
func Start(ctx context.Context, c *catalog.Catalog, driveID string, options Options) (*Session, error) {
	if options.BatchFiles <= 0 {
		options.BatchFiles = 256
	}
	if options.BatchEvery <= 0 {
		options.BatchEvery = 2 * time.Second
	}
	drive, err := c.GetDrive(ctx, driveID)
	if err != nil {
		return nil, err
	}
	mount, err := filepath.Abs(options.Mount)
	if err != nil {
		return nil, fmt.Errorf("%w: resolve mount: %w", ErrRefused, err)
	}
	rootInfo, err := os.Stat(mount)
	if err != nil {
		return nil, fmt.Errorf("%w: open mount: %w", ErrRefused, err)
	}
	if !rootInfo.IsDir() {
		return nil, fmt.Errorf("%w: %s is not a directory or mounted volume", ErrRefused, mount)
	}
	// Windows loads file IDs lazily; load the root's now so a directory later
	// mounted at the same path cannot match it.
	os.SameFile(rootInfo, rootInfo)
	// os.Root confines every lookup to the mount: a catalog path or a symlink
	// on the drive can never make verify read outside it.
	root, err := os.OpenRoot(mount)
	if err != nil {
		return nil, fmt.Errorf("%w: open mount: %w", ErrRefused, err)
	}
	started := false
	defer func() {
		if !started {
			root.Close()
		}
	}()

	var run catalog.VerifyRun
	order := cmp.Or(options.Order, tapeorder.Path)
	if options.Resume {
		if run, err = c.ResumableVerifyRun(ctx, drive.ID); err != nil {
			return nil, fmt.Errorf("%w: %w", ErrRefused, err)
		}
		if options.Order != "" && options.Order != run.ReadOrder {
			return nil, fmt.Errorf("%w: run %d reads in %s order; resume it without --order or with --order %s", ErrRefused, run.ID, run.ReadOrder, run.ReadOrder)
		}
		order = run.ReadOrder
	} else {
		if drive.LatestSnapshotID == nil {
			return nil, fmt.Errorf("%w: drive %s has no complete snapshot; scan it with --hash full first", ErrRefused, drive.Name)
		}
		run.SnapshotID = *drive.LatestSnapshotID
	}
	if err := tapeorder.Check(order); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrRefused, err)
	}
	if hashed, err := c.HasFullHashes(ctx, run.SnapshotID); err != nil {
		return nil, err
	} else if !hashed {
		return nil, fmt.Errorf("%w: snapshot %d of drive %s has no full SHA-256 hashes, so nothing can be verified; rescan it with --hash full, or import it with --trust-full-hashes",
			ErrRefused, run.SnapshotID, drive.Name)
	}
	identities, err := CheckDrive(ctx, c, drive, run.SnapshotID, mount, root, options.Identify, options.ForceIdentity)
	if err != nil {
		return nil, err
	}
	if options.Resume {
		if err := c.ResumeVerifyRun(ctx, run.ID, mount); err != nil {
			return nil, fmt.Errorf("%w: %w", ErrRefused, err)
		}
		if run, err = c.GetVerifyRun(ctx, run.ID); err != nil {
			return nil, err
		}
	} else if run, err = c.StartVerifyRunInOrder(ctx, drive.ID, run.SnapshotID, mount, order); err != nil {
		return nil, err
	}
	if options.HeartbeatEvery <= 0 {
		options.HeartbeatEvery = 30 * time.Second
	}
	now := time.Now()
	v := &verifier{catalog: c, options: options, mount: mount, rootInfo: rootInfo, root: root,
		run: run, written: run.UpdatedAt, lastPath: run.LastPath, saved: now, heartbeat: now,
		limiter: throttle.New(options.MaxRate), driveID: drive.ID, identities: identities}
	v.progress.PriorFiles = run.FilesOK + run.Problems() + run.FilesUnhashed
	v.progress.PriorBytes = run.BytesRead
	started = true
	return &Session{v}, nil
}

// CheckDrive refuses (ErrRefused), before anything is read, a mount whose
// physical identity says it is another drive (unless force) or on which most
// of the snapshot's top-level entries are absent. Physical identity can only
// refuse or add confidence: the content check runs even after a match
// (defense in depth). identify nil means device.Identify; it returns the
// mount's identities, read best effort.
func CheckDrive(ctx context.Context, c *catalog.Catalog, drive catalog.Drive, snapshotID int64, mount string, root *os.Root,
	identify func(string) ([]device.Identity, error), force bool) ([]device.Identity, error) {
	if identify == nil {
		identify = device.Identify
	}
	identities, _ := identify(mount) // best effort: unreadable means unknown
	check, err := c.CheckIdentity(ctx, drive.ID, identities)
	if err != nil {
		return nil, err
	}
	if err := check.Err(drive.Name, mount); err != nil && !force {
		return nil, fmt.Errorf("%w: %w", ErrRefused, err)
	}
	if err := LooksLikeDrive(ctx, c, root, snapshotID, drive.Name, mount); err != nil {
		return nil, err
	}
	return identities, nil
}

// CheckContent runs the top-level-entries check of verify against the
// drive's latest complete snapshot: it reads only names at the top of the
// mount, never file contents, and returns an ErrRefused error when the mount
// does not look like the drive.
func CheckContent(ctx context.Context, c *catalog.Catalog, driveID, mount string) error {
	drive, err := c.GetDrive(ctx, driveID)
	if err != nil {
		return err
	}
	if drive.LatestSnapshotID == nil {
		return fmt.Errorf("%w: drive %s has no complete snapshot to compare with", ErrRefused, drive.Name)
	}
	root, err := os.OpenRoot(mount)
	if err != nil {
		return fmt.Errorf("%w: open mount: %w", ErrRefused, err)
	}
	defer root.Close()
	return LooksLikeDrive(ctx, c, root, *drive.LatestSnapshotID, drive.Name, mount)
}

// LooksLikeDrive refuses (ErrRefused), before anything is read or recorded, a mount on
// which fewer than half of the reference snapshot's top-level entries exist.
// OS artefacts (lost+found, recycle bins, ...) exist on almost every volume, so
// they only count when the snapshot has nothing else at the top level.
func LooksLikeDrive(ctx context.Context, c *catalog.Catalog, root *os.Root, snapshotID int64, driveName, mount string) error {
	// ponytail: samples the first 1000 top-level entries.
	entries, err := c.ListEntries(ctx, snapshotID, "", 1000, 0)
	if err != nil {
		return err
	}
	var expected, artefacts []string
	for _, entry := range entries {
		if isOSArtefact(entry.Name) {
			artefacts = append(artefacts, entry.Path)
		} else {
			expected = append(expected, entry.Path)
		}
	}
	if len(expected) == 0 {
		expected = artefacts
	}
	var absent []string
	for _, path := range expected {
		name := filepath.FromSlash(path)
		if !filepath.IsLocal(name) {
			absent = append(absent, path)
		} else if _, err := root.Lstat(name); err != nil {
			absent = append(absent, path)
		}
	}
	if len(expected) > 0 && 2*len(absent) <= len(expected) {
		return nil
	}
	return fmt.Errorf("%w: %s does not look like drive %s: %d of its %d top-level entries are absent there (%s)",
		ErrRefused, mount, driveName, len(absent), len(expected), strings.Join(absent[:min(len(absent), 5)], ", "))
}

func (v *verifier) loop(ctx context.Context) (catalog.VerifyRun, error) {
	pager := tapeorder.NewPager(v.run.ReadOrder, v.mount, v.run.LastPath, v.progress.PriorFiles, nil, v.tick,
		func(after string, limit int) ([]catalog.Entry, error) {
			return v.catalog.VerifyFiles(context.Background(), v.run.SnapshotID, after, limit)
		})
	// Totals only feed progress reports; a failed count leaves them at zero.
	v.progress.TotalFiles, v.progress.TotalBytes, _ = v.catalog.VerifyTotals(context.Background(), v.run.SnapshotID)
	for {
		// The catalog read uses its own context: a cancellation is handled
		// per file so that finished files are still committed.
		page, err := pager.Next(ctx)
		switch {
		case err == nil:
		case ctx.Err() != nil:
			return v.finish("interrupted", ctx.Err())
		case errors.Is(err, tapeorder.ErrOrderChanged):
			return v.fail(err)
		default:
			return v.run, v.saveError(err)
		}
		if len(page) == 0 {
			// Backstop: a tape-order run completes only if it dealt with
			// every file of its sorted list.
			if pager.Total >= 0 && v.progress.PriorFiles+v.progress.Files != pager.Total {
				return v.fail(tapeorder.ErrOrderChanged)
			}
			return v.finish("complete", nil)
		}
		for _, entry := range page {
			if ctx.Err() != nil {
				return v.finish("interrupted", ctx.Err())
			}
			result, counts, err := v.check(ctx, entry)
			if errors.Is(err, catalog.ErrVerifyRunNotRunning) {
				return v.run, v.saveError(err) // a heartbeat found another owner
			}
			if err != nil {
				if ctx.Err() != nil {
					return v.finish("interrupted", ctx.Err())
				}
				return v.rootLost(err)
			}
			v.pending.Add(counts)
			if result != nil {
				v.results = append(v.results, *result)
			}
			v.files++
			v.lastPath = entry.Path
			v.progress.Path, v.progress.Files, v.progress.Bytes = entry.Path, v.progress.Files+1, v.progress.Bytes+counts.BytesRead
			if v.options.OnProgress != nil {
				v.options.OnProgress(v.progress)
			}
			if v.files >= v.options.BatchFiles || time.Since(v.saved) >= v.options.BatchEvery {
				if err := v.save("running", ""); err != nil {
					return v.run, err
				}
			}
		}
	}
}

// check classifies one reference file. It returns an error only when the
// context was cancelled or the mount itself is gone; then the file does not
// count.
func (v *verifier) check(ctx context.Context, entry catalog.Entry) (*catalog.VerifyResult, catalog.VerifyCounts, error) {
	var counts catalog.VerifyCounts
	if !strings.HasPrefix(entry.Hash, "sha256:") {
		counts.FilesUnhashed = 1 // cannot be verified; never read
		return nil, counts, nil
	}
	result := &catalog.VerifyResult{Path: entry.Path, ExpectedHash: entry.Hash, ExpectedSize: entry.Size}
	if !entry.ModifiedAt.IsZero() {
		result.ExpectedMtime = entry.ModifiedAt.Unix()
	}
	// problem records a non-OK outcome. Missing and unreadable files are only
	// trusted while the mount is intact: an unplugged drive makes every file
	// look missing or unreadable.
	problem := func(outcome, message string) (*catalog.VerifyResult, catalog.VerifyCounts, error) {
		if outcome == "missing" || outcome == "unreadable" {
			if err := v.checkRoot(); err != nil {
				return nil, counts, err
			}
		}
		result.Outcome, result.Message = outcome, message
		switch outcome {
		case "corrupt":
			counts.FilesCorrupt = 1
		case "modified":
			counts.FilesModified = 1
		case "missing":
			counts.FilesMissing = 1
		case "unreadable":
			counts.FilesUnreadable = 1
		}
		return result, counts, nil
	}

	name := filepath.FromSlash(entry.Path)
	if !filepath.IsLocal(name) {
		return problem("unreadable", "catalog path is not inside the mount")
	}
	info, err := v.root.Lstat(name)
	if errors.Is(err, fs.ErrNotExist) {
		return problem("missing", "")
	}
	if err != nil {
		return problem("unreadable", err.Error())
	}
	size, mtime := info.Size(), info.ModTime().Unix()
	result.ActualSize, result.ActualMtime = &size, &mtime
	switch mode := info.Mode(); {
	case mode.IsDir():
		return problem("modified", "now a directory")
	case mode&os.ModeSymlink != 0:
		return problem("modified", "now a symbolic link")
	case mode&blockingTypes != 0:
		return problem("modified", "now a pipe, socket or device; not opened")
	}
	file, err := OpenReadOnly(v.root, name)
	if err != nil {
		return problem("unreadable", err.Error())
	}
	hash, read, err := scanner.FullHash(ctx, &fileReader{ctx: ctx, v: v, r: throttle.Reader(ctx, file, v.limiter)})
	file.Close()
	v.reading = 0
	if err != nil {
		if ctx.Err() != nil {
			return nil, counts, ctx.Err()
		}
		if errors.Is(err, catalog.ErrVerifyRunNotRunning) {
			return nil, counts, err
		}
		counts.BytesRead = read
		return problem("unreadable", err.Error())
	}
	counts.BytesRead = read
	result.ActualHash = hash
	// The content decides. A changed size is an edit; the same size with a
	// different hash is corruption only if the mtime did not move. The same
	// size and hash is OK whatever the mtime: FAT and cross-OS copies shift
	// mtimes by whole hours, and those must not bury real corruption.
	switch {
	case size != entry.Size:
		return problem("modified", "")
	case hash == entry.Hash:
		counts.FilesOK = 1
		return nil, counts, nil
	case mtime == result.ExpectedMtime:
		return problem("corrupt", "")
	default:
		return problem("modified", "")
	}
}

// fileReader keeps a long read observable: it reports progress and writes
// the run's heartbeat between chunks, so another process can tell this run
// is alive while one huge file is hashed.
type fileReader struct {
	ctx context.Context
	v   *verifier
	r   io.Reader
}

func (f *fileReader) Read(p []byte) (int, error) {
	n, err := f.r.Read(p)
	if n > 0 {
		f.v.reading += int64(n)
		if tickErr := f.v.tick(); tickErr != nil {
			return n, tickErr
		}
	}
	return n, err
}

func (v *verifier) tick() error {
	now := time.Now()
	if now.Sub(v.heartbeat) >= v.options.HeartbeatEvery {
		v.heartbeat = now
		written, err := v.catalog.HeartbeatVerifyRun(context.Background(), v.run.ID, v.written)
		if errors.Is(err, catalog.ErrVerifyRunNotRunning) {
			return err
		}
		// Any other failure (a busy catalog) is retried at the next beat;
		// the next batch save reports it if it persists.
		v.written = written
	}
	if v.options.OnProgress != nil && now.Sub(v.reported) >= time.Second {
		v.reported = now
		progress := v.progress
		progress.Bytes += v.reading
		v.options.OnProgress(progress)
	}
	return nil
}

func (v *verifier) checkRoot() error { return CheckRoot(v.mount, v.rootInfo, v.root) }

// CheckRoot verifies the mount is still the same, readable directory, both
// by path and through the os.Root handle that every read goes through.
// rootInfo is the mount's os.Stat when the run started.
func CheckRoot(mount string, rootInfo os.FileInfo, root *os.Root) error {
	byPath, err := os.Stat(mount)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrRootUnavailable, err)
	}
	byHandle, err := root.Stat(".")
	if err != nil {
		return fmt.Errorf("%w: %w", ErrRootUnavailable, err)
	}
	if !os.SameFile(rootInfo, byPath) || !os.SameFile(rootInfo, byHandle) {
		return fmt.Errorf("%w: %s now refers to a different directory", ErrRootUnavailable, mount)
	}
	for _, open := range []func() (*os.File, error){
		func() (*os.File, error) { return os.Open(mount) },
		func() (*os.File, error) { return root.Open(".") },
	} {
		dir, err := open()
		if err != nil {
			return fmt.Errorf("%w: %w", ErrRootUnavailable, err)
		}
		_, err = dir.ReadDir(1)
		dir.Close()
		if err != nil && !errors.Is(err, io.EOF) {
			return fmt.Errorf("%w: %w", ErrRootUnavailable, err)
		}
	}
	return nil
}

// save commits the pending batch with the given status in one transaction.
// The mount is checked first: results gathered while it vanished are never
// recorded. If the commit fails (for example, a scan holds the catalog's
// write lock), the run keeps its last committed state and can be resumed.
func (v *verifier) save(status, failure string) error {
	if err := v.checkRoot(); err != nil {
		_, lostErr := v.rootLost(err)
		return lostErr
	}
	next := v.run
	next.VerifyCounts.Add(v.pending)
	next.LastPath, next.Status, next.Failure = v.lastPath, status, failure
	stamp(&next)
	if err := v.catalog.SaveVerifyProgress(context.Background(), v.written, next, v.results); err != nil {
		return v.saveError(err)
	}
	v.run = next
	v.written, v.heartbeat = next.UpdatedAt, time.Now()
	v.pending, v.results, v.files, v.saved = catalog.VerifyCounts{}, nil, 0, v.heartbeat
	return nil
}

// saveError explains a failed commit. Unless another process owns the run
// now, it first releases the run, so a resume does not have to wait for the
// heartbeat to go stale.
func (v *verifier) saveError(err error) error {
	if errors.Is(err, catalog.ErrVerifyRunNotRunning) {
		return fmt.Errorf("run %d was finished or replaced by another verify process; this process stopped without changing it", v.run.ID)
	}
	if v.release(err) {
		return fmt.Errorf("%w; run %d was marked interrupted at its last committed file, resume with --resume", err, v.run.ID)
	}
	return fmt.Errorf("%w; run %d keeps its last committed state but could not be released, so no verify can take the drive for up to %s; then resume with --resume",
		err, v.run.ID, catalog.VerifyStaleAfter)
}

// release marks the last committed state interrupted, retrying once: a
// commit usually fails because another writer (a scan) holds the catalog.
func (v *verifier) release(cause error) bool {
	if v.beforeRelease != nil {
		v.beforeRelease()
	}
	stopped := v.run
	stopped.Status, stopped.Failure = "interrupted", cause.Error()
	for attempt := range 2 {
		if attempt > 0 {
			time.Sleep(time.Second)
		}
		stamp(&stopped)
		err := v.catalog.SaveVerifyProgress(context.Background(), v.written, stopped, nil)
		if err == nil {
			v.run, v.written = stopped, stopped.UpdatedAt
			return true
		}
		if errors.Is(err, catalog.ErrVerifyRunNotRunning) {
			return false
		}
	}
	return false
}

// rootLost discards the uncommitted batch, whose missing or unreadable
// results may only reflect the lost mount, and marks the run interrupted:
// every committed batch is still valid, so the run resumes once the drive is
// back (the mount check runs again before resuming).
func (v *verifier) rootLost(cause error) (catalog.VerifyRun, error) {
	stopped := v.run
	stopped.Status, stopped.Failure = "interrupted", cause.Error()
	stamp(&stopped)
	if err := v.catalog.SaveVerifyProgress(context.Background(), v.written, stopped, nil); err != nil {
		return v.run, errors.Join(cause, v.saveError(err))
	}
	v.run, v.written = stopped, stopped.UpdatedAt
	return v.run, fmt.Errorf("verification interrupted (%w); reconnect the drive and resume with --resume", cause)
}

// stamp sets the timestamps a save records; only complete is final.
func stamp(run *catalog.VerifyRun) {
	run.UpdatedAt = time.Now().UTC().Truncate(time.Second)
	if run.Status == "complete" {
		run.CompletedAt = run.UpdatedAt
	}
}

// fail commits the last batch and ends the run failed: it cannot be
// resumed, so it never completes with files it did not read.
func (v *verifier) fail(cause error) (catalog.VerifyRun, error) {
	if err := v.save("failed", cause.Error()); err != nil {
		return v.run, err
	}
	return v.run, fmt.Errorf("verification failed: %w", cause)
}

// finish commits the last batch as complete, or as interrupted after a
// cancellation, keeping every fully processed file.
func (v *verifier) finish(status string, cause error) (catalog.VerifyRun, error) {
	failure := ""
	if cause != nil {
		failure = cause.Error()
	}
	if err := v.save(status, failure); err != nil {
		return v.run, err
	}
	if status == "interrupted" {
		return v.run, fmt.Errorf("verification interrupted (%w); resume with --resume", cause)
	}
	return v.run, nil
}
