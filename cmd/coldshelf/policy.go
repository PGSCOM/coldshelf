package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/CAOShurong/coldshelf/internal/catalog"
	"github.com/CAOShurong/coldshelf/internal/server"
)

// openExistingCatalog opens a catalog that must already exist: catalog.Open
// would create an empty one from a mistyped --db.
func openExistingCatalog(path string) (*catalog.Catalog, error) {
	if _, err := os.Stat(path); err != nil {
		return nil, fmt.Errorf("catalog %s: %w", path, err)
	}
	return catalog.Open(path)
}

type policyOptions struct {
	dbPath, drive string
	patch         catalog.PolicyPatch
	confirmed     bool
	json          bool
}

const policyUsage = "usage: coldshelf policy DRIVE [--site onsite|offsite|remote] [--media hdd|ssd|lto|optical|nas|cloud|other] [--verify-every-days N|default] [--purchased YYYY-MM-DD] [--retire --yes | --unretire] [--json]"

func parsePolicyOptions(args []string, stderr io.Writer) (policyOptions, error) {
	defaults, _ := server.DefaultCatalogPath()
	flags := flag.NewFlagSet("policy", flag.ContinueOnError)
	flags.SetOutput(stderr)
	dbPath := flags.String("db", defaults, "catalog database path")
	site := flags.String("site", "", "where the drive is kept: onsite, offsite or remote")
	media := flags.String("media", "", "media type: hdd, ssd, lto, optical, nas, cloud or other")
	every := flags.String("verify-every-days", "", "days between verifications, or default")
	purchased := flags.String("purchased", "", "purchase date, YYYY-MM-DD")
	retire := flags.Bool("retire", false, "stop counting the drive as a copy (dry run unless --yes)")
	unretire := flags.Bool("unretire", false, "count a retired drive as a copy again")
	confirmed := flags.Bool("yes", false, "with --retire, retire the drive")
	jsonOutput := flags.Bool("json", false, "print machine-readable JSON")
	if err := flags.Parse(interspersed(args, "retire", "unretire", "yes", "json")); err != nil {
		return policyOptions{}, err
	}
	if flags.NArg() != 1 || (*retire && *unretire) || (*confirmed && !*retire) {
		return policyOptions{}, errors.New(policyUsage)
	}
	options := policyOptions{dbPath: *dbPath, drive: flags.Arg(0), confirmed: *confirmed, json: *jsonOutput}
	set := map[string]bool{}
	flags.Visit(func(f *flag.Flag) { set[f.Name] = true })
	if set["site"] {
		options.patch.Site = site
	}
	if set["media"] {
		options.patch.MediaType = media
	}
	if set["purchased"] {
		options.patch.PurchasedOn = purchased
	}
	if set["verify-every-days"] {
		days := 0
		if *every != "default" {
			parsed, err := strconv.Atoi(*every)
			if err != nil || parsed < 1 {
				return policyOptions{}, fmt.Errorf("--verify-every-days must be a number of days or default, got %q", *every)
			}
			days = parsed
		}
		options.patch.VerifyEveryDays = &days
	}
	if *retire || *unretire {
		options.patch.Retired = retire
	}
	return options, options.patch.Validate(time.Now())
}

// policyCommand shows or changes a drive's policy. Retiring is the only
// change that makes data look less protected, so it is a dry run unless
// confirmed, and the dry run says what would lose its last counted copy.
func policyCommand(args []string, stdout, stderr io.Writer) error {
	options, err := parsePolicyOptions(args, stderr)
	if err != nil {
		return err
	}
	c, err := openExistingCatalog(options.dbPath)
	if err != nil {
		return err
	}
	defer c.Close()
	ctx := context.Background()
	drive, err := c.ResolveDrive(ctx, options.drive)
	if err != nil {
		return err
	}
	current, err := c.GetDrivePolicy(ctx, drive.ID)
	if err != nil {
		return err
	}
	if retiring := options.patch.Retired != nil && *options.patch.Retired; retiring && !current.Retired() {
		risk, err := driveRisk(ctx, c, drive.ID)
		if err != nil {
			return err
		}
		effect := fmt.Sprintf("%s contents (%s) would drop below %d copies, %s contents (%s) would have no valid copy left, and its %s files (%s) without a full SHA-256 have unknown copies",
			formatThousands(risk.DropsBelowMin.Contents), humanBytes(risk.DropsBelowMin.Bytes), risk.MinCopies,
			formatThousands(risk.LosesLastCopy.Contents), humanBytes(risk.LosesLastCopy.Bytes),
			formatThousands(risk.Unknown.Files), humanBytes(risk.Unknown.Bytes))
		if !options.confirmed {
			if options.json {
				return json.NewEncoder(stdout).Encode(struct {
					DryRun bool       `json:"dry_run"`
					Risk   retireRisk `json:"risk"`
				}{true, risk})
			}
			fmt.Fprintf(stdout, "Dry run: nothing changed. Retiring %s stops counting it as a copy and removes it from 'coldshelf due'.\n", drive.Name)
			fmt.Fprintf(stdout, "If it is retired, %s.\n", effect)
			fmt.Fprintln(stdout, "Run again with --yes to retire it. Retiring never deletes anything.")
			return nil
		}
		if risk.DropsBelowMin.Contents > 0 || risk.LosesLastCopy.Contents > 0 || risk.Unknown.Files > 0 {
			fmt.Fprintf(stderr, "Warning: retiring %s: %s. See 'coldshelf redundancy'.\n", drive.Name, effect)
		}
	}
	if options.patch != (catalog.PolicyPatch{}) {
		if _, err := c.SetDrivePolicy(ctx, drive.ID, options.patch); err != nil {
			return err
		}
	}
	schedule, err := c.DriveSchedule(ctx, drive.ID, time.Now())
	if err != nil {
		return err
	}
	if unretiring := options.patch.Retired != nil && !*options.patch.Retired; unretiring && current.Retired() &&
		schedule.LastVerifiedAt.Before(current.RetiredAt) {
		fmt.Fprintf(stderr, "Warning: %s has not been verified since it was retired on %s, but its catalog counts as copies again. If the disk was reused or wiped, rescan it; otherwise verify it.\n",
			drive.Name, current.RetiredAt.Local().Format(time.DateOnly))
	}
	if options.json {
		return json.NewEncoder(stdout).Encode(schedule)
	}
	printPolicy(stdout, schedule)
	return nil
}

// retireRisk is what retiring a drive would do to the copy counts.
type retireRisk struct {
	MinCopies     int                `json:"min_copies"`
	DropsBelowMin catalog.Totals     `json:"drops_below_min_copies"` // contents and bytes
	LosesLastCopy catalog.Totals     `json:"loses_last_copy"`        // contents and bytes
	Unknown       catalog.FileTotals `json:"unknown"`                // its files without a full SHA-256
}

// driveRisk compares the redundancy summary with and without driveID.
// ponytail: two full summaries (seconds per million files); fine for a
// one-off dry run.
func driveRisk(ctx context.Context, c *catalog.Catalog, driveID string) (retireRisk, error) {
	before, err := c.Redundancy(ctx, catalog.RedundancyOptions{})
	if err != nil {
		return retireRisk{}, err
	}
	after, err := c.Redundancy(ctx, catalog.RedundancyOptions{AssumeRetired: driveID})
	if err != nil {
		return retireRisk{}, err
	}
	// Retiring only removes copies, so every content under before is still
	// under after: the differences are exactly the newly affected contents.
	risk := retireRisk{MinCopies: before.MinCopies,
		DropsBelowMin: catalog.Totals{Contents: after.UnderMin.Contents - before.UnderMin.Contents, Bytes: after.UnderMin.Bytes - before.UnderMin.Bytes},
		LosesLastCopy: catalog.Totals{Contents: after.NoValidCopy.Contents - before.NoValidCopy.Contents, Bytes: after.NoValidCopy.Bytes - before.NoValidCopy.Bytes},
	}
	for _, item := range before.PerDrive {
		if item.Drive.ID == driveID {
			risk.Unknown = item.Unknown
		}
	}
	return risk, nil
}

func printPolicy(w io.Writer, schedule catalog.DriveDue) {
	policy := schedule.Policy
	fmt.Fprintf(w, "Policy of %s (%s)\n", schedule.Drive.Name, schedule.Drive.ID)
	fmt.Fprintf(w, "  Site:          %s\n", policy.Site)
	fmt.Fprintf(w, "  Media:         %s\n", policy.MediaType)
	fmt.Fprintf(w, "  Verify every:  %d days (%s)\n", schedule.CadenceDays, cadenceNote(schedule.CadenceSource))
	purchased := policy.PurchasedOn
	if purchased == "" {
		purchased = "not recorded"
	}
	fmt.Fprintf(w, "  Purchased:     %s\n", purchased)
	if policy.Retired() {
		fmt.Fprintf(w, "  Retired:       %s; no longer counts as a copy and is never due\n", policy.RetiredAt.Local().Format(time.DateOnly))
		return
	}
	fmt.Fprintln(w, "  Retired:       no")
	fmt.Fprintf(w, "  Verification:  %s\n", describeSchedule(schedule))
}

func cadenceNote(source string) string {
	switch source {
	case catalog.CadenceDrive:
		return "set for this drive"
	case catalog.CadenceAged:
		return fmt.Sprintf("bought more than %d years ago", catalog.AgedDriveYears)
	case catalog.CadenceSmart:
		return "the latest SMART report has warnings; see 'coldshelf smart'"
	case catalog.CadenceBadDate:
		return "purchase date unreadable, so treated as an old drive; fix it with --purchased"
	default:
		return "global default"
	}
}

// describeSchedule explains in one line when a drive is due and why.
func describeSchedule(item catalog.DriveDue) string {
	var parts []string
	switch {
	case item.DueAt.IsZero():
		parts = append(parts, "never verified completely")
	case slices.Contains(item.Reasons, catalog.DueClockSkew):
		parts = append(parts, fmt.Sprintf("the last complete verification is dated %s, in the future (clock skew?); verify again to get a trustworthy date",
			item.LastVerifiedAt.Local().Format(time.DateOnly)))
	default:
		parts = append(parts, fmt.Sprintf("last complete %s, due %s", item.LastVerifiedAt.Local().Format(time.DateOnly), item.DueAt.Local().Format(time.DateOnly)))
	}
	for _, reason := range item.Reasons {
		switch reason {
		case catalog.DueOverdue:
			parts = append(parts, "OVERDUE")
		case catalog.DueSoon:
			parts = append(parts, "due soon")
		case catalog.DueUnfinished:
			if item.LatestRun.Status == "running" {
				parts = append(parts, fmt.Sprintf("latest run %d is still marked running (verify --resume once it stops)", item.LatestRun.ID))
			} else {
				parts = append(parts, fmt.Sprintf("latest run %d is %s (resume it with verify --resume)", item.LatestRun.ID, item.LatestRun.Status))
			}
		case catalog.DueFailed:
			parts = append(parts, fmt.Sprintf("latest run %d failed", item.LatestRun.ID))
		case catalog.DueProblems:
			parts = append(parts, fmt.Sprintf("the last complete run found %s problem file(s)", formatThousands(item.LastProblems)))
		}
	}
	return strings.Join(parts, "; ")
}

type dueOptions struct {
	dbPath string
	within int
	json   bool
}

func parseDueOptions(args []string, stderr io.Writer) (dueOptions, error) {
	defaults, _ := server.DefaultCatalogPath()
	flags := flag.NewFlagSet("due", flag.ContinueOnError)
	flags.SetOutput(stderr)
	dbPath := flags.String("db", defaults, "catalog database path")
	within := flags.Int("within", 0, "also list drives that become due within this many days")
	jsonOutput := flags.Bool("json", false, "print machine-readable JSON")
	if err := flags.Parse(interspersed(args, "json")); err != nil {
		return dueOptions{}, err
	}
	if flags.NArg() != 0 || *within < 0 || *within > catalog.MaxVerifyEveryDays {
		return dueOptions{}, errors.New("usage: coldshelf due [--within DAYS] [--json]")
	}
	return dueOptions{dbPath: *dbPath, within: *within, json: *jsonOutput}, nil
}

// dueCommand lists the drives to connect and verify. Exit status 2 when any
// drive is due, so cron can tell "something to do" from success.
func dueCommand(args []string, stdout, stderr io.Writer) error {
	options, err := parseDueOptions(args, stderr)
	if err != nil {
		return err
	}
	c, err := openExistingCatalog(options.dbPath)
	if err != nil {
		return err
	}
	defer c.Close()
	now := time.Now()
	due, err := c.DueDrives(context.Background(), now, options.within)
	if err != nil {
		return err
	}
	if options.json {
		if err := json.NewEncoder(stdout).Encode(struct {
			GeneratedAt time.Time          `json:"generated_at"`
			WithinDays  int                `json:"within_days"`
			Due         []catalog.DriveDue `json:"due"`
		}{now.UTC(), options.within, due}); err != nil {
			return err
		}
	} else if len(due) == 0 {
		fmt.Fprintln(stdout, "No drive is due for verification.")
	} else {
		fmt.Fprintf(stdout, "%d drive(s) due for verification:\n", len(due))
		for _, item := range due {
			fmt.Fprintf(stdout, "  %s (%s): %s\n", item.Drive.Name, item.Drive.ID, describeSchedule(item))
		}
	}
	if len(due) > 0 {
		return problemsFoundError{fmt.Sprintf("%d drive(s) due for verification", len(due))}
	}
	return nil
}

// formatThousands prints 1234567 as 1,234,567.
func formatThousands(value int64) string {
	digits := strconv.FormatInt(value, 10)
	sign := ""
	if value < 0 {
		sign, digits = "-", digits[1:]
	}
	for i := len(digits) - 3; i > 0; i -= 3 {
		digits = digits[:i] + "," + digits[i:]
	}
	return sign + digits
}
