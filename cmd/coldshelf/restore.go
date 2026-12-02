package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/CAOShurong/coldshelf/internal/catalog"
	"github.com/CAOShurong/coldshelf/internal/restore"
	"github.com/CAOShurong/coldshelf/internal/server"
)

const restoreUsage = "usage: coldshelf restore DRIVE --path MOUNT --dest DIR [--prefix P]... [--files-from FILE] [--resume] [--order path|tape] [--allow-unhashed] [--max-rate RATE] [--force-identity] [--json]\n" +
	"       coldshelf restore --project NAME --drive DRIVE --path MOUNT --dest DIR [--resume] [--order path|tape] [--allow-unhashed] [--max-rate RATE] [--force-identity] [--json]"

type restoreOptions struct {
	dbPath        string
	drive         string
	project       string
	mount         string
	dest          string
	prefixes      []string
	filesFrom     string
	resume        bool
	order         string
	allowUnhashed bool
	forceIdentity bool
	maxRate       int64
	json          bool
}

func parseRestoreOptions(args []string, stderr io.Writer) (restoreOptions, error) {
	defaults, _ := server.DefaultCatalogPath()
	flags := flag.NewFlagSet("restore", flag.ContinueOnError)
	flags.SetOutput(stderr)
	var prefixes stringListFlag
	dbPath := flags.String("db", defaults, "catalog database path")
	mount := flags.String("path", "", "directory where the drive is mounted (mount it read-only)")
	dest := flags.String("dest", "", "existing directory to restore into, on another drive; existing files are never replaced")
	flags.Var(&prefixes, "prefix", "restore only this file or directory (relative to the drive root); repeatable")
	project := flags.String("project", "", "restore the folders of this project that are on --drive")
	driveFlag := flags.String("drive", "", "with --project, the drive to restore from")
	filesFrom := flags.String("files-from", "", "restore the files and directories listed in FILE, one per line")
	resume := flags.Bool("resume", false, "continue the drive's latest restore if it was interrupted")
	order := flags.String("order", "", "read order: path (default) or tape, by LTFS position for LTO tapes (see docs/TAPE.md)")
	allowUnhashed := flags.Bool("allow-unhashed", false, "also copy files without a full SHA-256, reported as unverified")
	forceIdentity := flags.Bool("force-identity", false, "restore even if the mount's physical identity says it is another drive")
	jsonOutput := flags.Bool("json", false, "print machine-readable JSON")
	maxRate := rateFlag(flags, "limit reads from the drive to this many bytes per second, such as 50M or 1G")
	if err := flags.Parse(interspersed(args, "resume", "allow-unhashed", "force-identity", "json")); err != nil {
		return restoreOptions{}, err
	}
	drive := *driveFlag
	if *project == "" && flags.NArg() == 1 && drive == "" {
		drive = flags.Arg(0)
	} else if *project == "" || flags.NArg() != 0 || drive == "" || len(prefixes) > 0 || *filesFrom != "" {
		return restoreOptions{}, errors.New(restoreUsage) // --project selects the folders: no --prefix or --files-from
	}
	if strings.TrimSpace(*mount) == "" || strings.TrimSpace(*dest) == "" {
		return restoreOptions{}, errors.New(restoreUsage)
	}
	return restoreOptions{dbPath: *dbPath, drive: drive, project: *project, mount: *mount, dest: *dest, prefixes: prefixes,
		filesFrom: *filesFrom, resume: *resume, order: *order, allowUnhashed: *allowUnhashed, forceIdentity: *forceIdentity,
		maxRate: *maxRate, json: *jsonOutput}, nil
}

// readFilesFrom reads one catalog path per line (LF or CRLF); empty lines are
// ignored. Every other character, leading spaces included, is part of a name.
func readFilesFrom(path string) ([]string, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("--files-from: %w", err)
	}
	defer file.Close()
	var out []string
	lines := bufio.NewScanner(file)
	lines.Buffer(make([]byte, 64*1024), 1<<20)
	for lines.Scan() {
		if line := strings.TrimSuffix(lines.Text(), "\r"); line != "" {
			out = append(out, line)
		}
	}
	if err := lines.Err(); err != nil {
		return nil, fmt.Errorf("--files-from: %w", err)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("--files-from: %s lists no paths", path)
	}
	return out, nil
}

func restoreCommand(args []string, stdout, stderr io.Writer) error {
	options, err := parseRestoreOptions(args, stderr)
	if err != nil {
		return err
	}
	prefixes := options.prefixes
	if options.filesFrom != "" {
		listed, err := readFilesFrom(options.filesFrom)
		if err != nil {
			return err
		}
		prefixes = append(prefixes, listed...)
	}
	// catalog.Open would create an empty catalog from a mistyped --db.
	if _, err := os.Stat(options.dbPath); err != nil {
		return fmt.Errorf("catalog %s: %w", options.dbPath, err)
	}
	c, err := catalog.Open(options.dbPath)
	if err != nil {
		return err
	}
	defer c.Close()
	// Ctrl-C or SIGTERM stops between reads: the file being copied is
	// discarded (its temporary file removed) and the run is interrupted.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	drive, err := c.ResolveDrive(ctx, options.drive)
	if err != nil {
		return err
	}
	if options.project != "" && !options.resume { // a resumed run keeps its own selection
		if prefixes, err = projectPrefixes(ctx, c, options.project, drive); err != nil {
			return err
		}
	}
	if found, count := restore.LeftoverTemps(options.dest, 3); count > 0 {
		fmt.Fprintf(stderr, "Warning: %d temporary file(s) left by an interrupted restore under %s (never at a final name; safe to delete): %s\n",
			count, options.dest, strings.Join(found, ", "))
	}
	started := time.Now()
	var reported time.Time
	var last restore.Progress
	run, runErr := restore.Run(ctx, c, drive.ID, restore.Options{Mount: options.mount, Dest: options.dest, Prefixes: prefixes,
		AllowUnhashed: options.allowUnhashed, Resume: options.resume, Order: options.order, ForceIdentity: options.forceIdentity,
		Identify: identifyWarning(stderr), MaxRate: options.maxRate, OnProgress: func(progress restore.Progress) {
			last = progress
			if !options.json && time.Since(reported) >= 250*time.Millisecond {
				reported = time.Now()
				fmt.Fprint(stderr, "\r"+restoreProgressLine(progress))
			}
		}})
	if !options.json && last.Files > 0 {
		fmt.Fprintln(stderr, "\r"+restoreProgressLine(last))
	}
	if run.ID == 0 {
		return runErr // refused: nothing was written and no run was created or changed
	}
	// ponytail: lists at most 10000 items; the catalog keeps them all.
	items, total, err := c.RestoreItems(context.Background(), run.ID, 10000)
	if err != nil {
		return errors.Join(runErr, err)
	}
	if options.json {
		if err := json.NewEncoder(stdout).Encode(struct {
			Run        catalog.RestoreRun    `json:"run"`
			TotalItems int64                 `json:"total_items"`
			Items      []catalog.RestoreItem `json:"items"`
		}{run, total, items}); err != nil {
			return err
		}
	} else {
		printRestoreSummary(stdout, drive, run, items, total, time.Since(started))
	}
	if runErr != nil {
		return runErr
	}
	if problems := run.Problems(); problems > 0 {
		return problemsFoundError{fmt.Sprintf("%d file(s) were not restored; see the list above", problems)}
	}
	if run.Files() == 0 {
		return problemsFoundError{"nothing was restored: the selection holds no files"}
	}
	return nil
}

func restoreProgressLine(p restore.Progress) string {
	files, bytes := p.PriorFiles+p.Files, p.PriorBytes+p.Bytes
	if p.TotalFiles == 0 {
		return fmt.Sprintf("Processed %d files · %s", files, humanBytes(bytes))
	}
	return fmt.Sprintf("Processed %d of %d files · %s of %s", files, p.TotalFiles, humanBytes(bytes), humanBytes(p.TotalBytes))
}

func printRestoreSummary(w io.Writer, drive catalog.Drive, run catalog.RestoreRun, items []catalog.RestoreItem, total int64, elapsed time.Duration) {
	fmt.Fprintf(w, "Restore %d of %s · %s\n", run.ID, drive.Name, run.Status)
	if run.Failure != "" {
		fmt.Fprintf(w, "  Stopped:     %s\n", run.Failure)
	}
	selection := "everything"
	if len(run.Selection) > 0 {
		selection = fmt.Sprintf("%d path(s)", len(run.Selection))
	}
	fmt.Fprintf(w, "  Into:        %s\n  Snapshot:    %d (%s)\n", run.DestPath, run.SnapshotID, selection)
	fmt.Fprintf(w, "  Restored:    %d (SHA-256 verified)\n  Present:     %d (already there, same SHA-256)\n", run.FilesRestored, run.FilesPresent)
	if run.FilesUnverified > 0 || run.AllowUnhashed {
		fmt.Fprintf(w, "  Unverified:  %d (copied without a catalog SHA-256)\n", run.FilesUnverified)
	}
	fmt.Fprintf(w, "  Conflicts:   %d (destination differs; left untouched)\n  Corrupt:     %d (source differs from the catalog; not restored)\n",
		run.FilesConflict, run.FilesCorrupt)
	fmt.Fprintf(w, "  Missing:     %d\n  Unreadable:  %d\n  Skipped:     %d (symbolic links and special files, by design)\n",
		run.FilesMissing, run.FilesUnreadable, run.FilesSkipped)
	if run.FilesUnwritable > 0 {
		fmt.Fprintf(w, "  Unwritable:  %d (names the destination filesystem cannot hold)\n", run.FilesUnwritable)
	}
	if run.FilesUnhashed > 0 {
		fmt.Fprintf(w, "  Unhashed:    %d (not copied; pass --allow-unhashed to copy them unverified)\n", run.FilesUnhashed)
	}
	fmt.Fprintf(w, "  Written:     %s\n  Took:        %s\n", humanBytes(run.BytesWritten), elapsed.Round(time.Millisecond))
	for index, item := range items {
		if index == 20 {
			break
		}
		line := fmt.Sprintf("  %-14s  %q", item.Outcome, item.Path)
		if item.Message != "" {
			line += "  " + item.Message
		}
		fmt.Fprintln(w, line)
		for _, copy := range item.Copies {
			state := "not verified"
			if copy.Verified {
				state = "verified " + copy.VerifiedAt.Format("2006-01-02")
			}
			fmt.Fprintf(w, "      copy on %s at %q (%s)\n", copy.DriveName, copy.Path, state)
		}
		if len(item.Copies) == 0 && (item.Outcome == "corrupt_source" || item.Outcome == "missing" || item.Outcome == "unreadable") {
			fmt.Fprintln(w, "      no other copy with this SHA-256 in the catalog")
		}
	}
	if total > 20 {
		fmt.Fprintf(w, "  %d more: coldshelf restore ... --json, or GET /api/restores/%d/items\n", total-20, run.ID)
	}
	if run.Status == "complete" && run.FilesCorrupt+run.FilesMissing+run.FilesUnreadable > 0 {
		fmt.Fprintln(w, "  Mount a drive that holds a copy and restore the listed paths from it into the same destination with --prefix.")
	}
}

// projectPrefixes returns the project's roots on drive as restore prefixes;
// nil (everything) when one root is the whole drive.
func projectPrefixes(ctx context.Context, c *catalog.Catalog, name string, drive catalog.Drive) ([]string, error) {
	project, err := c.ResolveProject(ctx, name)
	if err != nil {
		return nil, fmt.Errorf("%w: %q", err, name)
	}
	var prefixes []string
	for _, root := range project.Roots {
		if root.Drive.ID != drive.ID {
			continue
		}
		if root.Path == "" {
			return nil, nil
		}
		prefixes = append(prefixes, root.Path)
	}
	if len(prefixes) == 0 {
		return nil, fmt.Errorf("project %s has no folder on drive %s", project.Name, drive.Name)
	}
	return prefixes, nil
}
