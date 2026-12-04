package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"github.com/CAOShurong/coldshelf/internal/archive"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/CAOShurong/coldshelf/internal/catalog"
	"github.com/CAOShurong/coldshelf/internal/device"
	"github.com/CAOShurong/coldshelf/internal/importer"
	"github.com/CAOShurong/coldshelf/internal/label"
	"github.com/CAOShurong/coldshelf/internal/scanner"
	"github.com/CAOShurong/coldshelf/internal/server"
	"github.com/CAOShurong/coldshelf/internal/verify"
)

var (
	version = "dev"
	commit  = "none"
	date    = "unknown"
)

func main() {
	if err := run(os.Args[1:], os.Stdout, os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, "coldshelf:", err)
		os.Exit(exitCode(err))
	}
}

// problemsFoundError means a command finished its work and found problems:
// exit status 2, which cron can tell apart from a failure (status 1).
type problemsFoundError struct{ message string }

func (e problemsFoundError) Error() string { return e.message }

func exitCode(err error) int {
	var problems problemsFoundError
	switch {
	case err == nil:
		return 0
	case errors.As(err, &problems):
		return 2
	default:
		return 1
	}
}

func run(args []string, stdout, stderr io.Writer) error {
	args = normalizeCommandArgs(args)
	switch args[0] {
	case "serve":
		return serveCommand(args[1:], stdout, stderr)
	case "token":
		return tokenCommand(args[1:], stdout, stderr)
	case "scan":
		return scanCommand(args[1:], stdout, stderr)
	case "verify":
		return verifyCommand(args[1:], stdout, stderr)
	case "restore":
		return restoreCommand(args[1:], stdout, stderr)
	case "migrate":
		return migrateCommand(args[1:], stdout, stderr)
	case "archive":
		return archiveCommand(args[1:], stdout, stderr)
	case "search":
		return searchCommand(args[1:], stdout, stderr)
	case "drives":
		return drivesCommand(args[1:], stdout, stderr)
	case "diff":
		return diffCommand(args[1:], stdout, stderr)
	case "errors":
		return errorsCommand(args[1:], stdout, stderr)
	case "identity":
		return identityCommand(args[1:], stdout, stderr)
	case "smart":
		return smartCommand(args[1:], stdout, stderr)
	case "events":
		return eventsCommand(args[1:], stdout, stderr)
	case "policy":
		return policyCommand(args[1:], stdout, stderr)
	case "due":
		return dueCommand(args[1:], stdout, stderr)
	case "auto":
		return autoCommand(args[1:], stdout, stderr)
	case "redundancy":
		return redundancyCommand(args[1:], stdout, stderr)
	case "project":
		return projectCommand(args[1:], stdout, stderr)
	case "label":
		return labelCommand(args[1:], stdout, stderr)
	case "export":
		return exportCommand(args[1:], stdout, stderr)
	case "manifest":
		return manifestCommand(args[1:], stdout, stderr)
	case "backup":
		return backupCommand(args[1:], stdout, stderr)
	case "ledger":
		return ledgerCommand(args[1:], stdout, stderr)
	case "history":
		return historyCommand(args[1:], stdout, stderr)
	case "prune":
		return pruneCommand(args[1:], stdout, stderr)
	case "scan-remote":
		return scanRemoteCommand(args[1:], stdout, stderr)
	case "import-efu":
		return importEFUCommand(args[1:], stdout, stderr)
	case "import-catalog":
		return importCatalogCommand(args[1:], stdout, stderr)
	case "demo":
		return demoCommand(args[1:], stdout, stderr)
	case "version", "--version", "-v":
		fmt.Fprintf(stdout, "ColdShelf %s (%s, %s)\n", version, commit, date)
		return nil
	case "help", "--help", "-h":
		printUsage(stdout)
		return nil
	default:
		return fmt.Errorf("unknown command %q; run 'coldshelf help'", args[0])
	}
}

func normalizeCommandArgs(args []string) []string {
	if len(args) == 0 {
		return []string{"serve", "--open"}
	}
	return args
}

func defaultDriveName(root string) string {
	base := filepath.Base(root)
	if base != "" && base != "." && base != string(filepath.Separator) && base != "/" && base != `\` {
		return base
	}
	if volume := filepath.VolumeName(root); volume != "" {
		return strings.TrimSuffix(volume, `\`)
	}
	cleaned := strings.Trim(root, `/\`)
	if cleaned != "" {
		return cleaned
	}
	return root
}

func printUsage(w io.Writer) {
	fmt.Fprintln(w, `ColdShelf — know which unplugged drive holds your file

Usage:
  coldshelf serve [--db PATH] [--listen 127.0.0.1:4877] [--open]
  coldshelf serve --lan --listen ADDR:PORT --token-file FILE (--tls-cert C --tls-key K | --tls-self-signed) [--allowed-host NAME]... [--lan-allow-writes]
  coldshelf token new --out FILE
  coldshelf scan PATH [--name NAME] [--drive ID] [--hash none|quick|full] [--exclude GLOB]... [--max-rate RATE] [--force-identity] [--json]
  coldshelf scan PATH ... [--index-archives] [--archive-member-limit N]
  coldshelf archive DRIVE ARCHIVE_PATH [--limit N] [--json]
  coldshelf search QUERY [--archives] ...
  coldshelf scan PATH --drive ID --resume [same --hash and --exclude as the interrupted scan]
  coldshelf verify DRIVE --path MOUNT [--resume] [--order path|tape] [--max-rate RATE] [--allow-unhashed] [--force-identity] [--json]
  coldshelf restore DRIVE --path MOUNT --dest DIR [--prefix P]... [--files-from FILE] [--resume] [--order path|tape] [--allow-unhashed] [--max-rate RATE] [--force-identity] [--json]
  coldshelf restore --project NAME --drive DRIVE --path MOUNT --dest DIR [--resume] [...same flags]
  coldshelf migrate copy OLD --path OLD_MOUNT --dest NEW_MOUNT[/DIR] [--resume] [--max-rate RATE] [--force-identity] [--json]
  coldshelf migrate check OLD NEW [--any-path] [--limit N] [--json]
  coldshelf migrate retire OLD --replaced-by NEW [--any-path] [--yes] [--json]
  coldshelf search QUERY [--drive ID | --project NAME] [--json]
  coldshelf drives [--json]
  coldshelf diff DRIVE --from SNAPSHOT --to SNAPSHOT [--json]
  coldshelf errors DRIVE [--snapshot N] [--limit N] [--json]
  coldshelf identity DRIVE [--path MOUNT [--adopt [--yes]]] [--json]
  coldshelf smart DRIVE (--device /dev/sdX [--type sat|auto] | --from-json FILE|-) [--force-identity] [--json]
  coldshelf smart DRIVE --history [--limit N] [--json]
  coldshelf events DRIVE [--limit N] [--json]
  coldshelf policy DRIVE [--site S] [--media M] [--verify-every-days N|default] [--purchased YYYY-MM-DD] [--retire --yes | --unretire] [--json]
  coldshelf due [--within DAYS] [--json]
  coldshelf auto (--mount PATH | --device /dev/sdXN) [--smart [--smart-type sat]] [--verify-due] [--max-rate RATE] [--hook EXE]... [--hooks-dir DIR]
  coldshelf redundancy [--min-copies N] [--limit N] [--allow-unhashed] [--json]
  coldshelf project create|list|show|add-root|remove-root|delete ... (coldshelf project for details)
  coldshelf label DRIVE [--out label.svg]
  coldshelf export [--format json|csv] [--out FILE]
  coldshelf manifest DRIVE [--snapshot ID] [--out FILE] [--allow-unhashed]
  coldshelf backup --out FILE [--json]
  coldshelf ledger build [DRIVE] [--json]
  coldshelf history DRIVE PATH [--json]
  coldshelf prune DRIVE --keep-last N [--keep-within DAYS] [--yes [--no-backup]] [--json]
  coldshelf scan-remote NAME (--rclone REMOTE:path | --from-json FILE) [--trust-remote-hashes] [--location TEXT]
  coldshelf import-efu FILE --name NAME [--strip-prefix PATH]
  coldshelf import-catalog FILE [--dry-run] [--rename-conflicts] [--trust-full-hashes]
  coldshelf demo [--db FILE] [--serve] [--open]
  coldshelf version

Run "coldshelf COMMAND --help" for command-specific options.

verify exits 0 when every file was verified intact, 2 when it completed but
found corrupt, modified, missing or unreadable files, or files without a full
hash (unless --allow-unhashed), and 1 when it was interrupted or refused.
See docs/VERIFY.md. restore uses the same exit statuses; it never replaces or
changes an existing file. See docs/RESTORE.md. migrate check exits 0 only
when every file of OLD is on NEW with the same SHA-256; see docs/MIGRATION.md.
auto is for a box that runs when a drive is plugged in; it never mounts
anything. See docs/AUTOMATION.md. A scan stopped with Ctrl-C (or killed) keeps
what it read and continues with --resume. See docs/SCANNING.md.
--index-archives reads .zip/.tar/.tar.gz files (never extracting) so search
--archives finds their members; see docs/ARCHIVES.md.
prune only lists what it would delete unless --yes; it folds history into the
fixity ledger and writes a verified backup first. See docs/LEDGER.md.

serve listens on loopback only. --lan shares the UI and API on your network
behind TLS and a token, read-only unless --lan-allow-writes. See docs/LAN.md.`)
}

type serveOptions struct {
	dbPath      string
	listen      string
	openBrowser bool
	lan         lanOptions
}

func parseServeOptions(args []string, stderr io.Writer) (serveOptions, error) {
	defaults, err := server.DefaultCatalogPath()
	if err != nil {
		return serveOptions{}, err
	}
	flags := flag.NewFlagSet("serve", flag.ContinueOnError)
	flags.SetOutput(stderr)
	dbPath := flags.String("db", defaults, "catalog database path")
	listen := flags.String("listen", "127.0.0.1:4877", "listen address; loopback unless --lan")
	openBrowserFlag := flags.Bool("open", false, "open the browser")
	var lan lanOptions
	lan.register(flags)
	if err := flags.Parse(args); err != nil {
		return serveOptions{}, err
	}
	if flags.NArg() > 0 {
		return serveOptions{}, fmt.Errorf("unexpected argument %q", flags.Arg(0))
	}
	if err := lan.validate(*listen); err != nil {
		return serveOptions{}, err
	}
	return serveOptions{
		dbPath:      *dbPath,
		listen:      *listen,
		openBrowser: *openBrowserFlag,
		lan:         lan,
	}, nil
}

func serveCommand(args []string, stdout, stderr io.Writer) error {
	options, err := parseServeOptions(args, stderr)
	if err != nil {
		return err
	}
	// Read the token and certificate before touching the catalog, so a
	// refused LAN setup leaves nothing behind.
	lanConfig, fingerprint, err := options.lan.config(options.listen)
	if err != nil {
		return err
	}
	c, err := catalog.Open(options.dbPath)
	if err != nil {
		return err
	}
	defer c.Close()
	srv, err := server.New(c, version)
	if err != nil {
		return err
	}
	url := "http://" + options.listen
	if lanConfig != nil {
		if err := srv.EnableLAN(*lanConfig); err != nil {
			return err
		}
		url = "https://" + options.listen
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	fmt.Fprintf(stdout, "ColdShelf %s\nCatalog: %s\nOpen:    %s\n", version, c.Path(), url)
	if lanConfig != nil {
		printLANStatus(stdout, *lanConfig, fingerprint)
	}
	openBrowserIfRequested(options.openBrowser, url, stderr, openBrowser, 250*time.Millisecond)
	return srv.ListenAndServe(ctx, options.listen)
}

func scanCommand(args []string, stdout, stderr io.Writer) error {
	defaults, _ := server.DefaultCatalogPath()
	flags := flag.NewFlagSet("scan", flag.ContinueOnError)
	flags.SetOutput(stderr)
	dbPath := flags.String("db", defaults, "catalog database path")
	name := flags.String("name", "", "name for a new drive")
	driveRef := flags.String("drive", "", "existing drive ID or name to rescan")
	location := flags.String("location", "", "physical location, such as 'blue case · shelf B'")
	notes := flags.String("notes", "", "free-form notes")
	tags := flags.String("tags", "", "comma-separated tags")
	hashMode := flags.String("hash", "none", "none, quick, or full")
	jsonOutput := flags.Bool("json", false, "print machine-readable JSON")
	forceIdentity := flags.Bool("force-identity", false, "scan even if the mount's physical identity belongs to another drive")
	resume := flags.Bool("resume", false, "continue the drive's interrupted scan (needs --drive and the same path, --hash and --exclude)")
	indexArchives := flags.Bool("index-archives", false, "list the members of .zip, .tar and .tar.gz files so search --archives finds them (read-only; see docs/ARCHIVES.md)")
	memberLimit := flags.Int("archive-member-limit", archive.DefaultLimits.MaxMembers, "most members listed from one archive; a bigger one is recorded as a scan error")
	var excludes stringListFlag
	flags.Var(&excludes, "exclude", "glob to exclude; repeatable")
	maxRate := rateFlag(flags, "limit hashing reads to this many bytes per second, such as 50M or 1G")
	if err := flags.Parse(interspersed(args, "json", "force-identity", "resume", "index-archives")); err != nil {
		return err
	}
	if flags.NArg() != 1 {
		return errors.New("scan requires exactly one mounted directory path")
	}
	if *resume && *driveRef == "" {
		return errors.New("--resume needs --drive: name the drive whose interrupted scan to continue")
	}
	mode := scanner.HashMode(*hashMode)
	if mode != scanner.HashNone && mode != scanner.HashQuick && mode != scanner.HashFull {
		return errors.New("--hash must be none, quick, or full")
	}
	root, err := filepath.Abs(flags.Arg(0))
	if err != nil {
		return err
	}
	info, err := os.Stat(root)
	if err != nil {
		return fmt.Errorf("open scan path: %w", err)
	}
	if !info.IsDir() {
		return errors.New("scan path must be a directory or mounted volume")
	}
	c, err := catalog.Open(*dbPath)
	if err != nil {
		return err
	}
	defer c.Close()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var drive catalog.Drive
	if *driveRef != "" {
		if drive, err = c.ResolveDrive(ctx, *driveRef); err != nil {
			return err
		}
	}
	identities, err := checkMountIdentity(ctx, c, drive, root, *forceIdentity, stderr)
	if err != nil {
		return err
	}
	if drive.ID == "" {
		driveName := strings.TrimSpace(*name)
		if driveName == "" {
			driveName = defaultDriveName(root)
		}
		drive, err = c.CreateDrive(ctx, catalog.NewDrive{
			Name: driveName, SourcePath: root, Location: *location, Notes: *notes, Tags: splitTags(*tags),
		})
	}
	if err != nil {
		return err
	}
	scanOptions := catalog.ScanOptions{HashMode: string(mode), Exclude: excludes, IndexArchives: *indexArchives}
	var writer *catalog.SnapshotWriter
	if *resume {
		writer, err = c.ResumeScan(ctx, drive.ID, root, scanOptions)
	} else {
		writer, err = c.StartScan(ctx, drive.ID, root, scanOptions)
	}
	if err != nil {
		return err
	}
	for _, id := range writer.Superseded() {
		fmt.Fprintf(stderr, "Note: the interrupted scan of this drive (snapshot %d) was discarded; use --resume to continue one instead.\n", id)
	}
	if writer.Resumed() && !*jsonOutput {
		fmt.Fprintf(stderr, "Resuming snapshot %d: paths it already stored are skipped.\n", writer.ID())
	}
	completed := false
	defer func() {
		if !completed {
			_ = writer.Fail(errors.New("scan stopped before completion"))
		}
	}()
	started := time.Now()
	result, err := scanner.Scan(ctx, root, scanner.Options{HashMode: mode, Exclude: excludes, MaxRate: *maxRate, Skip: writer.Has},
		func(entry catalog.Entry) error {
			if !*indexArchives || entry.Kind != "file" {
				return writer.Add(entry)
			}
			return addIndexingArchive(ctx, writer, root, entry, archive.Limits{MaxMembers: *memberLimit})
		},
		func(progress scanner.Progress) {
			if !*jsonOutput {
				fmt.Fprintf(stderr, "\rIndexed %d files · %s", progress.Files, humanBytes(progress.Bytes))
			}
		},
		func(scanPath, op string, scanErr error) {
			writer.AddError(scanPath, op, scanErr)
			if !*jsonOutput {
				fmt.Fprintf(stderr, "\nRead error (%s) %q: %v\n", op, scanPath, scanErr)
			}
		},
	)
	if !*jsonOutput {
		fmt.Fprintln(stderr)
	}
	if err != nil && ctx.Err() != nil {
		// Ctrl-C or SIGTERM: keep what was read and leave the scan resumable.
		if interruptErr := writer.Interrupt(err); interruptErr != nil {
			fmt.Fprintf(stderr, "Warning: could not record the interruption now (%v); the scan becomes resumable once its heartbeat is %s old.\n",
				interruptErr, catalog.VerifyStaleAfter)
		}
		resumeCommand := fmt.Sprintf("coldshelf scan %q --drive %s --hash %s", root, drive.ID, mode)
		for _, pattern := range excludes {
			resumeCommand += fmt.Sprintf(" --exclude %q", pattern)
		}
		if *indexArchives {
			resumeCommand += " --index-archives"
		}
		return fmt.Errorf("scan interrupted; snapshot %d stays resumable for %d days: %s --resume",
			writer.ID(), int(catalog.ScanResumableFor.Hours()/24), resumeCommand)
	}
	if err != nil {
		_ = writer.Fail(err)
		return err
	}
	snapshot, err := writer.Complete()
	if err != nil {
		return fmt.Errorf("%w; the scan was left resumable with --resume", err)
	}
	completed = true
	if !*forceIdentity {
		recordMountIdentity(c, drive.ID, identities, stderr)
		recordMountCapacity(c, drive.ID, root)
	}
	if *jsonOutput {
		return json.NewEncoder(stdout).Encode(struct {
			Drive    catalog.Drive    `json:"drive"`
			Snapshot catalog.Snapshot `json:"snapshot"`
			Duration string           `json:"duration"`
		}{drive, snapshot, time.Since(started).Round(time.Millisecond).String()})
	}
	fmt.Fprintf(stdout, "Cataloged %s\n  ID:         %s\n  Snapshot:   %d\n  Files:      %d\n  Folders:    %d\n  Size:       %s\n  Read errors: %d\n  Duration:   %s\n",
		drive.Name, drive.ID, snapshot.ID, snapshot.FileCount, snapshot.DirectoryCount, humanBytes(snapshot.TotalBytes), snapshot.ErrorCount, result.Duration.Round(time.Millisecond))
	return nil
}

func verifyCommand(args []string, stdout, stderr io.Writer) error {
	defaults, _ := server.DefaultCatalogPath()
	flags := flag.NewFlagSet("verify", flag.ContinueOnError)
	flags.SetOutput(stderr)
	dbPath := flags.String("db", defaults, "catalog database path")
	mount := flags.String("path", "", "directory where the drive is mounted (mount it read-only)")
	resume := flags.Bool("resume", false, "continue the drive's latest verification if it was interrupted")
	order := flags.String("order", "", "read order: path (default) or tape, by LTFS position for LTO tapes (see docs/TAPE.md)")
	allowUnhashed := flags.Bool("allow-unhashed", false, "exit 0 even if some files have no full hash and could not be verified")
	forceIdentity := flags.Bool("force-identity", false, "verify even if the mount's physical identity says it is another drive")
	jsonOutput := flags.Bool("json", false, "print machine-readable JSON")
	maxRate := rateFlag(flags, "limit reads to this many bytes per second, such as 50M or 1G")
	if err := flags.Parse(interspersed(args, "resume", "allow-unhashed", "force-identity", "json")); err != nil {
		return err
	}
	if flags.NArg() != 1 || strings.TrimSpace(*mount) == "" {
		return errors.New("usage: coldshelf verify DRIVE --path MOUNT [--resume] [--order path|tape] [--max-rate RATE] [--allow-unhashed] [--force-identity] [--json]")
	}
	c, err := catalog.Open(*dbPath)
	if err != nil {
		return err
	}
	defer c.Close()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	drive, err := c.ResolveDrive(ctx, flags.Arg(0))
	if err != nil {
		return err
	}
	started := time.Now()
	var reported time.Time
	var last verify.Progress
	run, runErr := verify.Run(ctx, c, drive.ID, verify.Options{Mount: *mount, Resume: *resume, Order: *order, MaxRate: *maxRate,
		ForceIdentity: *forceIdentity, Identify: identifyWarning(stderr), OnProgress: func(progress verify.Progress) {
			last = progress
			if !*jsonOutput && time.Since(reported) >= 250*time.Millisecond {
				reported = time.Now()
				fmt.Fprint(stderr, "\r"+verifyProgressLine(progress))
			}
		}})
	if !*jsonOutput && last.Files > 0 {
		fmt.Fprintln(stderr, "\r"+verifyProgressLine(last))
	}
	if run.ID == 0 {
		return runErr // refused: no run was created or changed
	}
	if drive.LatestSnapshotID != nil && run.SnapshotID != *drive.LatestSnapshotID {
		fmt.Fprintf(stderr, "Warning: run %d verifies snapshot %d, but the drive's latest snapshot is now %d; start a new run without --resume to verify it.\n",
			run.ID, run.SnapshotID, *drive.LatestSnapshotID)
	}
	// ponytail: lists at most 10000 problem files; the catalog keeps them all.
	results, total, err := c.VerifyResults(context.Background(), run.ID, 10000)
	if err != nil {
		return errors.Join(runErr, err)
	}
	if *jsonOutput {
		if err := json.NewEncoder(stdout).Encode(struct {
			Run          catalog.VerifyRun      `json:"run"`
			TotalResults int64                  `json:"total_results"`
			Results      []catalog.VerifyResult `json:"results"`
		}{run, total, results}); err != nil {
			return err
		}
	} else {
		printVerifySummary(stdout, drive, run, results, total, time.Since(started), *allowUnhashed)
	}
	if runErr != nil {
		return runErr
	}
	if problems := run.Problems(); problems > 0 {
		return problemsFoundError{fmt.Sprintf("verification found %d problem file(s)", problems)}
	}
	if run.FilesUnhashed > 0 && !*allowUnhashed {
		return problemsFoundError{fmt.Sprintf("%d file(s) have no full hash and were not verified; rescan with --hash full, or pass --allow-unhashed", run.FilesUnhashed)}
	}
	return nil
}

func printVerifySummary(w io.Writer, drive catalog.Drive, run catalog.VerifyRun, results []catalog.VerifyResult, total int64, elapsed time.Duration, allowUnhashed bool) {
	fmt.Fprintf(w, "Verification %d of %s · %s\n", run.ID, drive.Name, run.Status)
	if run.Failure != "" {
		fmt.Fprintf(w, "  Stopped:     %s\n", run.Failure)
	}
	fmt.Fprintf(w, "  Reference:   snapshot %d\n  OK:          %d\n  Corrupt:     %d\n  Modified:    %d\n  Missing:     %d\n  Unreadable:  %d\n",
		run.SnapshotID, run.FilesOK, run.FilesCorrupt, run.FilesModified, run.FilesMissing, run.FilesUnreadable)
	unhashedNote := "not verified; exit status 2 unless --allow-unhashed"
	if allowUnhashed {
		unhashedNote = "not verified; allowed by --allow-unhashed"
	}
	fmt.Fprintf(w, "  Unhashed:    %d (%s)\n", run.FilesUnhashed, unhashedNote)
	fmt.Fprintf(w, "  Read:        %s\n  Took:        %s\n", humanBytes(run.BytesRead), elapsed.Round(time.Millisecond))
	for index, item := range results {
		if index == 20 {
			break
		}
		detail := item.Message
		switch {
		case detail != "":
		case item.Outcome == "corrupt":
			detail = "content changed; size and date did not"
		case item.Outcome == "modified" && item.ActualSize != nil && *item.ActualSize != item.ExpectedSize:
			detail = fmt.Sprintf("size %d -> %d", item.ExpectedSize, *item.ActualSize)
		case item.Outcome == "modified":
			detail = "content and modification time changed"
		}
		line := fmt.Sprintf("  %-10s  %q", item.Outcome, item.Path)
		if detail != "" {
			line += "  " + detail
		}
		fmt.Fprintln(w, line)
	}
	if total > 20 {
		fmt.Fprintf(w, "  %d more: open the drive in 'coldshelf serve', or GET /api/verifications/%d/results\n", total-20, run.ID)
	}
}

func searchCommand(args []string, stdout, stderr io.Writer) error {
	defaults, _ := server.DefaultCatalogPath()
	flags := flag.NewFlagSet("search", flag.ContinueOnError)
	flags.SetOutput(stderr)
	dbPath := flags.String("db", defaults, "catalog database path")
	drive := flags.String("drive", "", "limit search to one drive ID")
	project := flags.String("project", "", "limit search to the folders of one project (name or ID)")
	limit := flags.Int("limit", 100, "maximum results")
	archives := flags.Bool("archives", false, "also search the members of archives indexed with scan --index-archives")
	jsonOutput := flags.Bool("json", false, "print machine-readable JSON")
	if err := flags.Parse(interspersed(args, "json", "archives")); err != nil {
		return err
	}
	query := strings.TrimSpace(strings.Join(flags.Args(), " "))
	if query == "" {
		return errors.New("search requires a query")
	}
	c, err := catalog.Open(*dbPath)
	if err != nil {
		return err
	}
	defer c.Close()
	var hits []catalog.SearchHit
	if *project != "" {
		if *drive != "" {
			return errors.New("search takes --drive or --project, not both")
		}
		found, err := c.ResolveProject(context.Background(), *project)
		if err != nil {
			return fmt.Errorf("%w: %q", err, *project)
		}
		hits, err = c.SearchProject(context.Background(), query, found.ID, *limit)
		if err != nil {
			return err
		}
	} else if hits, err = c.Search(context.Background(), query, *drive, *limit); err != nil {
		return err
	}
	var members []catalog.ArchiveHit
	if *archives {
		if *project != "" {
			return errors.New("--archives works with --drive or all drives, not --project")
		}
		if members, err = c.SearchArchiveMembers(context.Background(), query, *drive, *limit); err != nil {
			return err
		}
	}
	if *jsonOutput {
		if *archives {
			return json.NewEncoder(stdout).Encode(struct {
				Files          []catalog.SearchHit  `json:"files"`
				ArchiveMembers []catalog.ArchiveHit `json:"archive_members"`
			}{hits, members})
		}
		return json.NewEncoder(stdout).Encode(hits)
	}
	for _, hit := range hits {
		fmt.Fprintf(stdout, "%s\t%s\t%s\t%s\n", hit.DriveName, humanBytes(hit.Size), hit.Kind, hit.Path)
	}
	for _, hit := range members {
		fmt.Fprintf(stdout, "%s\t%s\tmember\t%s\t%s\n", hit.DriveName, humanBytes(hit.Size), hit.ContainerPath, hit.MemberPath)
	}
	if len(hits)+len(members) == 0 {
		fmt.Fprintln(stdout, "No matches.")
	}
	return nil
}

func drivesCommand(args []string, stdout, stderr io.Writer) error {
	defaults, _ := server.DefaultCatalogPath()
	flags := flag.NewFlagSet("drives", flag.ContinueOnError)
	flags.SetOutput(stderr)
	dbPath := flags.String("db", defaults, "catalog database path")
	jsonOutput := flags.Bool("json", false, "print machine-readable JSON")
	if err := flags.Parse(args); err != nil {
		return err
	}
	c, err := catalog.Open(*dbPath)
	if err != nil {
		return err
	}
	defer c.Close()
	drives, err := c.ListDrives(context.Background())
	if err != nil {
		return err
	}
	if *jsonOutput {
		return json.NewEncoder(stdout).Encode(drives)
	}
	for _, drive := range drives {
		fmt.Fprintf(stdout, "%s\t%s\t%d files\t%s\t%s\n", drive.ID, drive.Name, drive.FileCount, humanBytes(drive.TotalBytes), drive.Location)
	}
	if len(drives) == 0 {
		fmt.Fprintln(stdout, "No drives cataloged. Run 'coldshelf scan PATH --name NAME'.")
	}
	return nil
}

func diffCommand(args []string, stdout, stderr io.Writer) error {
	defaults, _ := server.DefaultCatalogPath()
	flags := flag.NewFlagSet("diff", flag.ContinueOnError)
	flags.SetOutput(stderr)
	dbPath := flags.String("db", defaults, "catalog database path")
	from := flags.Int64("from", 0, "older snapshot ID")
	to := flags.Int64("to", 0, "newer snapshot ID")
	limit := flags.Int("limit", 1000, "maximum changes")
	jsonOutput := flags.Bool("json", false, "print machine-readable JSON")
	if err := flags.Parse(interspersed(args, "json")); err != nil {
		return err
	}
	if flags.NArg() != 1 || *from == 0 || *to == 0 {
		return errors.New("usage: coldshelf diff DRIVE --from SNAPSHOT --to SNAPSHOT")
	}
	c, err := catalog.Open(*dbPath)
	if err != nil {
		return err
	}
	defer c.Close()
	drive, err := c.ResolveDrive(context.Background(), flags.Arg(0))
	if err != nil {
		return err
	}
	changes, err := c.Diff(context.Background(), drive.ID, *from, *to, *limit)
	if err != nil {
		return err
	}
	if *jsonOutput {
		return json.NewEncoder(stdout).Encode(changes)
	}
	for _, change := range changes {
		fmt.Fprintf(stdout, "%-8s %s\n", change.Change, change.Path)
	}
	if len(changes) == 0 {
		fmt.Fprintln(stdout, "No file-level changes.")
	}
	return nil
}

func errorsCommand(args []string, stdout, stderr io.Writer) error {
	defaults, _ := server.DefaultCatalogPath()
	flags := flag.NewFlagSet("errors", flag.ContinueOnError)
	flags.SetOutput(stderr)
	dbPath := flags.String("db", defaults, "catalog database path")
	snapshotID := flags.Int64("snapshot", 0, "snapshot ID (default: the drive's most recent scan, any status)")
	limit := flags.Int("limit", 100, "maximum errors to list")
	jsonOutput := flags.Bool("json", false, "print machine-readable JSON")
	if err := flags.Parse(interspersed(args, "json")); err != nil {
		return err
	}
	if flags.NArg() != 1 {
		return errors.New("usage: coldshelf errors DRIVE [--snapshot N] [--limit N] [--json]")
	}
	c, err := catalog.Open(*dbPath)
	if err != nil {
		return err
	}
	defer c.Close()
	ctx := context.Background()
	drive, err := c.ResolveDrive(ctx, flags.Arg(0))
	if err != nil {
		return err
	}
	id := *snapshotID
	if id == 0 {
		snapshots, err := c.ListSnapshots(ctx, drive.ID)
		if err != nil {
			return err
		}
		for _, snapshot := range snapshots {
			id = max(id, snapshot.ID)
		}
		if id == 0 {
			return fmt.Errorf("drive %s has no snapshots", drive.Name)
		}
	}
	report, err := c.SnapshotErrors(ctx, id, *limit)
	if err != nil {
		return err
	}
	if report.DriveID != drive.ID {
		return fmt.Errorf("snapshot %d does not belong to drive %s", id, drive.Name)
	}
	if *jsonOutput {
		return json.NewEncoder(stdout).Encode(report)
	}
	status := report.Status
	if report.Failure != "" {
		status += ": " + report.Failure
	}
	fmt.Fprintf(stdout, "%s · snapshot %d · %s\n", drive.Name, report.SnapshotID, status)
	if report.ErrorCount == 0 && report.Stored == 0 {
		fmt.Fprintln(stdout, "No read errors recorded.")
		return nil
	}
	fmt.Fprintf(stdout, "Read errors: %d counted, %d stored\n", report.ErrorCount, report.Stored)
	for _, item := range report.Errors {
		fmt.Fprintf(stdout, "  %-4s  %q  %s\n", item.Op, item.Path, item.Message)
	}
	if shown := int64(len(report.Errors)); shown < report.Stored {
		fmt.Fprintf(stdout, "Showing %d of %d stored errors; use --limit %d to list all.\n", shown, report.Stored, report.Stored)
	}
	if report.ErrorCount > report.Stored {
		fmt.Fprintf(stdout, "%d error(s) have no stored path: the snapshot was imported from another catalog, scanned before per-path tracking, or had more than %d errors.\n",
			report.ErrorCount-report.Stored, catalog.MaxStoredScanErrors)
	}
	return nil
}

func labelCommand(args []string, stdout, stderr io.Writer) error {
	defaults, _ := server.DefaultCatalogPath()
	flags := flag.NewFlagSet("label", flag.ContinueOnError)
	flags.SetOutput(stderr)
	dbPath := flags.String("db", defaults, "catalog database path")
	outPath := flags.String("out", "", "output SVG path")
	if err := flags.Parse(interspersed(args)); err != nil {
		return err
	}
	if flags.NArg() != 1 {
		return errors.New("label requires a drive ID or name")
	}
	c, err := catalog.Open(*dbPath)
	if err != nil {
		return err
	}
	defer c.Close()
	drive, err := c.ResolveDrive(context.Background(), flags.Arg(0))
	if err != nil {
		return err
	}
	value, err := label.SVG(drive, false)
	if err != nil {
		return err
	}
	if *outPath == "" {
		*outPath = "coldshelf-" + drive.ID + ".svg"
	}
	if err := os.WriteFile(*outPath, value, 0o644); err != nil {
		return err
	}
	abs, _ := filepath.Abs(*outPath)
	fmt.Fprintln(stdout, abs)
	return nil
}

func exportCommand(args []string, stdout, stderr io.Writer) error {
	defaults, _ := server.DefaultCatalogPath()
	flags := flag.NewFlagSet("export", flag.ContinueOnError)
	flags.SetOutput(stderr)
	dbPath := flags.String("db", defaults, "catalog database path")
	format := flags.String("format", "json", "json or csv")
	outPath := flags.String("out", "-", "output path or - for stdout")
	if err := flags.Parse(args); err != nil {
		return err
	}
	c, err := catalog.Open(*dbPath)
	if err != nil {
		return err
	}
	defer c.Close()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	var export func(context.Context, io.Writer) error
	switch strings.ToLower(*format) {
	case "json":
		export = c.ExportJSON
	case "csv":
		export = c.ExportCSV
	default:
		return errors.New("--format must be json or csv")
	}
	if *outPath == "-" {
		return export(ctx, stdout)
	}
	return writeFileReplacing(*outPath, func(w io.Writer) error { return export(ctx, w) })
}

// writeFileReplacing streams into a temporary file next to path and renames it
// over path only after a complete, synced write, so a failed or interrupted
// export never leaves a truncated file. Like before streaming, an existing
// export at path is replaced.
func writeFileReplacing(path string, write func(io.Writer) error) error {
	temp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".partial-*")
	if err != nil {
		return err
	}
	defer os.Remove(temp.Name())
	err = write(temp)
	if err = errors.Join(err, temp.Sync(), temp.Close()); err != nil {
		return err
	}
	return os.Rename(temp.Name(), path)
}

type backupOptions struct {
	dbPath     string
	outPath    string
	jsonOutput bool
}

func parseBackupOptions(args []string, stderr io.Writer) (backupOptions, error) {
	defaults, _ := server.DefaultCatalogPath()
	flags := flag.NewFlagSet("backup", flag.ContinueOnError)
	flags.SetOutput(stderr)
	dbPath := flags.String("db", defaults, "catalog database path")
	outPath := flags.String("out", "", "new backup file; an existing file is never replaced")
	jsonOutput := flags.Bool("json", false, "print machine-readable JSON")
	if err := flags.Parse(args); err != nil {
		return backupOptions{}, err
	}
	if flags.NArg() != 0 || strings.TrimSpace(*outPath) == "" {
		return backupOptions{}, errors.New("usage: coldshelf backup --out FILE [--db PATH] [--json]")
	}
	return backupOptions{dbPath: *dbPath, outPath: *outPath, jsonOutput: *jsonOutput}, nil
}

func backupCommand(args []string, stdout, stderr io.Writer) error {
	options, err := parseBackupOptions(args, stderr)
	if err != nil {
		return err
	}
	// catalog.Open would create an empty catalog, and an empty "verified"
	// backup from a mistyped --db is worse than an error.
	if _, err := os.Stat(options.dbPath); err != nil {
		return fmt.Errorf("catalog %s cannot be backed up: %w", options.dbPath, err)
	}
	c, err := catalog.Open(options.dbPath)
	if err != nil {
		return err
	}
	defer c.Close()
	result, err := c.Backup(context.Background(), options.outPath)
	if err != nil {
		return err
	}
	if options.jsonOutput {
		return json.NewEncoder(stdout).Encode(result)
	}
	fmt.Fprintf(stdout, "Verified backup written to %s\n", result.Path)
	fmt.Fprintf(stdout, "  Size:        %s\n", humanBytes(result.SizeBytes))
	fmt.Fprintf(stdout, "  SHA-256:     %s\n", result.SHA256)
	fmt.Fprintf(stdout, "  Contents:    %d drives, %d complete snapshots, %d entries\n", result.Drives, result.CompleteSnapshots, result.Entries)
	fmt.Fprintf(stdout, "  Duration:    %s\n", (time.Duration(result.DurationMillis) * time.Millisecond).String())
	return nil
}

func importEFUCommand(args []string, stdout, stderr io.Writer) error {
	defaults, _ := server.DefaultCatalogPath()
	flags := flag.NewFlagSet("import-efu", flag.ContinueOnError)
	flags.SetOutput(stderr)
	dbPath := flags.String("db", defaults, "catalog database path")
	name := flags.String("name", "", "name for the imported drive")
	location := flags.String("location", "", "physical drive location")
	stripPrefix := flags.String("strip-prefix", "", "path prefix to remove from EFU entries")
	if err := flags.Parse(interspersed(args)); err != nil {
		return err
	}
	if flags.NArg() != 1 || strings.TrimSpace(*name) == "" {
		return errors.New("usage: coldshelf import-efu FILE --name NAME")
	}
	file, err := os.Open(flags.Arg(0))
	if err != nil {
		return err
	}
	defer file.Close()
	c, err := catalog.Open(*dbPath)
	if err != nil {
		return err
	}
	defer c.Close()
	drive, err := c.CreateDrive(context.Background(), catalog.NewDrive{Name: *name, SourcePath: *stripPrefix, Location: *location, Tags: []string{"efu-import"}})
	if err != nil {
		return err
	}
	writer, err := c.StartSnapshot(context.Background(), drive.ID, *stripPrefix, "imported")
	if err != nil {
		return err
	}
	result, err := importer.EFU(file, *stripPrefix, writer.Add)
	if err != nil {
		_ = writer.Fail(err)
		return err
	}
	snapshot, err := writer.Complete()
	if err != nil {
		return err
	}
	fmt.Fprintf(stdout, "Imported %d files and %d folders (%s) into %s · snapshot %d\n", result.Files, result.Directories, humanBytes(result.Bytes), drive.Name, snapshot.ID)
	return nil
}

type importCatalogOptions struct {
	dbPath          string
	sourcePath      string
	renameConflicts bool
	trustFullHashes bool
	dryRun          bool
	jsonOutput      bool
}

func parseImportCatalogOptions(args []string, stderr io.Writer) (importCatalogOptions, error) {
	defaults, err := server.DefaultCatalogPath()
	if err != nil {
		return importCatalogOptions{}, err
	}
	flags := flag.NewFlagSet("import-catalog", flag.ContinueOnError)
	flags.SetOutput(stderr)
	dbPath := flags.String("db", defaults, "target catalog database path")
	renameConflicts := flags.Bool("rename-conflicts", false, "rename a new drive when its name is already used")
	trustFullHashes := flags.Bool("trust-full-hashes", false, "preserve imported full SHA-256 claims without rereading files")
	dryRun := flags.Bool("dry-run", false, "validate and preview the merge without changing the target")
	jsonOutput := flags.Bool("json", false, "print machine-readable JSON")
	if err := flags.Parse(interspersed(args, "rename-conflicts", "trust-full-hashes", "dry-run", "json")); err != nil {
		return importCatalogOptions{}, err
	}
	if flags.NArg() != 1 {
		return importCatalogOptions{}, errors.New("usage: coldshelf import-catalog FILE [--dry-run] [--rename-conflicts] [--trust-full-hashes]")
	}
	return importCatalogOptions{
		dbPath:          *dbPath,
		sourcePath:      flags.Arg(0),
		renameConflicts: *renameConflicts,
		trustFullHashes: *trustFullHashes,
		dryRun:          *dryRun,
		jsonOutput:      *jsonOutput,
	}, nil
}

func importCatalogCommand(args []string, stdout, stderr io.Writer) error {
	options, err := parseImportCatalogOptions(args, stderr)
	if err != nil {
		return err
	}
	var target *catalog.Catalog
	cleanup := func() error { return nil }
	if options.dryRun {
		target, cleanup, err = catalog.OpenImportPreview(options.dbPath)
	} else {
		target, err = catalog.OpenImportTarget(options.dbPath)
	}
	if err != nil {
		return err
	}
	defer cleanup()
	defer target.Close()
	result, err := target.ImportCatalog(context.Background(), options.sourcePath, catalog.ImportCatalogOptions{
		RenameConflicts: options.renameConflicts,
		TrustFullHashes: options.trustFullHashes,
		DryRun:          options.dryRun,
	})
	if err != nil {
		return err
	}
	if options.jsonOutput {
		return json.NewEncoder(stdout).Encode(result)
	}
	action := "Imported"
	if result.DryRun {
		action = "Would import"
	}
	fmt.Fprintf(stdout, "%s %d new and %d updated snapshot(s), plus %d entries from %s\n", action, result.SnapshotsImported, result.SnapshotsUpdated, result.EntriesImported, result.Source)
	fmt.Fprintf(stdout, "  Drives:      %d new, %d existing\n", result.DrivesAdded, result.DrivesMerged)
	fmt.Fprintf(stdout, "  Skipped:     %d already imported, %d incomplete\n", result.SnapshotsSkipped, result.IncompleteSnapshotsSkipped)
	if result.SnapshotsPreviouslyPruned > 0 {
		fmt.Fprintf(stdout, "  Pruned:      %d snapshot(s) previously pruned here were not brought back\n", result.SnapshotsPreviouslyPruned)
	}
	if result.FullHashesStripped > 0 {
		fmt.Fprintf(stdout, "  Hashes:      %d unverified full SHA-256 value(s) removed\n", result.FullHashesStripped)
	}
	if result.FullHashesPreserved > 0 {
		fmt.Fprintf(stdout, "  Hashes:      %d trusted full SHA-256 value(s) preserved\n", result.FullHashesPreserved)
	}
	for _, renamed := range result.RenamedDrives {
		fmt.Fprintf(stdout, "  Renamed:     %s -> %s (%s)\n", renamed.From, renamed.To, renamed.DriveID)
	}
	if result.DryRun {
		fmt.Fprintln(stdout, "  Target was not changed.")
	}
	return nil
}

type demoOptions struct {
	dbPath      string
	listen      string
	serve       bool
	openBrowser bool
}

func parseDemoOptions(args []string, stderr io.Writer) (demoOptions, error) {
	flags := flag.NewFlagSet("demo", flag.ContinueOnError)
	flags.SetOutput(stderr)
	dbPath := flags.String("db", "coldshelf-demo.db", "demo catalog path")
	serve := flags.Bool("serve", false, "serve the demo after creating it")
	listen := flags.String("listen", "127.0.0.1:4877", "loopback address")
	openBrowserFlag := flags.Bool("open", false, "open the browser; requires --serve")
	if err := flags.Parse(args); err != nil {
		return demoOptions{}, err
	}
	if *openBrowserFlag && !*serve {
		return demoOptions{}, errors.New("--open requires --serve")
	}
	return demoOptions{
		dbPath:      *dbPath,
		listen:      *listen,
		serve:       *serve,
		openBrowser: *openBrowserFlag,
	}, nil
}

func demoCommand(args []string, stdout, stderr io.Writer) error {
	options, err := parseDemoOptions(args, stderr)
	if err != nil {
		return err
	}
	abs, err := filepath.Abs(options.dbPath)
	if err != nil {
		return err
	}
	for _, suffix := range []string{"", "-wal", "-shm"} {
		if err := os.Remove(abs + suffix); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("reset demo catalog: %w", err)
		}
	}
	c, err := catalog.Open(abs)
	if err != nil {
		return err
	}
	if err := seedDemo(c); err != nil {
		c.Close()
		return err
	}
	fmt.Fprintf(stdout, "Demo catalog created: %s\n", abs)
	if !options.serve {
		return c.Close()
	}
	srv, err := server.New(c, version)
	if err != nil {
		c.Close()
		return err
	}
	defer c.Close()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	openBrowserIfRequested(options.openBrowser, "http://"+options.listen, stderr, openBrowser, 250*time.Millisecond)
	return srv.ListenAndServe(ctx, options.listen)
}

func seedDemo(c *catalog.Catalog) error {
	type demoDrive struct {
		name, source, location string
		tags                   []string
		groups                 []demoGroup
		capacity               uint64
	}
	drives := []demoDrive{
		{"Amber Archive", `E:\\AMBER_ARCHIVE`, "Blue case · shelf B", []string{"client-work", "video", "2019–2024"}, []demoGroup{{"Projects/Aurora/Camera", "AURORA_A_CAM_%04d.mov", 168, 11_800_000_000}, {"Projects/NeonHarbor/Exports", "NH_MASTER_%03d.mov", 42, 24_200_000_000}, {"Audio/Field", "FIELD_%04d.wav", 320, 94_000_000}, {"Documents/Invoices", "invoice_%04d.pdf", 760, 420_000}}, 4_000_000_000_000},
		{"Silver Photos", `F:\\SILVER_PHOTOS`, "Fireproof box · slot 03", []string{"photography", "raw", "family"}, []demoGroup{{"Photos/2025/Iceland/RAW", "DSC_%05d.ARW", 1280, 48_000_000}, {"Photos/2024/Family", "IMG_%05d.CR3", 940, 36_000_000}, {"Lightroom/Previews", "preview_%05d.jpg", 2100, 1_200_000}}, 128_000_000_000},
		{"Field Backup 07", `/Volumes/FIELD_BACKUP_07`, "Black Pelican · bay 7", []string{"field", "backup", "research"}, []demoGroup{{"Research/Microscopy/Raw", "sample_%04d.tif", 610, 820_000_000}, {"Research/Measurements", "sweep_%05d.csv", 3400, 580_000}, {"Recovery/Checksums", "manifest_%03d.sha256", 88, 84_000}}, 1_000_000_000_000},
	}
	for index, input := range drives {
		drive, err := c.CreateDrive(context.Background(), catalog.NewDrive{Name: input.name, SourcePath: input.source, Location: input.location, Tags: input.tags, Notes: "Generated demonstration catalog; no source files are required."})
		if err != nil {
			return err
		}
		entries := generateDemoEntries(input.groups, index)
		if index == 0 {
			old := append([]catalog.Entry(nil), entries...)
			old = old[:len(old)-14]
			if err := writeDemoSnapshot(c, drive.ID, input.source, old, time.Now().AddDate(0, -2, 0)); err != nil {
				return err
			}
		}
		if err := writeDemoSnapshot(c, drive.ID, input.source, entries, time.Now().Add(-time.Duration(index+1)*22*time.Hour)); err != nil {
			return err
		}
		var used uint64
		for _, entry := range entries {
			used += uint64(entry.Size)
		}
		if err := c.RecordCapacity(context.Background(), drive.ID, device.Space{Total: input.capacity, Free: input.capacity - used}); err != nil {
			return err
		}
	}
	return nil
}

type demoGroup struct {
	directory, pattern string
	count              int
	size               int64
}

// generateDemoEntries spreads modification times from the last few days
// back over several years, so every period of the space-over-time chart has
// something to show.
func generateDemoEntries(groups []demoGroup, driveIndex int) []catalog.Entry {
	seenDirs := make(map[string]bool)
	entries := make([]catalog.Entry, 0)
	baseTime := time.Now().UTC().Truncate(time.Hour).Add(-time.Duration(driveIndex+1) * 5 * time.Hour)
	for groupIndex, group := range groups {
		parts := strings.Split(group.directory, "/")
		for partIndex := range parts {
			dir := strings.Join(parts[:partIndex+1], "/")
			if seenDirs[dir] {
				continue
			}
			seenDirs[dir] = true
			parent := ""
			if partIndex > 0 {
				parent = strings.Join(parts[:partIndex], "/")
			}
			entries = append(entries, catalog.Entry{Path: dir, ParentPath: parent, Name: parts[partIndex], Kind: "directory", ModifiedAt: baseTime})
		}
		for i := 1; i <= group.count; i++ {
			name := fmt.Sprintf(group.pattern, i)
			ext := strings.ToLower(strings.TrimPrefix(filepath.Ext(name), "."))
			size := group.size + int64((i*7919+groupIndex*173)%900_000)
			hash := ""
			if i == 1 && groupIndex == 0 && driveIndex < 2 {
				hash = "sha256:9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08"
				size = 42_424_242
			}
			entries = append(entries, catalog.Entry{Path: group.directory + "/" + name, ParentPath: group.directory, Name: name, Extension: ext, Kind: "file", Size: size, ModifiedAt: baseTime.Add(-time.Duration(i*(groupIndex+1)) * 6 * time.Hour), Hash: hash})
		}
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Path < entries[j].Path })
	return entries
}

func writeDemoSnapshot(c *catalog.Catalog, driveID, source string, entries []catalog.Entry, _ time.Time) error {
	writer, err := c.StartSnapshot(context.Background(), driveID, source, "demo")
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if err := writer.Add(entry); err != nil {
			_ = writer.Fail(err)
			return err
		}
	}
	_, err = writer.Complete()
	return err
}

func splitTags(value string) []string {
	if strings.TrimSpace(value) == "" {
		return nil
	}
	return strings.Split(value, ",")
}

type stringListFlag []string

func (s *stringListFlag) String() string         { return strings.Join(*s, ",") }
func (s *stringListFlag) Set(value string) error { *s = append(*s, value); return nil }

func interspersed(args []string, booleanFlags ...string) []string {
	booleans := make(map[string]bool, len(booleanFlags))
	for _, name := range booleanFlags {
		booleans[name] = true
	}
	options := make([]string, 0, len(args))
	positionals := make([]string, 0, len(args))
	for index := 0; index < len(args); index++ {
		value := args[index]
		if value == "--" {
			positionals = append(positionals, args[index+1:]...)
			break
		}
		if !strings.HasPrefix(value, "-") || value == "-" {
			positionals = append(positionals, value)
			continue
		}
		options = append(options, value)
		name := strings.TrimLeft(strings.SplitN(value, "=", 2)[0], "-")
		if strings.Contains(value, "=") || booleans[name] {
			continue
		}
		if index+1 < len(args) {
			index++
			options = append(options, args[index])
		}
	}
	return append(options, positionals...)
}

func humanBytes(value int64) string {
	units := []string{"B", "KB", "MB", "GB", "TB", "PB"}
	amount := float64(value)
	unit := 0
	for amount >= 1000 && unit < len(units)-1 {
		amount /= 1000
		unit++
	}
	if unit == 0 {
		return strconv.FormatInt(value, 10) + " " + units[unit]
	}
	return fmt.Sprintf("%.2f %s", amount, units[unit])
}

func openBrowserIfRequested(enabled bool, url string, stderr io.Writer, opener func(string) error, delay time.Duration) {
	if !enabled {
		return
	}
	go func() {
		time.Sleep(delay)
		if err := opener(url); err != nil {
			fmt.Fprintln(stderr, "Could not open browser:", err)
		}
	}()
}

func openBrowser(url string) error {
	var command *exec.Cmd
	switch runtime.GOOS {
	case "windows":
		command = exec.Command("rundll32", "url.dll,FileProtocolHandler", url)
	case "darwin":
		command = exec.Command("open", url)
	default:
		command = exec.Command("xdg-open", url)
	}
	return command.Start()
}
