package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/CAOShurong/coldshelf/internal/catalog"
	"github.com/CAOShurong/coldshelf/internal/device"
	"github.com/CAOShurong/coldshelf/internal/server"
	"github.com/CAOShurong/coldshelf/internal/smart"
	"github.com/CAOShurong/coldshelf/internal/verify"
)

// Hook event names, the "event" field of the JSON object a hook reads.
const (
	hookConnected      = "connected"
	hookUnknownDrive   = "unknown_drive"
	hookSmartWarning   = "smart_warning"
	hookVerifySkipped  = "verify_skipped"
	hookVerifyFinished = "verify_finished"
	hookVerifyProblems = "verify_problems"
	hookError          = "error"
)

// hookTimeout bounds each hook run (a variable for tests).
var hookTimeout = 30 * time.Second

type autoOptions struct {
	dbPath, mount, device, smartType, hooksDir string
	smart, verifyDue                           bool
	maxRate                                    int64
	hooks                                      []string
}

func parseAutoOptions(args []string, stderr io.Writer) (autoOptions, error) {
	defaults, _ := server.DefaultCatalogPath()
	flags := flag.NewFlagSet("auto", flag.ContinueOnError)
	flags.SetOutput(stderr)
	var hooks stringListFlag
	dbPath := flags.String("db", defaults, "catalog database path (must exist: auto never creates one)")
	mount := flags.String("mount", "", "mount point of the drive that was plugged in")
	dev := flags.String("device", "", "block device of the drive, such as /dev/sdb1 (Linux; its mount point is looked up)")
	smartRead := flags.Bool("smart", false, "read SMART data with smartctl (read-only) and store it")
	smartType := flags.String("smart-type", "auto", "smartctl device type: auto, or sat for most USB enclosures")
	verifyDue := flags.Bool("verify-due", false, "verify the drive if its policy says a verification is due")
	maxRate := rateFlag(flags, "limit verify reads to this many bytes per second, such as 50M")
	flags.Var(&hooks, "hook", "executable that gets each event as JSON on stdin (repeatable)")
	hooksDir := flags.String("hooks-dir", "", "also run every executable file in this directory as a hook")
	if err := flags.Parse(interspersed(args, "smart", "verify-due")); err != nil {
		return autoOptions{}, err
	}
	const usage = "usage: coldshelf auto (--mount PATH | --device /dev/sdXN) [--smart [--smart-type sat]] [--verify-due] [--max-rate RATE] [--hook EXE]... [--hooks-dir DIR]"
	if flags.NArg() != 0 || (*mount == "") == (*dev == "") {
		return autoOptions{}, errors.New(usage)
	}
	if err := smart.CheckType(*smartType); err != nil {
		return autoOptions{}, err
	}
	for _, hook := range hooks {
		if !strings.ContainsRune(hook, filepath.Separator) {
			return autoOptions{}, fmt.Errorf("--hook %q: give a path (such as ./%s or /usr/local/bin/%s), not a name to look up in PATH", hook, hook, hook)
		}
	}
	return autoOptions{dbPath: *dbPath, mount: *mount, device: *dev, smartType: *smartType, hooksDir: *hooksDir,
		smart: *smartRead, verifyDue: *verifyDue, maxRate: *maxRate, hooks: hooks}, nil
}

// autoCommand is what an always-on box runs when a drive is plugged in (see
// docs/AUTOMATION.md). It never mounts anything. A drive the catalog does
// not know gets no catalog write at all; a known one gets a "connected"
// event, optionally a SMART read and, when due, a verification. Hooks see
// every step; they can never change the result.
func autoCommand(args []string, stdout, stderr io.Writer) error {
	options, err := parseAutoOptions(args, stderr)
	if err != nil {
		return err
	}
	hooks, err := hookList(options)
	if err != nil {
		return err
	}
	notify := func(event string, fields map[string]any) {
		if fields == nil {
			fields = map[string]any{}
		}
		fields["event"], fields["at"] = event, time.Now().UTC().Format(time.RFC3339)
		fields["mount"], fields["device"] = options.mount, options.device
		runHooks(hooks, fields, stderr)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	err = runAuto(ctx, &options, notify, stdout, stderr)
	if catalog.IsBusy(err) {
		// Another writer (a scan) holds the catalog: skip, like a busy drive.
		fmt.Fprintf(stdout, "Skipped: %v\n", err)
		notify(hookVerifySkipped, map[string]any{"reason": err.Error()})
		return nil
	}
	var problems problemsFoundError
	if err != nil && !errors.As(err, &problems) {
		notify(hookError, map[string]any{"message": err.Error()})
	}
	return err
}

func runAuto(ctx context.Context, options *autoOptions, notify func(string, map[string]any), stdout, stderr io.Writer) error {
	if options.mount == "" {
		mount, err := device.MountOf(options.device)
		if err != nil {
			return fmt.Errorf("find the mount point of %s: %w", options.device, err)
		}
		if mount == "" {
			return fmt.Errorf("%s is not mounted; mount it read-only first (ColdShelf never mounts drives)", options.device)
		}
		options.mount = mount
	}
	mount, err := filepath.Abs(options.mount)
	if err != nil {
		return err
	}
	options.mount = mount
	if _, err := os.Stat(options.dbPath); err != nil {
		return fmt.Errorf("catalog %s: %w (auto never creates a catalog)", options.dbPath, err)
	}
	ids, err := device.Identify(mount)
	if err != nil {
		return fmt.Errorf("identify %s: %w", mount, err)
	}
	c, err := catalog.Open(options.dbPath)
	if err != nil {
		return err
	}
	defer c.Close()

	// Only the 2A identity check decides which drive this is: no name or
	// content guess, so a stranger's disk can never be taken for a drive.
	owners, err := c.CheckIdentity(ctx, "", ids)
	if err != nil {
		return err
	}
	switch len(owners.OtherDrives) {
	case 0:
		fmt.Fprintf(stdout, "Unknown drive at %s: nothing recorded. If it is already in the catalog (cataloged before identities were recorded, or on another system), record its identity with 'coldshelf identity DRIVE --path %s --adopt --yes'; otherwise catalog it with 'coldshelf scan %s --hash full'.\n", mount, mount, mount)
		notify(hookUnknownDrive, map[string]any{"identities": nonNil(ids)})
		return nil
	case 1:
	default:
		return fmt.Errorf("%s matches several drives (%v): run 'coldshelf identity' to sort out the clones", mount, owners.OtherDrives)
	}
	drive, err := c.GetDrive(ctx, owners.OtherDrives[0].ID)
	if err != nil {
		return err
	}
	ref := catalog.DriveRef{ID: drive.ID, Name: drive.Name}
	check, err := c.CheckIdentity(ctx, drive.ID, ids)
	if err != nil {
		return err
	}
	if err := check.Err(drive.Name, mount); err != nil {
		return err
	}
	if err := c.RecordDriveEvent(ctx, drive.ID, catalog.EventConnected, "Connected at "+mount+" (coldshelf auto)", map[string]any{"mount": mount}); err != nil {
		return err
	}
	fmt.Fprintf(stdout, "Drive %s connected at %s\n", drive.Name, mount)
	notify(hookConnected, map[string]any{"drive": ref})

	if options.smart {
		autoSmart(ctx, c, drive, *options, notify, stdout, stderr)
	}
	if options.verifyDue {
		return autoVerify(ctx, c, drive, *options, notify, stdout, stderr)
	}
	return nil
}

// autoSmart reads and stores SMART data. Any failure (smartctl missing, not
// root, a USB bridge that hides SMART) is reported and the run goes on.
func autoSmart(ctx context.Context, c *catalog.Catalog, drive catalog.Drive, options autoOptions, notify func(string, map[string]any), stdout, stderr io.Writer) {
	ref := catalog.DriveRef{ID: drive.ID, Name: drive.Name}
	fail := func(err error) {
		fmt.Fprintf(stderr, "Warning: SMART skipped: %v\n", err)
		notify(hookError, map[string]any{"drive": ref, "stage": "smart", "message": err.Error()})
	}
	disk, err := device.DiskOf(options.mount)
	if err != nil || disk == "" {
		fail(fmt.Errorf("no block device found under %s (%v)", options.mount, err))
		return
	}
	raw, err := smart.Read(ctx, disk, options.smartType)
	if err != nil {
		fail(err)
		return
	}
	parsed, err := smart.Parse(raw)
	if err != nil {
		fail(err)
		return
	}
	identity, err := c.CheckSmartIdentity(ctx, drive.ID, parsed)
	if err == nil {
		err = identity.Err(drive.Name, parsed.Device)
	}
	if err != nil {
		fail(err)
		return
	}
	report, err := c.AddSmartReport(ctx, drive.ID, parsed, raw)
	if err != nil {
		fail(err)
		return
	}
	fmt.Fprintf(stdout, "SMART of %s: %s\n", drive.Name, smartLine(report))
	if len(report.Warnings) > 0 {
		notify(hookSmartWarning, map[string]any{"drive": ref, "report_id": report.ID, "warnings": report.Warnings})
	}
}

// autoVerify verifies the drive when its schedule has a reason other than
// "problems" alone (re-reading a whole disk on every plug-in for a problem
// already reported would only wear it). An unfinished run of the latest
// snapshot is resumed. A drive another process is verifying or restoring
// from is skipped, with an event.
func autoVerify(ctx context.Context, c *catalog.Catalog, drive catalog.Drive, options autoOptions, notify func(string, map[string]any), stdout, stderr io.Writer) error {
	ref := catalog.DriveRef{ID: drive.ID, Name: drive.Name}
	due, err := c.DriveSchedule(ctx, drive.ID, time.Now())
	if err != nil {
		return err
	}
	reasons := slices.DeleteFunc(slices.Clone(due.Reasons), func(reason string) bool { return reason == catalog.DueProblems })
	if len(reasons) == 0 {
		fmt.Fprintf(stdout, "Verification of %s not due (next %s)\n", drive.Name, due.DueAt.Local().Format(time.DateOnly))
		return nil
	}
	resume := slices.Contains(reasons, catalog.DueUnfinished) && due.LatestRun != nil &&
		drive.LatestSnapshotID != nil && due.LatestRun.SnapshotID == *drive.LatestSnapshotID
	fmt.Fprintf(stdout, "Verifying %s (%s)\n", drive.Name, strings.Join(reasons, ", "))
	run, err := verify.Run(ctx, c, drive.ID, verify.Options{Mount: options.mount, Resume: resume, MaxRate: options.maxRate, Identify: identifyWarning(stderr)})
	if errors.Is(err, catalog.ErrVerifyBusy) || errors.Is(err, catalog.ErrCatalogBusy) {
		fmt.Fprintf(stdout, "Verification skipped: %v\n", err)
		if eventErr := c.RecordDriveEvent(ctx, drive.ID, catalog.EventNote, "Automatic verification skipped: "+err.Error(), nil); eventErr != nil {
			fmt.Fprintf(stderr, "Warning: %v\n", eventErr)
		}
		notify(hookVerifySkipped, map[string]any{"drive": ref, "reason": err.Error()})
		return nil
	}
	if err != nil && run.ID == 0 {
		return err
	}
	counts := map[string]any{"drive": ref, "run_id": run.ID, "status": run.Status, "files_ok": run.FilesOK,
		"files_corrupt": run.FilesCorrupt, "files_modified": run.FilesModified, "files_missing": run.FilesMissing,
		"files_unreadable": run.FilesUnreadable, "files_unhashed": run.FilesUnhashed, "bytes_read": run.BytesRead}
	fmt.Fprintf(stdout, "Verification %d of %s: %s, %d OK, %d problem(s), %d unhashed\n",
		run.ID, drive.Name, run.Status, run.FilesOK, run.Problems(), run.FilesUnhashed)
	if err != nil {
		return err // interrupted or failed: the "error" hook reports it
	}
	notify(hookVerifyFinished, counts)
	if run.Problems() > 0 {
		notify(hookVerifyProblems, counts)
		return problemsFoundError{fmt.Sprintf("verification found %d problem file(s)", run.Problems())}
	}
	return nil
}

func nonNil[T any](items []T) []T {
	if items == nil {
		return []T{}
	}
	return items
}

// hookList returns the --hook executables, then every executable regular
// file of --hooks-dir in name order (hidden files and editor backups
// skipped).
func hookList(options autoOptions) ([]string, error) {
	hooks := slices.Clone(options.hooks)
	if options.hooksDir == "" {
		return hooks, nil
	}
	entries, err := os.ReadDir(options.hooksDir)
	if err != nil {
		return nil, fmt.Errorf("hooks directory: %w", err)
	}
	for _, entry := range entries {
		name := entry.Name()
		if strings.HasPrefix(name, ".") || strings.HasSuffix(name, "~") {
			continue
		}
		info, err := entry.Info()
		if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0o111 == 0 {
			continue
		}
		hooks = append(hooks, filepath.Join(options.hooksDir, name))
	}
	return hooks, nil
}

// runHooks runs each hook without a shell, with the event as one JSON object
// on stdin, a minimal environment and hookTimeout. Its output goes to
// stderr (the journal under systemd). A failing or hanging hook is logged
// and never changes the run's result.
func runHooks(hooks []string, event map[string]any, stderr io.Writer) {
	if len(hooks) == 0 {
		return
	}
	payload, err := json.Marshal(event)
	if err != nil {
		fmt.Fprintf(stderr, "Warning: encode hook event: %v\n", err)
		return
	}
	for _, hook := range hooks {
		ctx, cancel := context.WithTimeout(context.Background(), hookTimeout)
		cmd := exec.CommandContext(ctx, hook)
		cmd.Stdin = strings.NewReader(string(payload) + "\n")
		cmd.Stdout, cmd.Stderr = stderr, stderr
		cmd.Env = []string{"PATH=/usr/local/bin:/usr/bin:/bin", "LANG=C.UTF-8", "COLDSHELF_EVENT=" + fmt.Sprint(event["event"])}
		cmd.WaitDelay = 2 * time.Second // a child that keeps stdout open cannot hold us
		killProcessGroup(cmd)
		err := cmd.Run()
		if ctx.Err() == context.DeadlineExceeded {
			err = fmt.Errorf("timed out after %s", hookTimeout)
		}
		cancel()
		if err != nil {
			fmt.Fprintf(stderr, "Warning: hook %s (%s event): %v\n", hook, event["event"], err)
		}
	}
}
