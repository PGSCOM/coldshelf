package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/CAOShurong/coldshelf/internal/catalog"
	"github.com/CAOShurong/coldshelf/internal/device"
	"github.com/CAOShurong/coldshelf/internal/server"
	"github.com/CAOShurong/coldshelf/internal/verify"
)

type identityOptions struct {
	dbPath, drive, mount   string
	json, adopt, confirmed bool
}

func parseIdentityOptions(args []string, stderr io.Writer) (identityOptions, error) {
	defaults, _ := server.DefaultCatalogPath()
	flags := flag.NewFlagSet("identity", flag.ContinueOnError)
	flags.SetOutput(stderr)
	dbPath := flags.String("db", defaults, "catalog database path")
	mount := flags.String("path", "", "mount point to identify and compare with the drive")
	jsonOutput := flags.Bool("json", false, "print machine-readable JSON")
	adopt := flags.Bool("adopt", false, "record the mount's identities for the drive (dry run unless --yes)")
	confirmed := flags.Bool("yes", false, "with --adopt, record them")
	if err := flags.Parse(interspersed(args, "json", "adopt", "yes")); err != nil {
		return identityOptions{}, err
	}
	const usage = "usage: coldshelf identity DRIVE [--path MOUNT [--adopt [--yes]]] [--json]"
	if flags.NArg() != 1 || (*adopt && strings.TrimSpace(*mount) == "") || (*confirmed && !*adopt) {
		return identityOptions{}, errors.New(usage)
	}
	return identityOptions{dbPath: *dbPath, drive: flags.Arg(0), mount: *mount, json: *jsonOutput, adopt: *adopt, confirmed: *confirmed}, nil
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
	if options.adopt {
		return adoptIdentity(ctx, c, drive, options, stdout)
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

// adoptIdentity records a mount's current identities for a drive, for a
// drive moved to an enclosure that reports a new WWN or serial (which the
// identity check refuses). Recorded values are never removed: every value
// recorded for a drive is accepted, so the drive also still works in its old
// enclosure. Refused when the mount is another drive's, or fails the
// top-level content check. Dry run unless confirmed.
func adoptIdentity(ctx context.Context, c *catalog.Catalog, drive catalog.Drive, options identityOptions, stdout io.Writer) error {
	mount, err := filepath.Abs(options.mount)
	if err != nil {
		return err
	}
	current, err := device.Identify(mount)
	if err != nil {
		return fmt.Errorf("identify %s: %w", mount, err)
	}
	if len(current) == 0 {
		return fmt.Errorf("refusing to adopt: %s has no physical identity (not the mount point of a whole filesystem, or not readable on this system)", mount)
	}
	check, err := c.CheckIdentity(ctx, drive.ID, current)
	if err != nil {
		return err
	}
	if check.Verdict == catalog.IdentityOtherDrive {
		return fmt.Errorf("refusing to adopt: %w", check.Err(drive.Name, mount))
	}
	if err := verify.CheckContent(ctx, c, drive.ID, mount); err != nil {
		return fmt.Errorf("refusing to adopt: %w", err)
	}
	stored, err := c.DriveIdentities(ctx, drive.ID)
	if err != nil {
		return err
	}
	var add []device.Identity
	for _, id := range current {
		if !slices.ContainsFunc(stored, func(item catalog.StoredIdentity) bool { return item.Identity == id }) {
			add = append(add, id)
		}
	}
	if options.confirmed {
		if err := c.RecordIdentities(ctx, drive.ID, current); err != nil {
			return err
		}
	}
	if options.json {
		return json.NewEncoder(stdout).Encode(struct {
			Drive    catalog.DriveRef      `json:"drive"`
			Mount    string                `json:"mount"`
			Verdict  string                `json:"verdict_before"`
			Add      []device.Identity     `json:"add"`
			Recorded bool                  `json:"recorded"`
			Check    catalog.IdentityCheck `json:"check"`
		}{catalog.DriveRef{ID: drive.ID, Name: drive.Name}, mount, check.Verdict, add, options.confirmed, check})
	}
	fmt.Fprintf(stdout, "Adopt the identity of %s for %s (verdict now: %s; its top-level entries match the drive)\n", mount, drive.Name, check.Verdict)
	for _, id := range add {
		fmt.Fprintf(stdout, "  add  %-14s %s\n", id.Kind, id.Value)
	}
	switch {
	case len(add) == 0:
		fmt.Fprintln(stdout, "Nothing to add: every identity of this mount is already recorded for the drive.")
	case options.confirmed:
		fmt.Fprintf(stdout, "Recorded %d new value(s). Values recorded before are kept and still accepted.\n", len(add))
	default:
		fmt.Fprintln(stdout, "Dry run: nothing recorded. Pass --yes only if this is the same disk (for example in a new enclosure): a dd clone would pass these checks too.")
	}
	return nil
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

// recordMountCapacity stores the size of the scanned volume. ponytail: best
// effort and silent; the size only feeds the fill gauge, and the next scan
// or verify reads it again.
func recordMountCapacity(c *catalog.Catalog, driveID, mount string) {
	if space, err := device.Capacity(mount); err == nil {
		_ = c.RecordCapacity(context.Background(), driveID, space)
	}
}

func recordMountIdentity(c *catalog.Catalog, driveID string, ids []device.Identity, stderr io.Writer) {
	if err := c.RecordIdentities(context.Background(), driveID, ids); err != nil {
		fmt.Fprintf(stderr, "Warning: the scan is complete, but its physical identity was not recorded: %v\n", err)
	}
}
