package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/CAOShurong/coldshelf/internal/catalog"
	"github.com/CAOShurong/coldshelf/internal/server"
)

type manifestOptions struct {
	dbPath        string
	drive         string
	snapshotID    int64
	outPath       string
	allowUnhashed bool
}

func parseManifestOptions(args []string, stderr io.Writer) (manifestOptions, error) {
	defaults, _ := server.DefaultCatalogPath()
	flags := flag.NewFlagSet("manifest", flag.ContinueOnError)
	flags.SetOutput(stderr)
	dbPath := flags.String("db", defaults, "catalog database path")
	snapshotID := flags.Int64("snapshot", 0, "complete snapshot ID (default: the drive's latest complete scan)")
	outPath := flags.String("out", "", "new manifest file (default: stdout); an existing file is never replaced")
	allowUnhashed := flags.Bool("allow-unhashed", false, "exit 0 even if some files have no full SHA-256")
	if err := flags.Parse(interspersed(args, "allow-unhashed")); err != nil {
		return manifestOptions{}, err
	}
	if flags.NArg() != 1 || *snapshotID < 0 {
		return manifestOptions{}, errors.New("usage: coldshelf manifest DRIVE [--snapshot ID] [--out FILE] [--allow-unhashed]")
	}
	return manifestOptions{dbPath: *dbPath, drive: flags.Arg(0), snapshotID: *snapshotID,
		outPath: strings.TrimSpace(*outPath), allowUnhashed: *allowUnhashed}, nil
}

// manifestCommand prints a GNU sha256sum manifest of a drive, checkable with
// `sha256sum -c` from the drive's root without ColdShelf. The manifest goes to
// stdout or --out; the summary always goes to stderr.
func manifestCommand(args []string, stdout, stderr io.Writer) error {
	options, err := parseManifestOptions(args, stderr)
	if err != nil {
		return err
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
	// Ctrl-C cancels the row loop, so the temporary --out file is removed.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	drive, err := c.ResolveDrive(ctx, options.drive)
	if err != nil {
		return err
	}
	var summary catalog.ManifestSummary
	var problems error
	write := func(w io.Writer) error {
		var err error
		summary, err = c.WriteManifest(ctx, drive.ID, options.snapshotID, w)
		if err != nil {
			return err
		}
		if summary.Files == 0 {
			// A manifest that checks nothing must never look like a success.
			return fmt.Errorf("drive %s has no files with a full SHA-256 in snapshot %d; rescan with --hash full", drive.Name, summary.SnapshotID)
		}
		if summary.Unhashed > 0 && !options.allowUnhashed {
			problems = problemsFoundError{fmt.Sprintf("%d file(s) have no full hash; rescan with --hash full, or pass --allow-unhashed", summary.Unhashed)}
			if options.outPath != "" {
				// An incomplete manifest is not published as a file.
				return problems
			}
		}
		return nil
	}
	where := "stdout"
	if options.outPath == "" {
		err = write(stdout)
	} else {
		where = options.outPath
		err = catalog.CreateFileNoReplace(options.outPath, write)
		if problems != nil {
			where = "nothing written (pass --allow-unhashed to write it anyway)"
		}
	}
	if err != nil && problems == nil {
		return err
	}
	fmt.Fprintf(stderr, "%s · snapshot %d · %d file(s), %s → %s\n", drive.Name, summary.SnapshotID, summary.Files, humanBytes(summary.Bytes), where)
	printPaths(stderr, summary.Special, summary.SpecialPaths, "special file(s) (FIFO, socket, device) have no content to hash and are not in the manifest")
	printPaths(stderr, summary.Unhashed, summary.UnhashedPaths, "file(s) have no full SHA-256 and are NOT in the manifest")
	return problems
}

func printPaths(w io.Writer, count int64, paths []string, what string) {
	if count == 0 {
		return
	}
	fmt.Fprintf(w, "%d %s:\n", count, what)
	for _, path := range paths {
		fmt.Fprintf(w, "  %q\n", path)
	}
	if listed := int64(len(paths)); listed < count {
		fmt.Fprintf(w, "  ... and %d more\n", count-listed)
	}
}
