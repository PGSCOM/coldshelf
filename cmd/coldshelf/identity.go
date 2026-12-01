package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"time"

	"github.com/CAOShurong/coldshelf/internal/catalog"
	"github.com/CAOShurong/coldshelf/internal/device"
	"github.com/CAOShurong/coldshelf/internal/server"
)

type identityOptions struct {
	dbPath, drive, mount string
	json                 bool
}

func parseIdentityOptions(args []string, stderr io.Writer) (identityOptions, error) {
	defaults, _ := server.DefaultCatalogPath()
	flags := flag.NewFlagSet("identity", flag.ContinueOnError)
	flags.SetOutput(stderr)
	dbPath := flags.String("db", defaults, "catalog database path")
	mount := flags.String("path", "", "mount point to identify and compare with the drive")
	jsonOutput := flags.Bool("json", false, "print machine-readable JSON")
	if err := flags.Parse(interspersed(args, "json")); err != nil {
		return identityOptions{}, err
	}
	if flags.NArg() != 1 {
		return identityOptions{}, errors.New("usage: coldshelf identity DRIVE [--path MOUNT] [--json]")
	}
	return identityOptions{dbPath: *dbPath, drive: flags.Arg(0), mount: *mount, json: *jsonOutput}, nil
}

// identityCommand shows a drive's recorded physical identities and their
// conflicts; with --path it also identifies a mount and gives the verdict
// verify and scan would act on (exit 2 when they would refuse it).
func identityCommand(args []string, stdout, stderr io.Writer) error {
	options, err := parseIdentityOptions(args, stderr)
	if err != nil {
		return err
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
	stored, err := c.DriveIdentities(ctx, drive.ID)
	if err != nil {
		return err
	}
	report := struct {
		Drive     catalog.DriveRef         `json:"drive"`
		Stored    []catalog.StoredIdentity `json:"stored"`
		Conflicts int                      `json:"conflicts"`
		Mount     string                   `json:"mount,omitempty"`
		Current   []device.Identity        `json:"current,omitempty"`
		Check     *catalog.IdentityCheck   `json:"check,omitempty"`
	}{Drive: catalog.DriveRef{ID: drive.ID, Name: drive.Name}, Stored: stored}
	for _, item := range stored {
		if item.Conflict {
			report.Conflicts++
		}
	}
	var refusal error
	if options.mount != "" {
		if report.Mount, err = filepath.Abs(options.mount); err != nil {
			return err
		}
		if report.Current, err = device.Identify(report.Mount); err != nil {
			return fmt.Errorf("identify %s: %w", report.Mount, err)
		}
		check, err := c.CheckIdentity(ctx, drive.ID, report.Current)
		if err != nil {
			return err
		}
		report.Check, refusal = &check, check.Err(drive.Name, report.Mount)
	}
	if options.json {
		if err := json.NewEncoder(stdout).Encode(report); err != nil {
			return err
		}
	} else {
		printIdentity(stdout, drive, stored, report.Mount, report.Current, report.Check)
	}
	if refusal != nil {
		return problemsFoundError{refusal.Error()}
	}
	return nil
}

func printIdentity(w io.Writer, drive catalog.Drive, stored []catalog.StoredIdentity, mount string, current []device.Identity, check *catalog.IdentityCheck) {
	fmt.Fprintf(w, "Identity of %s (%s)\n", drive.Name, drive.ID)
	if len(stored) == 0 {
		fmt.Fprintln(w, "  Nothing recorded yet: a successful scan or verify of the drive's mount point records it.")
	}
	for _, item := range stored {
		note := fmt.Sprintf("seen %s to %s", item.FirstSeen.Local().Format(time.DateOnly), item.LastSeen.Local().Format(time.DateOnly))
		if !item.Strong {
			note += ", a hint only"
		}
		var names []string
		for _, other := range item.SharedWith {
			names = append(names, fmt.Sprintf("%q (%s)", other.Name, other.ID))
		}
		switch {
		case item.Conflict:
			note += "; CONFLICT: also recorded on " + strings.Join(names, ", ") + " (a clone?), so it never decides"
		case len(names) > 0:
			note += "; same disk as " + strings.Join(names, ", ")
		}
		fmt.Fprintf(w, "  %-14s %s  %s\n", item.Kind, item.Value, note)
	}
	if check == nil {
		return
	}
	fmt.Fprintf(w, "Mount %s\n", mount)
	if len(current) == 0 {
		fmt.Fprintln(w, "  No physical identity (not a mount point, or not readable on this system).")
	}
	for _, id := range current {
		fmt.Fprintf(w, "  %-14s %s\n", id.Kind, id.Value)
	}
	switch check.Verdict {
	case catalog.IdentityMatch:
		fmt.Fprintf(w, "Verdict: match; this mount is %s (verify still checks its top-level entries).\n", drive.Name)
	case catalog.IdentityUnknown:
		fmt.Fprintln(w, "Verdict: unknown; nothing comparable, so verify relies on its top-level entries check.")
	default:
		fmt.Fprintf(w, "Verdict: %s; %v\n", check.Verdict, check.Err(drive.Name, mount))
	}
}

// checkMountIdentity reads the physical identity of a scan root and refuses
// it, unless forced, when it belongs to another drive or, for an existing
// drive (drive.ID set), when it is not that drive's. It returns the
// identities to record once the scan succeeds.
func checkMountIdentity(ctx context.Context, c *catalog.Catalog, drive catalog.Drive, mount string, force bool, stderr io.Writer) ([]device.Identity, error) {
	ids, _ := identifyWarning(stderr)(mount)
	check, err := c.CheckIdentity(ctx, drive.ID, ids)
	if err != nil {
		return nil, err
	}
	if err := check.Err(drive.Name, mount); err != nil {
		if !force {
			return nil, err
		}
		fmt.Fprintf(stderr, "Warning: %v\nContinuing because of --force-identity.\n", err)
	}
	return ids, nil
}

// identifyWarning is device.Identify with a one-line warning when the
// identity cannot be read: the check then falls back to "unknown".
func identifyWarning(stderr io.Writer) func(string) ([]device.Identity, error) {
	return func(mount string) ([]device.Identity, error) {
		ids, err := device.Identify(mount)
		if err != nil {
			fmt.Fprintf(stderr, "Warning: could not read the physical identity of %s: %v\n", mount, err)
		}
		return ids, err
	}
}

func recordMountIdentity(c *catalog.Catalog, driveID string, ids []device.Identity, stderr io.Writer) {
	if err := c.RecordIdentities(context.Background(), driveID, ids); err != nil {
		fmt.Fprintf(stderr, "Warning: the scan is complete, but its physical identity was not recorded: %v\n", err)
	}
}
