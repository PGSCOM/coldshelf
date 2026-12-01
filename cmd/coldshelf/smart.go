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

type smartOptions struct {
	dbPath, drive, device, deviceType string
	history, json                     bool
	limit                             int
}

func parseSmartOptions(args []string, stderr io.Writer) (smartOptions, error) {
	defaults, _ := server.DefaultCatalogPath()
	flags := flag.NewFlagSet("smart", flag.ContinueOnError)
	flags.SetOutput(stderr)
	dbPath := flags.String("db", defaults, "catalog database path")
	device := flags.String("device", "", "block device of the drive, such as /dev/sdb")
	deviceType := flags.String("type", "auto", "smartctl device type: auto, or sat for most USB enclosures")
	history := flags.Bool("history", false, "list the drive's stored SMART reports instead of reading the device")
	limit := flags.Int("limit", 20, "reports to list with --history")
	jsonOutput := flags.Bool("json", false, "print machine-readable JSON")
	if err := flags.Parse(interspersed(args, "history", "json")); err != nil {
		return smartOptions{}, err
	}
	const usage = "usage: coldshelf smart DRIVE --device /dev/sdX [--type sat|auto] [--json] | coldshelf smart DRIVE --history [--limit N] [--json]"
	if flags.NArg() != 1 || (*history == (strings.TrimSpace(*device) != "")) {
		return smartOptions{}, errors.New(usage)
	}
	return smartOptions{dbPath: *dbPath, drive: flags.Arg(0), device: *device, deviceType: *deviceType,
		history: *history, json: *jsonOutput, limit: *limit}, nil
}

// smartCommand reads a drive's SMART data with smartctl and stores it, or
// lists the stored reports with --history. Exit status 2 means the read
// worked but found warnings, or the connection gives no SMART data.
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
	raw, err := smart.Read(ctx, options.device, options.deviceType)
	if err != nil {
		if !errors.Is(err, smart.ErrNotInstalled) && (options.deviceType == "" || options.deviceType == "auto") {
			err = fmt.Errorf("%w; for a USB enclosure, try --type sat", err)
		}
		return err
	}
	parsed, err := smart.Parse(raw)
	if err != nil {
		return err
	}
	report, err := c.AddSmartReport(ctx, drive.ID, parsed, raw)
	if err != nil {
		return err
	}
	if options.json {
		if err := json.NewEncoder(stdout).Encode(report); err != nil {
			return err
		}
	} else {
		printSmartReport(stdout, drive, report)
	}
	switch {
	case !report.Available:
		return problemsFoundError{"no SMART data through this connection (stored as unavailable); try --type sat, or connect the disk by SATA"}
	case len(report.Warnings) > 0:
		return problemsFoundError{fmt.Sprintf("SMART reports %d warning(s)", len(report.Warnings))}
	}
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

func printSmartReport(w io.Writer, drive catalog.Drive, report catalog.SmartReport) {
	fmt.Fprintf(w, "SMART of %s (report %d)\n", drive.Name, report.ID)
	disk := []string{report.Device}
	if report.Model != "" {
		disk = append(disk, report.Model)
	}
	if report.Serial != "" {
		disk = append(disk, "serial "+report.Serial)
	}
	fmt.Fprintf(w, "  Device:       %s (check that this is the drive)\n", strings.Join(disk, " · "))
	overall := "not reported"
	if report.Passed != nil && *report.Passed {
		overall = "PASSED"
	} else if report.Passed != nil {
		overall = "FAILED"
	}
	fmt.Fprintf(w, "  Overall:      %s\n  Power on:     %s\n  Temperature:  %s\n", overall, smartValue(report.PowerOnHours, " h"), smartValue(report.TemperatureC, " °C"))
	fmt.Fprintf(w, "  Reallocated:  %s · pending %s · offline uncorrectable %s · UDMA CRC %s\n",
		smartValue(report.Reallocated, ""), smartValue(report.Pending, ""), smartValue(report.OfflineUncorrectable, ""), smartValue(report.UDMACRCErrors, ""))
	switch {
	case !report.Available:
		fmt.Fprintln(w, "  Warnings:     none known: this connection gives no SMART data")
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
