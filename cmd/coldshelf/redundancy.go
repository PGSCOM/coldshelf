package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"

	"github.com/CAOShurong/coldshelf/internal/catalog"
	"github.com/CAOShurong/coldshelf/internal/server"
)

type redundancyOptions struct {
	dbPath        string
	minCopies     int
	limit         int
	allowUnhashed bool
	json          bool
}

func parseRedundancyOptions(args []string, stderr io.Writer) (redundancyOptions, error) {
	defaults, _ := server.DefaultCatalogPath()
	flags := flag.NewFlagSet("redundancy", flag.ContinueOnError)
	flags.SetOutput(stderr)
	dbPath := flags.String("db", defaults, "catalog database path")
	minCopies := flags.Int("min-copies", 2, "copies on distinct drives each content needs")
	limit := flags.Int("limit", catalog.DefaultRedundancyLimit, "largest under-copied contents to list (0 to 1000)")
	allowUnhashed := flags.Bool("allow-unhashed", false, "exit 0 even if some files have no full SHA-256")
	jsonOutput := flags.Bool("json", false, "print machine-readable JSON")
	if err := flags.Parse(interspersed(args, "allow-unhashed", "json")); err != nil {
		return redundancyOptions{}, err
	}
	if flags.NArg() != 0 || *minCopies < 1 || *minCopies > 100 || *limit < 0 || *limit > catalog.MaxRedundancyLimit {
		return redundancyOptions{}, errors.New("usage: coldshelf redundancy [--min-copies N] [--limit N] [--allow-unhashed] [--json]")
	}
	return redundancyOptions{dbPath: *dbPath, minCopies: *minCopies, limit: *limit, allowUnhashed: *allowUnhashed, json: *jsonOutput}, nil
}

// redundancyCommand reports contents with too few copies. Exit status 2 when
// any content is under --min-copies, when some files cannot be counted
// (no SHA-256, unless --allow-unhashed), or when nothing could be compared.
func redundancyCommand(args []string, stdout, stderr io.Writer) error {
	options, err := parseRedundancyOptions(args, stderr)
	if err != nil {
		return err
	}
	c, err := openExistingCatalog(options.dbPath)
	if err != nil {
		return err
	}
	defer c.Close()
	report, err := c.Redundancy(context.Background(), catalog.RedundancyOptions{MinCopies: options.minCopies, Limit: options.limit})
	if err != nil {
		return err
	}
	if options.json {
		if err := json.NewEncoder(stdout).Encode(report); err != nil {
			return err
		}
	} else {
		printRedundancy(stdout, report)
	}
	var problems []string
	if report.Hashed.Contents == 0 {
		problems = append(problems, "no file has a full SHA-256, so no copy could be counted (scan with --hash full)")
	}
	if report.UnderMin.Contents > 0 {
		problems = append(problems, fmt.Sprintf("%s contents have fewer than %d copies", formatThousands(report.UnderMin.Contents), report.MinCopies))
	}
	if report.Unknown.Files > 0 && !options.allowUnhashed {
		problems = append(problems, fmt.Sprintf("%s files have no full SHA-256 (redundancy unknown)", formatThousands(report.Unknown.Files)))
	}
	if len(problems) > 0 {
		return problemsFoundError{strings.Join(problems, "; ")}
	}
	return nil
}

func printRedundancy(w io.Writer, report catalog.RedundancyReport) {
	totals := func(t catalog.Totals) string {
		return fmt.Sprintf("%s contents, %s files, %s", formatThousands(t.Contents), formatThousands(t.Files), humanBytes(t.Bytes))
	}
	media := strings.Join(report.MediaTypes, ", ")
	if media == "" {
		media = "none"
	}
	fmt.Fprintf(w, "Copies on distinct physical disks (need %d). Retired drives and copies verification found damaged do not count.\n", report.MinCopies)
	fmt.Fprintf(w, "Drives:            %d active (%d verified within their cadence), media %s, %d off-site\n",
		report.Drives, report.VerifiedDrives, media, report.OffsiteDrives)
	for _, group := range report.SharedDisks {
		var names, ids []string
		for _, drive := range group.Drives {
			names = append(names, drive.Name)
		}
		for _, id := range group.Identities {
			ids = append(ids, id.Kind+" "+id.Value)
		}
		fmt.Fprintf(w, "Same disk:         %s count as one copy (shared %s)\n", strings.Join(names, ", "), strings.Join(ids, ", "))
	}
	fmt.Fprintf(w, "Hashed contents:   %s\n", totals(report.Hashed))
	fmt.Fprintf(w, "Below %d copies:    %s\n", report.MinCopies, totals(report.UnderMin))
	fmt.Fprintf(w, "  verified copies: %s below %d copies on drives verified within their cadence\n", totals(report.UnderMinVerified), report.MinCopies)
	fmt.Fprintf(w, "  one copy:        %s\n", totals(report.SingleCopy))
	fmt.Fprintf(w, "  no valid copy:   %s (only on retired drives, or every copy damaged)\n", totals(report.NoValidCopy))
	rule := report.ThreeTwoOne
	fmt.Fprintf(w, "3-2-1 met:         %s of %s contents (3+ drives: %s, 2+ media: %s, off-site: %s)\n",
		formatThousands(rule.Met.Contents), formatThousands(report.Hashed.Contents),
		formatThousands(rule.ThreeDrives), formatThousands(rule.TwoMedia), formatThousands(rule.Offsite))
	fmt.Fprintf(w, "Unknown:           %s files, %s without a full SHA-256; their copies cannot be counted\n",
		formatThousands(report.Unknown.Files), humanBytes(report.Unknown.Bytes))
	if len(report.PerDrive) > 0 {
		fmt.Fprintln(w, "\nOnly on one drive (lost if that drive fails):")
		for _, item := range report.PerDrive {
			fmt.Fprintf(w, "  %-20s %s; %s unhashed files (%s)\n", item.Drive.Name, totals(item.OnlyHere),
				formatThousands(item.Unknown.Files), humanBytes(item.Unknown.Bytes))
		}
	}
	if len(report.Under) > 0 {
		fmt.Fprintf(w, "\nLargest contents below %d copies:\n", report.MinCopies)
		for _, item := range report.Under {
			path := ""
			if len(item.Locations) > 0 {
				path = item.Locations[0].Path
			}
			fmt.Fprintf(w, "  %10s  %d copies (%d verified)  %s  %s\n", humanBytes(item.Size), item.Copies, item.VerifiedCopies, item.DriveNames(), path)
		}
		if int64(len(report.Under)) < report.UnderMin.Contents {
			fmt.Fprintf(w, "  ... %s more (--limit, or --json)\n", formatThousands(report.UnderMin.Contents-int64(len(report.Under))))
		}
	}
}
