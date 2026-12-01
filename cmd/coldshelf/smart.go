package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/CAOShurong/coldshelf/internal/catalog"
	"github.com/CAOShurong/coldshelf/internal/server"
	"github.com/CAOShurong/coldshelf/internal/smart"
)

const smartDisclaimer = "SMART is an indicator, not a guarantee: disks also fail without SMART warnings."

// maxSmartJSON bounds the smartctl output read with --from-json; real
// outputs are tens of kilobytes.
const maxSmartJSON = 16 << 20

type smartOptions struct {
	dbPath, drive, device, deviceType, fromJSON string
	history, json, forceIdentity                bool
	limit                                       int
}

func parseSmartOptions(args []string, stderr io.Writer) (smartOptions, error) {
	defaults, _ := server.DefaultCatalogPath()
	flags := flag.NewFlagSet("smart", flag.ContinueOnError)
	flags.SetOutput(stderr)
	dbPath := flags.String("db", defaults, "catalog database path")
	device := flags.String("device", "", "block device of the drive, such as /dev/sdb")
	deviceType := flags.String("type", "auto", "smartctl device type: auto, or sat for most USB enclosures")
	fromJSON := flags.String("from-json", "", "store the output of 'smartctl --json -a DEVICE' from FILE, or - for stdin, instead of running smartctl")
	history := flags.Bool("history", false, "list the drive's stored SMART reports instead of reading the device")
	limit := flags.Int("limit", 20, "reports to list with --history")
	forceIdentity := flags.Bool("force-identity", false, "store the report even if the disk's serial or WWN belongs to another drive")
	jsonOutput := flags.Bool("json", false, "print machine-readable JSON")
	if err := flags.Parse(interspersed(args, "history", "json", "force-identity")); err != nil {
		return smartOptions{}, err
	}
	const usage = "usage: coldshelf smart DRIVE (--device /dev/sdX [--type sat|auto] | --from-json FILE|-) [--force-identity] [--json] | coldshelf smart DRIVE --history [--limit N] [--json]"
	sources := 0
	for _, set := range []bool{*history, strings.TrimSpace(*device) != "", *fromJSON != ""} {
		if set {
			sources++
		}
	}
	if flags.NArg() != 1 || sources != 1 {
		return smartOptions{}, errors.New(usage)
	}
	if err := smart.CheckType(*deviceType); err != nil {
		return smartOptions{}, err
	}
	return smartOptions{dbPath: *dbPath, drive: flags.Arg(0), device: *device, deviceType: *deviceType, fromJSON: *fromJSON,
		history: *history, json: *jsonOutput, forceIdentity: *forceIdentity, limit: *limit}, nil
}

// smartCommand reads a drive's SMART data with smartctl (or from its saved
// JSON output) and stores it, or lists the stored reports with --history.
// Exit status 2 means the read worked but found warnings, the connection
// gives no SMART data, or the disk's identity does not match the drive.
func smartCommand(args []string, stdout, stderr io.Writer) error {
	options, err := parseSmartOptions(args, stderr)
	if err != nil {
		return err
	}
	c, err := catalog.Open(options.dbPath)
	if err != nil {
		return err
	}
	defer c.Close()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	drive, err := c.ResolveDrive(ctx, options.drive)
	if err != nil {
		return err
	}
	if options.history {
		return printSmartHistory(ctx, c, drive, options, stdout)
	}
	raw, err := readSmartOutput(ctx, options)
	if err != nil {
		return err
	}
	parsed, err := smart.Parse(raw)
	if err != nil {
		return err
	}
	identity, err := c.CheckSmartIdentity(ctx, drive.ID, parsed)
	if err != nil {
		return err
	}
	if err := identity.Err(drive.Name, parsed.Device); err != nil && !options.forceIdentity {
		return err
	}
	lastData, err := c.LatestSmartData(ctx, drive.ID)
	if err != nil {
		return err
	}
	report, err := c.AddSmartReport(ctx, drive.ID, parsed, raw)
	if err != nil {
		return err
	}
	if options.json {
		if err := json.NewEncoder(stdout).Encode(struct {
			catalog.SmartReport
			Identity catalog.SmartIdentityCheck `json:"identity"`
		}{report, identity}); err != nil {
			return err
		}
	} else {
		printSmartReport(stdout, drive, report, identity, lastData)
	}
	var problems []string
	if identity.Verdict == catalog.SmartIdentityMismatch {
		problems = append(problems, "the disk may not be this drive: "+identity.Reason)
	}
	switch {
	case !report.Available:
		problems = append(problems, "no SMART data through this connection (stored as not available); try --type sat, or connect the disk by SATA")
	case len(report.Warnings) > 0:
		problems = append(problems, fmt.Sprintf("SMART reports %d warning(s)", len(report.Warnings)))
	}
	if len(problems) > 0 {
		return problemsFoundError{strings.Join(problems, "; ")}
	}
	return nil
}

// readSmartOutput runs smartctl, or reads its saved JSON output so that only
// smartctl needs root: sudo smartctl --json -a /dev/sdb | coldshelf smart DRIVE --from-json -
func readSmartOutput(ctx context.Context, options smartOptions) ([]byte, error) {
	if options.fromJSON == "" {
		raw, err := smart.Read(ctx, options.device, options.deviceType)
		if err != nil && !errors.Is(err, smart.ErrNotInstalled) && (options.deviceType == "" || options.deviceType == "auto") {
			err = fmt.Errorf("%w; for a USB enclosure, try --type sat", err)
		}
		return raw, err
	}
	input := io.Reader(os.Stdin)
	if options.fromJSON != "-" {
		file, err := os.Open(options.fromJSON)
		if err != nil {
			return nil, err
		}
		defer file.Close()
		input = file
	}
	raw, err := io.ReadAll(io.LimitReader(input, maxSmartJSON+1))
	if err != nil {
		return nil, fmt.Errorf("read smartctl output: %w", err)
	}
	if len(raw) > maxSmartJSON {
		return nil, fmt.Errorf("smartctl output is larger than %d bytes", maxSmartJSON)
	}
	return raw, nil
}

func printSmartHistory(ctx context.Context, c *catalog.Catalog, drive catalog.Drive, options smartOptions, stdout io.Writer) error {
	reports, err := c.SmartReports(ctx, drive.ID, options.limit)
	if err != nil {
		return err
	}
	if options.json {
		return json.NewEncoder(stdout).Encode(reports)
	}
	fmt.Fprintf(stdout, "SMART history of %s (%d shown)\n", drive.Name, len(reports))
	for _, report := range reports {
		fmt.Fprintf(stdout, "  %s  #%-4d %s\n", report.CapturedAt.Local().Format("2006-01-02 15:04"), report.ID, smartLine(report))
	}
	fmt.Fprintln(stdout, smartDisclaimer)
	return nil
}

func smartValue(value *int64, unit string) string {
	if value == nil {
		return "n/a"
	}
	return strconv.FormatInt(*value, 10) + unit
}

// smartLine is the one-line verdict used by --history.
func smartLine(report catalog.SmartReport) string {
	switch {
	case !report.Available:
		return "not available through this connection"
	case len(report.Warnings) > 0:
		return "WARNING: " + strings.Join(report.Warnings, "; ")
	}
	return fmt.Sprintf("no warnings · %s on · %s", smartValue(report.PowerOnHours, " h"), smartValue(report.TemperatureC, " °C"))
}

func printSmartReport(w io.Writer, drive catalog.Drive, report catalog.SmartReport, identity catalog.SmartIdentityCheck, lastData *catalog.SmartReport) {
	fmt.Fprintf(w, "SMART of %s (report %d)\n", drive.Name, report.ID)
	disk := []string{report.Device}
	if report.Model != "" {
		disk = append(disk, report.Model)
	}
	if report.Serial != "" {
		disk = append(disk, "serial "+report.Serial)
	}
	fmt.Fprintf(w, "  Device:       %s\n", strings.Join(disk, " · "))
	switch identity.Verdict {
	case catalog.SmartIdentityMatch:
		fmt.Fprintln(w, "  Identity:     matches the disk identity recorded for this drive")
	case catalog.SmartIdentityMismatch:
		fmt.Fprintf(w, "  WARNING:      this may not be the drive: %s\n", identity.Reason)
	case catalog.SmartIdentityOtherDrive:
		fmt.Fprintln(w, "  WARNING:      stored with --force-identity although the disk is recorded for another drive")
	default:
		fmt.Fprintln(w, "  Identity:     nothing recorded to compare with; check that this is the drive")
	}
	overall := "not reported"
	if report.Passed != nil && *report.Passed {
		overall = "PASSED"
	} else if report.Passed != nil {
		overall = "FAILED"
	}
	fmt.Fprintf(w, "  Overall:      %s\n  Power on:     %s\n  Temperature:  %s\n", overall, smartValue(report.PowerOnHours, " h"), smartValue(report.TemperatureC, " °C"))
	if report.Protocol == "ATA" {
		fmt.Fprintf(w, "  Reallocated:  %s · pending %s · offline uncorrectable %s · UDMA CRC %s\n",
			smartValue(report.Reallocated, ""), smartValue(report.Pending, ""), smartValue(report.OfflineUncorrectable, ""), smartValue(report.UDMACRCErrors, ""))
	}
	switch {
	case !report.Available:
		fmt.Fprintln(w, "  Health:       NOT AVAILABLE: this connection gives no SMART data")
		if lastData != nil {
			fmt.Fprintf(w, "  Last data:    report %d of %s: %s\n", lastData.ID, lastData.CapturedAt.Local().Format(time.DateOnly), smartLine(*lastData))
		}
	case len(report.Warnings) == 0:
		fmt.Fprintln(w, "  Warnings:     none")
	}
	for _, warning := range report.Warnings {
		fmt.Fprintf(w, "  WARNING:      %s\n", warning)
	}
	fmt.Fprintln(w, smartDisclaimer)
}

func parseEventsOptions(args []string, stderr io.Writer) (dbPath, drive string, limit int, jsonOutput bool, err error) {
	defaults, _ := server.DefaultCatalogPath()
	flags := flag.NewFlagSet("events", flag.ContinueOnError)
	flags.SetOutput(stderr)
	db := flags.String("db", defaults, "catalog database path")
	limitFlag := flags.Int("limit", 50, "number of events to list, newest first")
	jsonFlag := flags.Bool("json", false, "print machine-readable JSON")
	if err := flags.Parse(interspersed(args, "json")); err != nil {
		return "", "", 0, false, err
	}
	if flags.NArg() != 1 {
		return "", "", 0, false, errors.New("usage: coldshelf events DRIVE [--limit N] [--json]")
	}
	return *db, flags.Arg(0), *limitFlag, *jsonFlag, nil
}

// eventsCommand lists a drive's history: scans, verifications, SMART reads.
func eventsCommand(args []string, stdout, stderr io.Writer) error {
	dbPath, driveRef, limit, jsonOutput, err := parseEventsOptions(args, stderr)
	if err != nil {
		return err
	}
	c, err := catalog.Open(dbPath)
	if err != nil {
		return err
	}
	defer c.Close()
	ctx := context.Background()
	drive, err := c.ResolveDrive(ctx, driveRef)
	if err != nil {
		return err
	}
	events, err := c.DriveEvents(ctx, drive.ID, limit)
	if err != nil {
		return err
	}
	if jsonOutput {
		return json.NewEncoder(stdout).Encode(events)
	}
	fmt.Fprintf(stdout, "Events of %s (%d shown, newest first)\n", drive.Name, len(events))
	for _, event := range events {
		fmt.Fprintf(stdout, "  %s  %-9s %s\n", event.At.Local().Format(time.DateTime), event.Kind, event.Summary)
	}
	return nil
}
