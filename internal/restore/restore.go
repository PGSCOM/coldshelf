// Package restore copies the files of a drive's cataloged snapshot from the
// mounted drive into a destination on another filesystem, and checks every
// copy against the catalog's SHA-256 before it appears under its final name.
// It never writes to the drive, and never replaces, renames or deletes an
// existing destination file: anything already there is compared and left
// untouched.
package restore

import (
	"cmp"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/CAOShurong/coldshelf/internal/catalog"
	"github.com/CAOShurong/coldshelf/internal/device"
	"github.com/CAOShurong/coldshelf/internal/scanner"
	"github.com/CAOShurong/coldshelf/internal/tapeorder"
	"github.com/CAOShurong/coldshelf/internal/throttle"
	"github.com/CAOShurong/coldshelf/internal/verify"
)

// ErrRefused reports that the restore did not start; no run was created or
// changed and nothing was written.
var ErrRefused = errors.New("restore refused")

// TempPrefix starts the name of every file restore writes before it is
// verified and published. Only a hard crash can leave one behind, never at a
// final path; it is safe to delete.
const TempPrefix = ".coldshelf-restore-"

// Never open these: a FIFO blocks open(2) forever and devices can be endless.
const blockingTypes = os.ModeNamedPipe | os.ModeSocket | os.ModeDevice | os.ModeCharDevice

// Progress reports the files and bytes processed by this invocation, the
// run's committed counts when it started (non-zero after a resume), and the
// totals of the selection in the catalog.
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
	Mount string
	Dest  string
	// Prefixes are catalog paths relative to the drive root (files or
	// directories); empty restores the whole snapshot.
	Prefixes []string
	// AllowUnhashed copies files without a full SHA-256 and reports them
	// unverified; otherwise they are refused.
	AllowUnhashed bool
	// Resume continues the drive's latest run with its own snapshot,
	// selection and destination (Dest must name the same directory).
	Resume bool
	// Order is the read order of a new run: "path" (default) or "tape"
	// (LTFS position, see package tapeorder). A resume reads in the run's
	// own order; a different Order is refused.
	Order         string
	ForceIdentity bool
	// Identify reads the mount's physical identity; nil means device.Identify.
	Identify func(mount string) ([]device.Identity, error)
	// MaxRate limits reads from the drive to this many bytes per second;
	// zero is unlimited.
	MaxRate int64
	// Progress is committed every BatchFiles files or BatchEvery, whichever
	// comes first; zero means 256 files and 2 seconds.
	BatchFiles int
	BatchEvery time.Duration
	// HeartbeatEvery is how often the run's heartbeat is written while one
	// long file is copied; zero means 30 seconds.
	HeartbeatEvery time.Duration
	OnProgress     func(Progress)

	// Test seams. deviceOf nil means the filesystem's device ID;
	// beforePublish runs after a copy is verified and synced, before it gets
	// its final name.
	deviceOf      func(path string) (uint64, error)
	beforePublish func(temp, final string) error
}

type restorer struct {
	catalog   *catalog.Catalog
	options   Options
	mount     string
	rootInfo  os.FileInfo
	src       *os.Root
	dest      string
	destRoot  *os.Root
	destDev   uint64
	selection map[string]bool
	dirs      map[string]bool // destination directories checked in this process
	run       catalog.RestoreRun
	written   time.Time
	pending   catalog.RestoreCounts
	items     []catalog.RestoreItem
	files     int
	lastPath  string
	saved     time.Time
	heartbeat time.Time
	reported  time.Time
	progress  Progress
	limiter   *throttle.Limiter
	reading   int64
}

// Run restores a drive. Without Resume it starts a new run from the drive's
// latest complete snapshot; with Resume it continues the drive's latest run,
// if running (abandoned) or interrupted, after its last committed path. The
// returned run is the last committed state; its ID is 0 when the restore was
// refused. Run returns nil only when the run completed; a completed run can
// still contain problems (see RestoreCounts.Problems).
func Run(ctx context.Context, c *catalog.Catalog, driveID string, options Options) (catalog.RestoreRun, error) {
	r, err := start(ctx, c, driveID, options)
	if err != nil {
		return catalog.RestoreRun{}, err
	}
	defer r.src.Close()
	defer r.destRoot.Close()
	return r.loop(ctx)
}

func refused(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrRefused, fmt.Sprintf(format, args...))
}

// start runs every check before anything is written: mount, selection,
// destination placement, drive identity and content, and the run lock.
func start(ctx context.Context, c *catalog.Catalog, driveID string, options Options) (*restorer, error) {
	if options.BatchFiles <= 0 {
		options.BatchFiles = 256
	}
	if options.BatchEvery <= 0 {
		options.BatchEvery = 2 * time.Second
	}
	if options.HeartbeatEvery <= 0 {
		options.HeartbeatEvery = 30 * time.Second
	}
	if options.deviceOf == nil {
		options.deviceOf = deviceOf
	}
	drive, err := c.GetDrive(ctx, driveID)
	if err != nil {
		return nil, err
	}
	mount, err := filepath.Abs(options.Mount)
	if err != nil {
		return nil, refused("resolve mount: %v", err)
	}
	rootInfo, err := os.Stat(mount)
	if err != nil {
		return nil, refused("open mount: %v", err)
	}
	if !rootInfo.IsDir() {
		return nil, refused("%s is not a directory or mounted volume", mount)
	}
	os.SameFile(rootInfo, rootInfo) // load Windows file IDs now, as verify does
	src, err := os.OpenRoot(mount)
	if err != nil {
		return nil, refused("open mount: %v", err)
	}
	r := &restorer{catalog: c, options: options, mount: mount, rootInfo: rootInfo, src: src, dirs: map[string]bool{}}
	started := false
	defer func() {
		if !started {
			src.Close()
			if r.destRoot != nil {
				r.destRoot.Close()
			}
		}
	}()

	var run catalog.RestoreRun
	if options.Resume {
		if len(options.Prefixes) > 0 || options.AllowUnhashed {
			return nil, refused("--resume continues the run's own selection; do not pass --prefix, --files-from or --allow-unhashed")
		}
		if run, err = c.ResumableRestoreRun(ctx, drive.ID); err != nil {
			return nil, refused("%v", err)
		}
		if options.Order != "" && options.Order != run.ReadOrder {
			return nil, refused("run %d reads in %s order; resume it without --order or with --order %s", run.ID, run.ReadOrder, run.ReadOrder)
		}
	} else {
		if drive.LatestSnapshotID == nil {
			return nil, refused("drive %s has no complete snapshot; scan it with --hash full first", drive.Name)
		}
		prefixes, err := normalize(options.Prefixes)
		if err != nil {
			return nil, err
		}
		run = catalog.RestoreRun{DriveID: drive.ID, SnapshotID: *drive.LatestSnapshotID, Selection: prefixes, AllowUnhashed: options.AllowUnhashed,
			ReadOrder: cmp.Or(options.Order, tapeorder.Path)}
		if missing, err := c.MissingPaths(ctx, run.SnapshotID, prefixes); err != nil {
			return nil, err
		} else if len(missing) > 0 {
			return nil, refused("%d path(s) are not in snapshot %d of drive %s: %s", len(missing), run.SnapshotID, drive.Name,
				strings.Join(missing[:min(len(missing), 5)], ", "))
		}
	}
	if err := tapeorder.Check(run.ReadOrder); err != nil {
		return nil, refused("%v", err)
	}
	r.selection = make(map[string]bool, len(run.Selection))
	for _, prefix := range run.Selection {
		r.selection[prefix] = true
	}
	dest, destDev, err := checkDest(options.Dest, mount, options.deviceOf)
	if err != nil {
		return nil, err
	}
	if err := notSourceView(ctx, c, drive, run.SnapshotID, dest, destDev, rootInfo, options.deviceOf); err != nil {
		return nil, err
	}
	if options.Resume && dest != run.DestPath {
		return nil, refused("run %d restores into %s, not %s; pass --dest %s to resume it", run.ID, run.DestPath, dest, run.DestPath)
	}
	if _, err := verify.CheckDrive(ctx, c, drive, run.SnapshotID, mount, src, options.Identify, options.ForceIdentity); err != nil {
		if errors.Is(err, verify.ErrRefused) {
			return nil, refused("%s", strings.TrimPrefix(err.Error(), verify.ErrRefused.Error()+": "))
		}
		return nil, err
	}

	if r.destRoot, err = os.OpenRoot(dest); err != nil {
		return nil, refused("open destination: %v", err)
	}
	r.dest, r.destDev = dest, destDev

	if options.Resume {
		if err := c.ResumeRestoreRun(ctx, run.ID, mount); err != nil {
			if errors.Is(err, catalog.ErrRestoreBusy) || errors.Is(err, catalog.ErrCatalogBusy) {
				return nil, err
			}
			return nil, refused("%v", err)
		}
		if run, err = c.GetRestoreRun(ctx, run.ID); err != nil {
			return nil, err
		}
	} else {
		run.MountPath, run.DestPath = mount, dest
		if run, err = c.StartRestoreRun(ctx, run); err != nil {
			return nil, err
		}
	}
	now := time.Now()
	r.run, r.written, r.lastPath = run, run.UpdatedAt, run.LastPath
	r.saved, r.heartbeat = now, now
	r.limiter = throttle.New(options.MaxRate)
	r.progress.PriorFiles, r.progress.PriorBytes = run.Files(), run.BytesWritten
	started = true
	return r, nil
}

// LeftoverTemps lists up to limit temporary files under dest that a hard
// crash (power loss, kill -9) left behind, and how many there are. It never
// follows symbolic links and never deletes anything.
func LeftoverTemps(dest string, limit int) ([]string, int) {
	var found []string
	count := 0
	_ = filepath.WalkDir(dest, func(path string, entry fs.DirEntry, err error) error {
		if err == nil && !entry.IsDir() && strings.HasPrefix(entry.Name(), TempPrefix) {
			if count++; len(found) < limit {
				found = append(found, path)
			}
		}
		return nil
	})
	return found, count
}

// normalize turns user prefixes into catalog paths ('/' separators, relative
// to the drive root), removes duplicates and prefixes inside other prefixes,
// and sorts them.
func normalize(prefixes []string) ([]string, error) {
	set := make(map[string]bool, len(prefixes))
	for _, raw := range prefixes {
		p := path.Clean(strings.Trim(filepath.ToSlash(raw), "/"))
		if p == "." || !filepath.IsLocal(filepath.FromSlash(p)) {
			return nil, refused("invalid path %q: give a file or directory relative to the drive root", raw)
		}
		set[p] = true
	}
	out := make([]string, 0, len(set))
	for p := range set {
		if !insideAny(set, p) {
			out = append(out, p)
		}
	}
	slices.Sort(out)
	return out, nil
}

// insideAny reports whether a proper ancestor of p is in set.
func insideAny(set map[string]bool, p string) bool {
	for {
		i := strings.LastIndexByte(p, '/')
		if i < 0 {
			return false
		}
		if p = p[:i]; set[p] {
			return true
		}
	}
}

func (r *restorer) selected(p string) bool {
	return len(r.selection) == 0 || r.selection[p] || insideAny(r.selection, p)
}

// checkDest resolves dest, which must already exist (restore never creates
// it, so a destination drive that is not mounted is not mistaken for its
// empty mount point), and refuses it when it is inside the source mount,
// contains it, or is on the same filesystem device. It returns the resolved
// destination and its device.
func checkDest(dest, mount string, deviceOf func(string) (uint64, error)) (string, uint64, error) {
	if strings.TrimSpace(dest) == "" {
		return "", 0, refused("--dest is required")
	}
	resolved, err := filepath.EvalSymlinks(dest)
	if err == nil {
		resolved, err = filepath.Abs(resolved)
	}
	if err != nil {
		return "", 0, refused("destination %s must be an existing directory (restore never creates it): %v", dest, err)
	}
	if info, err := os.Stat(resolved); err != nil || !info.IsDir() {
		return "", 0, refused("destination %s is not a directory", dest)
	}
	realMount, err := filepath.EvalSymlinks(mount)
	if err != nil {
		return "", 0, refused("resolve mount: %v", err)
	}
	if within(resolved, realMount) {
		return "", 0, refused("destination %s is inside the source mount %s; restore to another drive", resolved, realMount)
	}
	if within(realMount, resolved) {
		return "", 0, refused("destination %s contains the source mount %s; choose a directory outside it", resolved, realMount)
	}
	srcDev, err := deviceOf(realMount)
	if err != nil {
		return "", 0, refused("cannot tell which filesystem holds %s: %v", realMount, err)
	}
	destDev, err := deviceOf(resolved)
	if err != nil {
		return "", 0, refused("cannot tell which filesystem holds %s: %v", resolved, err)
	}
	if srcDev == destDev {
		return "", 0, refused("destination %s is on the same filesystem as the source mount %s; restore to another drive", resolved, realMount)
	}
	return resolved, destDev, nil
}

// notSourceView refuses a destination that is, or sits below, another view
// of the source drive with its own device number (a FUSE, network or pooled
// mount of it): the destination and each ancestor up to its filesystem's
// mount point must be neither the source root nor look like the drive (the
// top-level check verify uses). Earlier restore destinations of the drive
// look like it by design and are allowed. Nothing is written to find out.
func notSourceView(ctx context.Context, c *catalog.Catalog, drive catalog.Drive, snapshotID int64, dest string, destDev uint64,
	rootInfo os.FileInfo, deviceOf func(string) (uint64, error)) error {
	for dir := dest; ; {
		if info, err := os.Stat(dir); err == nil && os.SameFile(info, rootInfo) {
			return refused("%s is the source drive itself", dir)
		}
		known, err := c.IsRestoreDest(ctx, drive.ID, dir)
		if err != nil {
			return err
		}
		if root, err := os.OpenRoot(dir); err == nil && !known {
			err = verify.LooksLikeDrive(ctx, c, root, snapshotID, drive.Name, dir)
			root.Close()
			if err == nil {
				return refused("%s looks like drive %s itself (another view of it, such as a FUSE, network or pooled mount?); restore to a directory on another drive", dir, drive.Name)
			}
			if !errors.Is(err, verify.ErrRefused) {
				return err
			}
		} else if err == nil {
			root.Close()
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return nil
		}
		if dev, err := deviceOf(parent); err != nil || dev != destDev {
			return nil // dir is the destination filesystem's mount point
		}
		dir = parent
	}
}

// within reports whether child is parent or inside it.
func within(child, parent string) bool {
	rel, err := filepath.Rel(parent, child)
	return err == nil && (rel == "." || filepath.IsLocal(rel))
}

func (r *restorer) loop(ctx context.Context) (catalog.RestoreRun, error) {
	// Totals only feed progress reports; a failed count leaves them at zero.
	r.progress.TotalFiles, r.progress.TotalBytes, _ = r.catalog.RestoreTotals(context.Background(), r.run.SnapshotID, r.run.Selection)
	// ponytail: pages through every file of the snapshot and filters the
	// selection here; per-prefix range queries if huge drives make it slow.
	pager := tapeorder.NewPager(r.run.ReadOrder, r.mount, r.run.LastPath, r.progress.PriorFiles, r.selected, r.tick,
		func(after string, limit int) ([]catalog.Entry, error) {
			return r.catalog.RestoreEntries(context.Background(), r.run.SnapshotID, after, limit)
		})
	for {
		page, err := pager.Next(ctx)
		switch {
		case err == nil:
		case ctx.Err() != nil:
			return r.finish("interrupted", ctx.Err())
		case errors.Is(err, tapeorder.ErrOrderChanged):
			return r.fail(err)
		default:
			return r.run, r.saveError(err)
		}
		if len(page) == 0 {
			// Backstop: a tape-order run completes only if it dealt with
			// every selected file of its sorted list.
			if pager.Total >= 0 && r.progress.PriorFiles+r.progress.Files != pager.Total {
				return r.fail(tapeorder.ErrOrderChanged)
			}
			return r.finish("complete", nil)
		}
		for _, entry := range page {
			if ctx.Err() != nil {
				return r.finish("interrupted", ctx.Err())
			}
			if !r.selected(entry.Path) {
				r.lastPath = entry.Path
				continue
			}
			item, counts, err := r.restore(ctx, entry)
			switch {
			case err == nil:
			case errors.Is(err, catalog.ErrRestoreRunNotRunning):
				return r.run, r.saveError(err) // a heartbeat found another owner
			case ctx.Err() != nil:
				return r.finish("interrupted", ctx.Err())
			case errors.Is(err, verify.ErrRootUnavailable):
				return r.rootLost(err)
			default:
				// The destination failed (full, unplugged, read-only). Every
				// file before this one is published and committed below.
				return r.finish("interrupted", err)
			}
			r.pending.Add(counts)
			if item != nil {
				r.items = append(r.items, *item)
			}
			r.files++
			r.lastPath = entry.Path
			r.progress.Path, r.progress.Files, r.progress.Bytes = entry.Path, r.progress.Files+1, r.progress.Bytes+counts.BytesWritten
			if r.options.OnProgress != nil {
				r.options.OnProgress(r.progress)
			}
			if r.files >= r.options.BatchFiles || time.Since(r.saved) >= r.options.BatchEvery {
				if err := r.save("running", ""); err != nil {
					return r.run, err
				}
			}
		}
	}
}

func destError(err error) error { return fmt.Errorf("destination: %w", err) }

// restore deals with one catalog file. It returns an error only when the run
// must stop: cancelled, source mount gone, destination failing, or another
// process took the run. Then the file does not count.
func (r *restorer) restore(ctx context.Context, entry catalog.Entry) (*catalog.RestoreItem, catalog.RestoreCounts, error) {
	var counts catalog.RestoreCounts
	item := &catalog.RestoreItem{Path: entry.Path, ExpectedHash: entry.Hash, Size: entry.Size}
	// Missing and unreadable sources are only trusted while the mount is
	// intact: an unplugged drive makes every file look missing.
	problem := func(outcome, message string) (*catalog.RestoreItem, catalog.RestoreCounts, error) {
		if outcome == "missing" || outcome == "unreadable" {
			if err := r.checkRoot(); err != nil {
				return nil, counts, err
			}
		}
		item.Outcome, item.Message = outcome, message
		switch outcome {
		case "conflict":
			counts.FilesConflict = 1
		case "corrupt_source":
			counts.FilesCorrupt = 1
		case "missing":
			counts.FilesMissing = 1
		case "unreadable":
			counts.FilesUnreadable = 1
		case "skipped":
			counts.FilesSkipped = 1
		case "unhashed":
			counts.FilesUnhashed = 1
		case "unwritable":
			counts.FilesUnwritable = 1
		}
		return item, counts, nil
	}
	// One name the destination cannot hold is that file's problem; anything
	// else (full, read-only, gone) stops the run.
	destFail := func(err error) (*catalog.RestoreItem, catalog.RestoreCounts, error) {
		if nameError(err) {
			return problem("unwritable", "the destination cannot hold this name: "+err.Error())
		}
		return nil, counts, destError(err)
	}
	fatal := func(err error) bool { return ctx.Err() != nil || errors.Is(err, catalog.ErrRestoreRunNotRunning) }
	if entry.Kind != "file" {
		return problem("skipped", "symbolic link in the catalog; restore copies regular files only")
	}
	hashed := strings.HasPrefix(entry.Hash, "sha256:")
	if !hashed && !r.run.AllowUnhashed {
		return problem("unhashed", "no full SHA-256 in the catalog, so a copy could not be verified; rescan with --hash full, or pass --allow-unhashed")
	}
	name := filepath.FromSlash(entry.Path)
	if !filepath.IsLocal(name) {
		return problem("unreadable", "catalog path is not inside the mount")
	}

	// The destination first: whatever exists there is only read, never
	// changed, and the drive is not read for it.
	dir := filepath.Dir(name)
	if message, err := r.ensureDir(dir); err != nil {
		return destFail(err)
	} else if message != "" {
		return problem("conflict", message)
	}
	if info, err := r.destRoot.Lstat(name); err == nil {
		if !info.Mode().IsRegular() {
			return problem("conflict", "the destination exists and is not a regular file; left untouched")
		}
		want := entry.Hash
		if !hashed {
			// No catalog hash: the source's bytes decide, so a rerun or a
			// resume finds restore's own unverified copies present.
			sourceInfo, err := r.src.Lstat(name)
			if err != nil || !sourceInfo.Mode().IsRegular() {
				return problem("conflict", "the destination exists and, without a catalog SHA-256 or a readable source, cannot be compared; left untouched")
			}
			if want, err = r.hashFile(ctx, r.src, name, true); err != nil {
				if fatal(err) {
					return nil, counts, err
				}
				return problem("unreadable", err.Error())
			}
		}
		hash, err := r.hashFile(ctx, r.destRoot, name, false)
		if err != nil {
			if fatal(err) {
				return nil, counts, err
			}
			return problem("conflict", "the destination exists but cannot be read: "+err.Error())
		}
		if hash == want {
			counts.FilesPresent = 1
			return nil, counts, nil
		}
		item.ActualHash = hash
		return problem("conflict", "the destination holds different content; left untouched")
	} else if !errors.Is(err, fs.ErrNotExist) {
		return destFail(err)
	}

	info, err := r.src.Lstat(name)
	if errors.Is(err, fs.ErrNotExist) {
		return problem("missing", "")
	}
	if err != nil {
		return problem("unreadable", err.Error())
	}
	switch mode := info.Mode(); {
	case mode.IsDir():
		return problem("missing", "now a directory on the drive")
	case mode&os.ModeSymlink != 0:
		return problem("missing", "now a symbolic link on the drive")
	case mode&blockingTypes != 0:
		return problem("skipped", "now a pipe, socket or device on the drive; not opened")
	}
	source, err := verify.OpenReadOnly(r.src, name)
	if err != nil {
		return problem("unreadable", err.Error())
	}
	defer source.Close()

	tempName := filepath.Join(dir, TempPrefix+rand.Text())
	temp, err := r.destRoot.OpenFile(tempName, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return destFail(err)
	}
	// Whatever happens, the temporary name goes: after a rename it is already
	// gone, after a link publish it is a second name.
	defer func() {
		temp.Close()
		_ = r.destRoot.Remove(tempName)
	}()
	sink := &trackedWriter{w: temp}
	hash, read, err := scanner.FullHash(ctx, io.TeeReader(&progressReader{r: r, src: throttle.Reader(ctx, source, r.limiter)}, sink))
	r.reading = 0
	if err != nil {
		switch {
		case sink.err != nil:
			return nil, counts, destError(sink.err)
		case ctx.Err() != nil:
			return nil, counts, ctx.Err()
		case errors.Is(err, catalog.ErrRestoreRunNotRunning):
			return nil, counts, err
		}
		return problem("unreadable", err.Error())
	}
	item.ActualHash = hash
	if read != entry.Size || (hashed && hash != entry.Hash) {
		message := "content differs from the catalog's SHA-256"
		if read != entry.Size {
			message = fmt.Sprintf("read %d bytes, the catalog says %d", read, entry.Size)
		}
		// The catalog keeps whole seconds; the drive's sub-second part is not a change.
		if !entry.ModifiedAt.IsZero() && info.ModTime().Unix() != entry.ModifiedAt.Unix() {
			message += "; the file was modified on the drive after the scan"
		}
		return problem("corrupt_source", message)
	}
	// The catalog keeps whole seconds; the drive's own time is the same
	// instant with its sub-second part, so prefer it when they agree.
	mtime := info.ModTime()
	if !entry.ModifiedAt.IsZero() && entry.ModifiedAt.Unix() != mtime.Unix() {
		mtime = entry.ModifiedAt
	}
	// The modification time is set on the new file before it is published,
	// so no existing file is ever touched.
	if err := r.destRoot.Chtimes(tempName, mtime, mtime); err != nil {
		return nil, counts, destError(err)
	}
	if err := errors.Join(temp.Sync(), temp.Close()); err != nil {
		return nil, counts, destError(err)
	}
	tempPath, finalPath := filepath.Join(r.dest, tempName), filepath.Join(r.dest, name)
	if r.options.beforePublish != nil {
		if err := r.options.beforePublish(tempPath, finalPath); err != nil {
			return nil, counts, destError(err)
		}
	}
	// Never a plain rename, and never the non-atomic copy fallback: the
	// no-replace rename or link refuses when a file appeared at the final
	// path meanwhile; a destination with neither stops the run.
	if err := catalog.PublishNoReplaceAtomic(tempPath, finalPath); errors.Is(err, fs.ErrExist) {
		return problem("conflict", "a file appeared at the destination during the restore; left untouched")
	} else if err != nil {
		return destFail(err)
	}
	if err := r.syncDir(dir); err != nil {
		return nil, counts, destError(fmt.Errorf("flush directory %s: %w", filepath.ToSlash(dir), err))
	}
	counts.BytesWritten = read
	if !hashed {
		counts.FilesUnverified = 1
		item.Outcome, item.Message = "unverified", "copied without verification: the catalog has no full SHA-256"
		return item, counts, nil
	}
	counts.FilesRestored = 1
	return nil, counts, nil
}

// ensureDir creates the destination directory dir (relative, through the
// destination root) one component at a time. It returns a conflict message
// when a component exists but is not a real directory (a symbolic link is
// never followed) or is on another filesystem, such as a mount point.
func (r *restorer) ensureDir(dir string) (string, error) {
	if dir == "." || r.dirs[dir] {
		return "", nil
	}
	if message, err := r.ensureDir(filepath.Dir(dir)); message != "" || err != nil {
		return message, err
	}
	err := r.destRoot.Mkdir(dir, 0o755)
	created := err == nil
	if err != nil && !errors.Is(err, fs.ErrExist) {
		return "", err
	}
	info, err := r.destRoot.Lstat(dir)
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return filepath.ToSlash(dir) + " exists in the destination and is not a directory; nothing written below it", nil
	}
	dev, err := r.options.deviceOf(filepath.Join(r.dest, dir))
	if err != nil {
		return "", err
	}
	if dev != r.destDev {
		return filepath.ToSlash(dir) + " in the destination is on another filesystem (a mount point); nothing written below it", nil
	}
	if created {
		if err := r.syncDir(filepath.Dir(dir)); err != nil {
			return "", fmt.Errorf("flush directory %s: %w", filepath.ToSlash(filepath.Dir(dir)), err)
		}
	}
	r.dirs[dir] = true
	return "", nil
}

// syncDir flushes a destination directory (relative) so new entries in it
// survive a power loss; filesystems that cannot sync a directory are skipped.
func (r *restorer) syncDir(dir string) error {
	file, err := r.destRoot.Open(dir)
	if err != nil {
		return err
	}
	defer file.Close()
	if err := file.Sync(); err != nil && !ignorableSyncError(err) {
		return err
	}
	return nil
}

// hashFile reads a file read-only to compare it: an existing destination
// file, or (source) a drive file, throttled and without updating its atime.
func (r *restorer) hashFile(ctx context.Context, root *os.Root, name string, source bool) (string, error) {
	open := root.Open
	if source {
		open = func(name string) (*os.File, error) { return verify.OpenReadOnly(root, name) }
	}
	file, err := open(name)
	if err != nil {
		return "", err
	}
	defer file.Close()
	var reader io.Reader = file
	if source {
		reader = throttle.Reader(ctx, file, r.limiter)
	}
	hash, _, err := scanner.FullHash(ctx, &progressReader{r: r, src: reader})
	r.reading = 0
	return hash, err
}

type trackedWriter struct {
	w   io.Writer
	err error
}

func (t *trackedWriter) Write(p []byte) (int, error) {
	n, err := t.w.Write(p)
	if err != nil {
		t.err = err
	}
	return n, err
}

// progressReader keeps a long copy observable: progress reports and the
// run's heartbeat between chunks.
type progressReader struct {
	r   *restorer
	src io.Reader
}

func (p *progressReader) Read(buffer []byte) (int, error) {
	n, err := p.src.Read(buffer)
	if n > 0 {
		p.r.reading += int64(n)
		if tickErr := p.r.tick(); tickErr != nil {
			return n, tickErr
		}
	}
	return n, err
}

func (r *restorer) tick() error {
	now := time.Now()
	if now.Sub(r.heartbeat) >= r.options.HeartbeatEvery {
		r.heartbeat = now
		written, err := r.catalog.HeartbeatRestoreRun(context.Background(), r.run.ID, r.written)
		if errors.Is(err, catalog.ErrRestoreRunNotRunning) {
			return err
		}
		r.written = written // a busy catalog is retried at the next beat
	}
	if r.options.OnProgress != nil && now.Sub(r.reported) >= time.Second {
		r.reported = now
		progress := r.progress
		progress.Bytes += r.reading
		r.options.OnProgress(progress)
	}
	return nil
}

func (r *restorer) checkRoot() error { return verify.CheckRoot(r.mount, r.rootInfo, r.src) }

// save commits the pending batch with the given status in one transaction,
// after checking the source mount: results gathered while it vanished are
// never recorded.
func (r *restorer) save(status, failure string) error {
	if err := r.checkRoot(); err != nil {
		_, lostErr := r.rootLost(err)
		return lostErr
	}
	next := r.run
	next.RestoreCounts.Add(r.pending)
	next.LastPath, next.Status, next.Failure = r.lastPath, status, failure
	stamp(&next)
	if err := r.catalog.SaveRestoreProgress(context.Background(), r.written, next, r.items); err != nil {
		return r.saveError(err)
	}
	r.run = next
	r.written, r.heartbeat = next.UpdatedAt, time.Now()
	r.pending, r.items, r.files, r.saved = catalog.RestoreCounts{}, nil, 0, r.heartbeat
	return nil
}

// saveError explains a failed commit after releasing the run (marking it
// interrupted at its last committed file), unless another process owns it.
func (r *restorer) saveError(err error) error {
	if errors.Is(err, catalog.ErrRestoreRunNotRunning) {
		return fmt.Errorf("run %d was finished or replaced by another restore process; this process stopped without changing it", r.run.ID)
	}
	stopped := r.run
	stopped.Status, stopped.Failure = "interrupted", err.Error()
	for attempt := range 2 {
		if attempt > 0 {
			time.Sleep(time.Second)
		}
		stamp(&stopped)
		saveErr := r.catalog.SaveRestoreProgress(context.Background(), r.written, stopped, nil)
		if saveErr == nil {
			r.run, r.written = stopped, stopped.UpdatedAt
			return fmt.Errorf("%w; run %d was marked interrupted at its last committed file, resume with --resume", err, r.run.ID)
		}
		if errors.Is(saveErr, catalog.ErrRestoreRunNotRunning) {
			break
		}
	}
	return fmt.Errorf("%w; run %d keeps its last committed state but could not be released, so no restore can take the drive for up to %s; then resume with --resume",
		err, r.run.ID, catalog.VerifyStaleAfter)
}

// rootLost discards the uncommitted batch, whose missing or unreadable
// results may only reflect the lost mount, and marks the run interrupted.
// Files of that batch that were published stay; a resume finds them present.
func (r *restorer) rootLost(cause error) (catalog.RestoreRun, error) {
	stopped := r.run
	stopped.Status, stopped.Failure = "interrupted", cause.Error()
	stamp(&stopped)
	if err := r.catalog.SaveRestoreProgress(context.Background(), r.written, stopped, nil); err != nil {
		return r.run, errors.Join(cause, r.saveError(err))
	}
	r.run, r.written = stopped, stopped.UpdatedAt
	return r.run, fmt.Errorf("restore interrupted (%w); reconnect the drive and resume with --resume", cause)
}

func stamp(run *catalog.RestoreRun) {
	run.UpdatedAt = time.Now().UTC().Truncate(time.Second)
	if run.Status == "complete" {
		run.CompletedAt = run.UpdatedAt
	}
}

// finish commits the last batch as complete, or as interrupted, keeping every
// file processed so far.
// fail commits the last batch and ends the run failed: it cannot be
// resumed, so it never completes with files it did not restore.
func (r *restorer) fail(cause error) (catalog.RestoreRun, error) {
	if err := r.save("failed", cause.Error()); err != nil {
		return r.run, err
	}
	return r.run, fmt.Errorf("restore failed: %w", cause)
}

func (r *restorer) finish(status string, cause error) (catalog.RestoreRun, error) {
	failure := ""
	if cause != nil {
		failure = cause.Error()
	}
	if err := r.save(status, failure); err != nil {
		return r.run, err
	}
	if status == "interrupted" {
		return r.run, fmt.Errorf("restore interrupted (%w); resume with --resume", cause)
	}
	return r.run, nil
}
