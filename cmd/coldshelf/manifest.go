package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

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
	ctx := context.Background()
	drive, err := c.ResolveDrive(ctx, options.drive)
	if err != nil {
		return err
	}
	var summary catalog.ManifestSummary
	write := func(w io.Writer) error {
		summary, err = c.WriteManifest(ctx, drive.ID, options.snapshotID, w)
		if err == nil && summary.Files == 0 {
			// A manifest that checks nothing must never look like a success.
			err = fmt.Errorf("drive %s has no files with a full SHA-256 in snapshot %d; rescan with --hash full", drive.Name, summary.SnapshotID)
		}
		return err
	}
	if options.outPath == "" {
		err = write(stdout)
	} else {
		err = catalog.CreateFileNoReplace(options.outPath, write)
	}
	if err != nil {
		return err
	}
	where := "stdout"
	if options.outPath != "" {
		where = options.outPath
	}
	fmt.Fprintf(stderr, "%s · snapshot %d · %d file(s), %s → %s\n", drive.Name, summary.SnapshotID, summary.Files, humanBytes(summary.Bytes), where)
	if summary.Unhashed == 0 {
		return nil
	}
	fmt.Fprintf(stderr, "%d file(s) have no full SHA-256 and are NOT in the manifest:\n", summary.Unhashed)
	for _, path := range summary.UnhashedPaths {
		fmt.Fprintf(stderr, "  %q\n", path)
	}
	if listed := int64(len(summary.UnhashedPaths)); listed < summary.Unhashed {
		fmt.Fprintf(stderr, "  ... and %d more\n", summary.Unhashed-listed)
	}
	if options.allowUnhashed {
		return nil
	}
	return problemsFoundError{fmt.Sprintf("%d file(s) have no full hash; rescan with --hash full, or pass --allow-unhashed", summary.Unhashed)}
}
