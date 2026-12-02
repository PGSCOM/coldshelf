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
	"time"

	"github.com/CAOShurong/coldshelf/internal/catalog"
	"github.com/CAOShurong/coldshelf/internal/importer"
	"github.com/CAOShurong/coldshelf/internal/server"
)

// scanRemoteCommand catalogs a cloud copy from `rclone lsjson` (or an offline
// lsjson file). It never reads, downloads or uploads file content, and runs no
// rclone subcommand other than lsjson.
func scanRemoteCommand(args []string, stdout, stderr io.Writer) error {
	defaults, _ := server.DefaultCatalogPath()
	flags := flag.NewFlagSet("scan-remote", flag.ContinueOnError)
	flags.SetOutput(stderr)
	dbPath := flags.String("db", defaults, "catalog database path")
	remote := flags.String("rclone", "", "rclone remote and path, e.g. b2:backups/photos")
	fromJSON := flags.String("from-json", "", "read `rclone lsjson -R --hash --files-only` output from FILE instead of running rclone")
	trust := flags.Bool("trust-remote-hashes", false, "store the SHA-256 values the provider reports (not computed by ColdShelf)")
	location := flags.String("location", "", "where the copy lives (provider, region)")
	if err := flags.Parse(interspersed(args, "trust-remote-hashes")); err != nil {
		return err
	}
	if flags.NArg() != 1 || strings.TrimSpace(flags.Arg(0)) == "" || (*remote == "") == (*fromJSON == "") {
		return errors.New("usage: coldshelf scan-remote NAME (--rclone REMOTE:path | --from-json FILE) [--trust-remote-hashes]")
	}
	if *remote != "" {
		if err := importer.ValidateRemote(*remote); err != nil {
			return err
		}
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	var input *os.File
	if *fromJSON != "" {
		var err error
		if input, err = os.Open(*fromJSON); err != nil {
			return err
		}
		defer input.Close()
	}
	c, err := catalog.Open(*dbPath)
	if err != nil {
		return err
	}
	defer c.Close()
	name := flags.Arg(0)
	drive, err := c.ResolveDrive(ctx, name)
	if err != nil && err.Error() == "drive not found" { // catalog has no sentinel for this
		if drive, err = c.CreateDrive(ctx, catalog.NewDrive{Name: name, SourcePath: *remote, Location: *location, Tags: []string{"remote"}}); err != nil {
			return err
		}
		// A cloud copy is offsite by default; the policy stays editable.
		site, media := "remote", "cloud"
		if _, err := c.SetDrivePolicy(ctx, drive.ID, catalog.PolicyPatch{Site: &site, MediaType: &media}); err != nil {
			return err
		}
	} else if err != nil {
		return err
	}
	hashMode := "none"
	if *trust {
		hashMode = "imported"
	}
	writer, err := c.StartSnapshot(ctx, drive.ID, *remote, hashMode)
	if err != nil {
		return err
	}
	var result importer.RcloneResult
	if input != nil {
		result, err = importer.RcloneJSON(input, *trust, writer.Add)
	} else {
		listCtx, cancel := context.WithTimeout(ctx, 6*time.Hour)
		defer cancel()
		result, err = importer.RcloneList(listCtx, *remote, *trust, writer.Add)
	}
	if err != nil {
		_ = writer.Fail(err)
		return err
	}
	snapshot, err := writer.Complete()
	if err != nil {
		return err
	}
	fmt.Fprintf(stdout, "Cataloged %d files and %d folders (%s) of %s · snapshot %d · %d provider SHA-256 trusted\n",
		result.Files, result.Directories, humanBytes(result.Bytes), drive.Name, snapshot.ID, result.Hashed)
	return nil
}
