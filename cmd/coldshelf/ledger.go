package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/CAOShurong/coldshelf/internal/catalog"
	"github.com/CAOShurong/coldshelf/internal/server"
)

// ledgerCommand folds complete snapshots into the fixity ledger: one drive,
// or every drive.
func ledgerCommand(args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 || args[0] != "build" {
		return errors.New("usage: coldshelf ledger build [DRIVE] [--json]")
	}
	defaults, _ := server.DefaultCatalogPath()
	flags := flag.NewFlagSet("ledger build", flag.ContinueOnError)
	flags.SetOutput(stderr)
	dbPath := flags.String("db", defaults, "catalog database path")
	jsonOutput := flags.Bool("json", false, "print machine-readable JSON")
	if err := flags.Parse(interspersed(args[1:], "json")); err != nil {
		return err
	}
	if flags.NArg() > 1 {
		return errors.New("usage: coldshelf ledger build [DRIVE] [--json]")
	}
	c, err := catalog.Open(*dbPath)
	if err != nil {
		return err
	}
	defer c.Close()
	ctx := context.Background()
	var driveIDs []string
	if flags.NArg() == 1 {
		drive, err := c.ResolveDrive(ctx, flags.Arg(0))
		if err != nil {
			return err
		}
		driveIDs = append(driveIDs, drive.ID)
	} else {
		drives, err := c.ListDrives(ctx)
		if err != nil {
			return err
		}
		for _, drive := range drives {
			driveIDs = append(driveIDs, drive.ID)
		}
	}
	folds := []catalog.LedgerFold{}
	for _, id := range driveIDs {
		fold, err := c.BuildLedger(ctx, id)
		if err != nil {
			return err
		}
		folds = append(folds, fold)
	}
	if *jsonOutput {
		return json.NewEncoder(stdout).Encode(folds)
	}
	for _, fold := range folds {
		fmt.Fprintf(stdout, "%s: folded %d snapshot(s), through snapshot %d; %d ledger rows\n",
			fold.DriveName, fold.SnapshotsFolded, fold.FoldedThrough, fold.LedgerRows)
		if len(fold.OutOfOrder) > 0 {
			fmt.Fprintf(stdout, "  snapshot(s) %v completed before the newest folded one and are not in the ledger\n", fold.OutOfOrder)
		}
		if fold.BlockedBy != 0 {
			fmt.Fprintf(stdout, "  snapshot %d is still scanning; later snapshots are folded once it completes or fails\n", fold.BlockedBy)
		}
	}
	return nil
}

// historyCommand prints the content history of one path of a drive.
func historyCommand(args []string, stdout, stderr io.Writer) error {
	defaults, _ := server.DefaultCatalogPath()
	flags := flag.NewFlagSet("history", flag.ContinueOnError)
	flags.SetOutput(stderr)
	dbPath := flags.String("db", defaults, "catalog database path")
	jsonOutput := flags.Bool("json", false, "print machine-readable JSON")
	if err := flags.Parse(interspersed(args, "json")); err != nil {
		return err
	}
	if flags.NArg() != 2 {
		return errors.New("usage: coldshelf history DRIVE PATH [--json]")
	}
	path := strings.Trim(flags.Arg(1), "/")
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
	runs, err := c.History(ctx, drive.ID, path)
	if err != nil {
		return err
	}
	if len(runs) == 0 {
		return fmt.Errorf("%s was never a file in a complete snapshot of %s", path, drive.Name)
	}
	if *jsonOutput {
		return json.NewEncoder(stdout).Encode(runs)
	}
	fmt.Fprintf(stdout, "History of %s on %s (oldest first)\n", path, drive.Name)
	for _, run := range runs {
		hash := run.Hash
		if hash == "" {
			hash = "(not hashed)"
		}
		fmt.Fprintf(stdout, "  snapshots %d-%d  %s to %s  %s  %s  %s\n", run.FirstSnapshotID, run.LastSnapshotID,
			run.FirstSeen.Local().Format(time.DateOnly), run.LastSeen.Local().Format(time.DateOnly),
			humanBytes(run.Size), run.ModifiedAt.Local().Format(time.DateTime), hash)
	}
	return nil
}

type pruneCLIOptions struct {
	dbPath, drive string
	options       catalog.PruneOptions
	yes, json     bool
}

func parsePruneOptions(args []string, stderr io.Writer) (pruneCLIOptions, error) {
	defaults, _ := server.DefaultCatalogPath()
	flags := flag.NewFlagSet("prune", flag.ContinueOnError)
	flags.SetOutput(stderr)
	dbPath := flags.String("db", defaults, "catalog database path")
	keepLast := flags.Int("keep-last", 0, "keep the N most recent complete snapshots (required, at least 1)")
	keepWithin := flags.Int("keep-within", 0, "also keep complete snapshots from the last DAYS days")
	yes := flags.Bool("yes", false, "delete; without it prune only lists what it would delete")
	noBackup := flags.Bool("no-backup", false, "do not write a verified catalog backup before deleting")
	jsonOutput := flags.Bool("json", false, "print machine-readable JSON")
	if err := flags.Parse(interspersed(args, "yes", "no-backup", "json")); err != nil {
		return pruneCLIOptions{}, err
	}
	usage := "usage: coldshelf prune DRIVE --keep-last N [--keep-within DAYS] [--yes [--no-backup]] [--json]"
	if flags.NArg() != 1 || *keepLast < 1 || *keepWithin < 0 {
		return pruneCLIOptions{}, errors.New(usage)
	}
	return pruneCLIOptions{dbPath: *dbPath, drive: flags.Arg(0), yes: *yes, json: *jsonOutput,
		options: catalog.PruneOptions{KeepLast: *keepLast, KeepWithin: time.Duration(*keepWithin) * 24 * time.Hour,
			Now: time.Now(), NoBackup: *noBackup}}, nil
}

// pruneCommand lists (dry run) or deletes a drive's old snapshots after
// folding them into the fixity ledger.
func pruneCommand(args []string, stdout, stderr io.Writer) error {
	options, err := parsePruneOptions(args, stderr)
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
	if !options.yes {
		plan, err := c.PlanPrune(ctx, drive.ID, options.options)
		if err != nil {
			return err
		}
		if options.json {
			return json.NewEncoder(stdout).Encode(plan)
		}
		printPrunePlan(stdout, plan)
		fmt.Fprintln(stdout, "Dry run: nothing was changed. Run again with --yes to fold the ledger, back up the catalog and delete.")
		return nil
	}
	result, err := c.Prune(ctx, drive.ID, options.options)
	if err != nil {
		return err
	}
	if options.json {
		return json.NewEncoder(stdout).Encode(result)
	}
	fmt.Fprintf(stdout, "Ledger: folded %d snapshot(s) of %s.\n", result.Fold.SnapshotsFolded, result.DriveName)
	printPrunePlan(stdout, result.PrunePlan)
	if result.Backup != nil {
		fmt.Fprintf(stdout, "Verified backup written to %s (%s)\n", result.Backup.Path, humanBytes(result.Backup.SizeBytes))
	}
	for _, skipped := range result.Skipped {
		fmt.Fprintf(stdout, "Skipped snapshot %d: %s\n", skipped.ID, skipped.Reason)
	}
	fmt.Fprintf(stdout, "Deleted %d snapshot(s): %d entries (and their search rows), %d scan errors.\n",
		result.DeletedSnapshots, result.DeletedEntries, result.DeletedScanErrors)
	if result.DeletedSnapshots > 0 {
		fmt.Fprintln(stdout, "The catalog file keeps its size until you compact it with VACUUM (see docs/LEDGER.md); prune never does that itself.")
	}
	return nil
}

func printPrunePlan(w io.Writer, plan catalog.PrunePlan) {
	fmt.Fprintf(w, "Prune %s: delete %d snapshot(s) (%d entries), keep %d\n", plan.DriveName, len(plan.Delete), plan.Entries, len(plan.Keep))
	for _, item := range plan.Delete {
		fmt.Fprintf(w, "  delete  %-6d %s  %8d entries  %s\n", item.ID, item.CompletedAt.Local().Format(time.DateTime), item.Entries, item.Reason)
	}
	for _, item := range plan.Keep {
		fmt.Fprintf(w, "  keep    %-6d %s  %8d entries  %s\n", item.ID, item.CompletedAt.Local().Format(time.DateTime), item.Entries, item.Reason)
	}
}
