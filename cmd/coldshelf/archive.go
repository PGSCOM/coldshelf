package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"path/filepath"

	"github.com/CAOShurong/coldshelf/internal/archive"
	"github.com/CAOShurong/coldshelf/internal/catalog"
	"github.com/CAOShurong/coldshelf/internal/server"
)

// addIndexingArchive stores the entry and, if it is a .zip, .tar or .tar.gz,
// its members. A corrupt or over-limit archive is a scan error with op
// "archive"; the file itself is still cataloged and the scan goes on. The
// container is only opened for reading and member names are never used as
// paths.
func addIndexingArchive(ctx context.Context, w *catalog.SnapshotWriter, root string, entry catalog.Entry, limits archive.Limits) error {
	kind := archive.Kind(entry.Name)
	if kind == "" {
		return w.Add(entry)
	}
	found, err := archive.List(ctx, filepath.Join(root, filepath.FromSlash(entry.Path)), kind, limits)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		w.AddError(entry.Path, "archive", err)
		return w.Add(entry)
	}
	members := make([]catalog.ArchiveMember, len(found))
	for i, m := range found {
		members[i] = catalog.ArchiveMember{ContainerPath: entry.Path, MemberPath: m.Path, Size: m.Size, ModifiedAt: m.ModifiedAt, CRC32: m.CRC32}
	}
	return w.AddWithMembers(entry, members)
}

func archiveCommand(args []string, stdout, stderr io.Writer) error {
	defaults, _ := server.DefaultCatalogPath()
	flags := flag.NewFlagSet("archive", flag.ContinueOnError)
	flags.SetOutput(stderr)
	dbPath := flags.String("db", defaults, "catalog database path")
	limit := flags.Int("limit", 1000, "maximum members listed")
	jsonOutput := flags.Bool("json", false, "print machine-readable JSON")
	if err := flags.Parse(interspersed(args, "json")); err != nil {
		return err
	}
	if flags.NArg() != 2 {
		return errors.New("usage: coldshelf archive DRIVE ARCHIVE_PATH [--limit N] [--json]")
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
	members, err := c.ListArchiveMembers(ctx, drive.ID, flags.Arg(1), *limit)
	if err != nil {
		return err
	}
	if *jsonOutput {
		return json.NewEncoder(stdout).Encode(members)
	}
	for _, m := range members {
		fmt.Fprintf(stdout, "%s\t%s\n", humanBytes(m.Size), m.MemberPath)
	}
	if len(members) == 0 {
		fmt.Fprintln(stdout, "No members indexed for this path (scan with --index-archives).")
	}
	return nil
}
