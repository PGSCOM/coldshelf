package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/CAOShurong/coldshelf/internal/catalog"
	"github.com/CAOShurong/coldshelf/internal/server"
)

const migrateUsage = "usage: coldshelf migrate copy OLD --path OLD_MOUNT --dest NEW_MOUNT[/DIR] [--resume] [--allow-unhashed] [--max-rate RATE] [--force-identity] [--json]\n" +
	"       coldshelf migrate check OLD NEW [--any-path] [--limit N] [--json]\n" +
	"       coldshelf migrate retire OLD --replaced-by NEW [--any-path] [--yes] [--json]"

// migrateCommand moves an old drive's contents to a new drive: copy (a
// verified restore of the whole drive), check (every old file is on the new
// drive with the same SHA-256) and retire (mark the old drive retired once
// the check passes). Nothing is ever deleted or overwritten.
func migrateCommand(args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		return errors.New(migrateUsage)
	}
	switch args[0] {
	case "copy":
		// Always the whole drive: no selection flags.
		rest := args[1:]
		if slices.ContainsFunc(rest, func(arg string) bool {
			name, _, _ := strings.Cut(strings.TrimLeft(arg, "-"), "=")
			return strings.HasPrefix(arg, "-") && (name == "prefix" || name == "files-from" || name == "project" || name == "drive")
		}) {
			return errors.New(migrateUsage + "\nmigrate copy always copies the whole drive")
		}
		return restoreCommand(rest, stdout, stderr)
	case "check":
		return migrateCheckCommand(args[1:], stdout, stderr)
	case "retire":
		return migrateRetireCommand(args[1:], stdout, stderr)
	default:
		return errors.New(migrateUsage)
	}
}

type migrateOptions struct {
	dbPath, old, new string
	anyPath, yes     bool
	limit            int
	json             bool
}

func parseMigrateOptions(name string, args []string, stderr io.Writer) (migrateOptions, error) {
	defaults, _ := server.DefaultCatalogPath()
	flags := flag.NewFlagSet("migrate "+name, flag.ContinueOnError)
	flags.SetOutput(stderr)
	dbPath := flags.String("db", defaults, "catalog database path")
	anyPath := flags.Bool("any-path", false, "an old file also counts as copied when its SHA-256 is anywhere on the new drive")
	limit := flags.Int("limit", 20, "list at most this many problem files")
	jsonOutput := flags.Bool("json", false, "print machine-readable JSON")
	var replacedBy *string
	var yes *bool
	if name == "retire" {
		replacedBy = flags.String("replaced-by", "", "the drive that now holds the old drive's contents")
		yes = flags.Bool("yes", false, "retire the old drive (without it, a dry run)")
	}
	if err := flags.Parse(interspersed(args, "any-path", "json", "yes")); err != nil {
		return migrateOptions{}, err
	}
	options := migrateOptions{dbPath: *dbPath, anyPath: *anyPath, limit: *limit, json: *jsonOutput}
	if name == "retire" {
		if flags.NArg() != 1 || *replacedBy == "" {
			return migrateOptions{}, errors.New(migrateUsage)
		}
		options.old, options.new, options.yes = flags.Arg(0), *replacedBy, *yes
	} else {
		if flags.NArg() != 2 {
			return migrateOptions{}, errors.New(migrateUsage)
		}
		options.old, options.new = flags.Arg(0), flags.Arg(1)
	}
	if options.limit < 0 || options.limit > 10000 {
		return migrateOptions{}, errors.New("--limit must be between 0 and 10000")
	}
	return options, nil
}

type migrateCheckResult struct {
	catalog.MigrationReport
	Passed     bool       `json:"passed"`
	RetireRisk retireRisk `json:"retire_risk"`
}

// runMigrationCheck resolves both drives and compares them, with what
// retiring the old drive would do to the copy counts.
func runMigrationCheck(ctx context.Context, c *catalog.Catalog, options migrateOptions) (migrateCheckResult, error) {
	old, err := c.ResolveDrive(ctx, options.old)
	if err != nil {
		return migrateCheckResult{}, fmt.Errorf("old drive %q: %w", options.old, err)
	}
	newDrive, err := c.ResolveDrive(ctx, options.new)
	if err != nil {
		return migrateCheckResult{}, fmt.Errorf("new drive %q: %w", options.new, err)
	}
	policy, err := c.GetDrivePolicy(ctx, newDrive.ID)
	if err != nil {
		return migrateCheckResult{}, err
	}
	if policy.Retired() {
		return migrateCheckResult{}, fmt.Errorf("the new drive %s is retired; it cannot replace another drive", newDrive.Name)
	}
	report, err := c.MigrationCheck(ctx, old.ID, newDrive.ID, options.anyPath, options.limit)
	if err != nil {
		return migrateCheckResult{}, err
	}
	risk, err := driveRisk(ctx, c, old.ID)
	if err != nil {
		return migrateCheckResult{}, err
	}
	return migrateCheckResult{report, report.Passed(), risk}, nil
}

func (r migrateCheckResult) problem() error {
	if r.Passed {
		return nil
	}
	if r.ReadErrorsOld > 0 {
		return problemsFoundError{fmt.Sprintf("%s's latest scan has %s read error(s): files it could not read were never cataloged, so nothing proves they are on %s; fix the cause and rescan %s",
			r.Old.Name, formatThousands(r.ReadErrorsOld), r.New.Name, r.Old.Name)}
	}
	if r.Files == 0 {
		return problemsFoundError{fmt.Sprintf("%s has no files in its latest scan: nothing to verify", r.Old.Name)}
	}
	return problemsFoundError{fmt.Sprintf("%s of %s file(s) of %s are not verified on %s",
		formatThousands(r.Files-r.Verified), formatThousands(r.Files), r.Old.Name, r.New.Name)}
}

func printMigrationCheck(w io.Writer, r migrateCheckResult) {
	match := "same path"
	if r.AnyPath {
		match = "same path, or same SHA-256 anywhere"
	}
	fmt.Fprintf(w, "Migration check: %s (snapshot %d, scanned %s) -> %s (snapshot %d), %s\n", r.Old.Name, r.OldSnapshot,
		r.OldScannedAt.Local().Format("2006-01-02 15:04"), r.New.Name, r.NewSnapshot, match)
	fmt.Fprintf(w, "  Files:         %s (%s)\n", formatThousands(r.Files), humanBytes(r.Bytes))
	fmt.Fprintf(w, "  Verified:      %s (same SHA-256 on %s)\n", formatThousands(r.Verified), r.New.Name)
	fmt.Fprintf(w, "  Missing:       %s (not on %s)\n", formatThousands(r.Missing), r.New.Name)
	fmt.Fprintf(w, "  Different:     %s (another SHA-256 on %s)\n", formatThousands(r.Different), r.New.Name)
	fmt.Fprintf(w, "  Unhashed old:  %s (no SHA-256 on %s: cannot verify; rescan it with --hash full)\n", formatThousands(r.UnhashedOld), r.Old.Name)
	if r.ReadErrorsOld > 0 {
		fmt.Fprintf(w, "  Read errors:   %s on %s's scan (unreadable_old: their files are in no snapshot; fix the cause and rescan %s)\n",
			formatThousands(r.ReadErrorsOld), r.Old.Name, r.Old.Name)
	}
	fmt.Fprintf(w, "  Unhashed new:  %s (no SHA-256 on %s: rescan it with --hash full)\n", formatThousands(r.UnhashedNew), r.New.Name)
	for _, item := range r.Problems {
		fmt.Fprintf(w, "  %-13s  %q\n", item.Outcome, item.Path)
	}
	if r.MoreProblems > 0 {
		fmt.Fprintf(w, "  %s more (--limit N, or --json)\n", formatThousands(r.MoreProblems))
	}
	risk := r.RetireRisk
	fmt.Fprintf(w, "If %s were retired: %s contents (%s) would drop below %d copies, %s contents (%s) would have no valid copy left.\n",
		r.Old.Name, formatThousands(risk.DropsBelowMin.Contents), humanBytes(risk.DropsBelowMin.Bytes), risk.MinCopies,
		formatThousands(risk.LosesLastCopy.Contents), humanBytes(risk.LosesLastCopy.Bytes))
	if r.Passed {
		fmt.Fprintf(w, "Every file of %s is on %s with the same SHA-256.\n", r.Old.Name, r.New.Name)
	}
}

// migrateCheckCommand exits 0 only when every old file is verified on the
// new drive, 2 when some are not, 1 on error.
func migrateCheckCommand(args []string, stdout, stderr io.Writer) error {
	options, err := parseMigrateOptions("check", args, stderr)
	if err != nil {
		return err
	}
	c, err := openExistingCatalog(options.dbPath)
	if err != nil {
		return err
	}
	defer c.Close()
	result, err := runMigrationCheck(context.Background(), c, options)
	if err != nil {
		return err
	}
	if options.json {
		if err := json.NewEncoder(stdout).Encode(result); err != nil {
			return err
		}
	} else {
		printMigrationCheck(stdout, result)
	}
	return result.problem()
}

// migrateRetireCommand is a dry run unless --yes. With --yes it runs the
// check again and retires the old drive only when it passes. Retiring never
// deletes anything; 'coldshelf policy OLD --unretire' undoes it.
func migrateRetireCommand(args []string, stdout, stderr io.Writer) error {
	options, err := parseMigrateOptions("retire", args, stderr)
	if err != nil {
		return err
	}
	c, err := openExistingCatalog(options.dbPath)
	if err != nil {
		return err
	}
	defer c.Close()
	ctx := context.Background()
	result, err := runMigrationCheck(ctx, c, options)
	if err != nil {
		return err
	}
	policy, err := c.GetDrivePolicy(ctx, result.Old.ID)
	if err != nil {
		return err
	}
	if policy.Retired() {
		return fmt.Errorf("%s is already retired (since %s); 'coldshelf policy %s --unretire' undoes it", result.Old.Name,
			policy.RetiredAt.Local().Format("2006-01-02"), result.Old.Name)
	}
	if !options.yes || !result.Passed {
		if options.json {
			if err := json.NewEncoder(stdout).Encode(struct {
				DryRun bool `json:"dry_run"`
				migrateCheckResult
			}{true, result}); err != nil {
				return err
			}
		} else {
			printMigrationCheck(stdout, result)
			if !result.Passed {
				fmt.Fprintf(stdout, "Refused: %s stays as it is until the check passes.\n", result.Old.Name)
			} else {
				fmt.Fprintf(stdout, "Dry run: nothing changed. With --yes, %s is marked retired (replaced by %s): it stops counting as a copy and leaves 'coldshelf due'.\n",
					result.Old.Name, result.New.Name)
				fmt.Fprintf(stdout, "Retiring never deletes anything; 'coldshelf policy %s --unretire' undoes it.\n", result.Old.Name)
			}
		}
		return result.problem()
	}
	replacedBy := catalog.Replacement{Drive: result.New, OldSnapshot: result.OldSnapshot, NewSnapshot: result.NewSnapshot}
	retired := true
	if _, err := c.SetDrivePolicy(ctx, result.Old.ID, catalog.PolicyPatch{Retired: &retired, ReplacedBy: &replacedBy}); err != nil {
		return err
	}
	if options.json {
		return json.NewEncoder(stdout).Encode(struct {
			DryRun  bool `json:"dry_run"`
			Retired bool `json:"retired"`
			migrateCheckResult
		}{false, true, result})
	}
	printMigrationCheck(stdout, result)
	fmt.Fprintf(stdout, "Retired %s, replaced by %s. Nothing was deleted; 'coldshelf policy %s --unretire' undoes it.\n",
		result.Old.Name, result.New.Name, result.Old.Name)
	return nil
}
